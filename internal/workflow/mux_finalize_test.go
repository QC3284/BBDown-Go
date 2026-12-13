package workflow

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/muxer"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// installFakeFFmpeg 安装假 ffmpeg 脚本并返回 argv 落盘路径。behavior：
//   - "success"：把参数写进 argsFile，并把 "muxed" 写到最后一个参数（MuxAV 的 outPath）；
//   - "failure"：只写参数并以 1 退出（混流失败）；
//   - "empty"：写参数、创建一个 0 字节产物并以 0 退出（复刻「ffmpeg 成功但产物无效」）。
//   - "inputcheck"：写参数后逐个校验 `-i` 的输入文件，缺失则以 3 退出；都齐才写 "muxed" 产物
//     以 0 退出（复刻「ffmpeg 真的会读输入」：输入若在混流前被清理，混流必然失败）。
//
// 与 internal/muxer 既有的假执行器同款（POSIX shell 脚本 dump argv，Windows 跳过）。
func installFakeFFmpeg(t *testing.T, behavior string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("假 ffmpeg 用 POSIX shell 脚本，Windows 上跳过（与 internal/muxer 既有用例一致）")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "ffmpeg-args.txt")
	writeArgs := "printf '%s\\n' \"$@\" > \"" + argsFile + "\"\n"
	var body string
	switch behavior {
	case "success":
		body = "#!/bin/sh\n" + writeArgs + "for last; do :; done\nprintf 'muxed' > \"$last\"\nexit 0\n"
	case "failure":
		body = "#!/bin/sh\n" + writeArgs + "exit 1\n"
	case "empty":
		body = "#!/bin/sh\n" + writeArgs + "for last; do :; done\n: > \"$last\"\nexit 0\n"
	case "inputcheck":
		// ffmpeg 的输入都是 `-i <path>` 的取值；最后一个参数是 outPath。
		// 任一输入缺失就复刻 ffmpeg 读取失败（退出码 3），从而把「混流时输入必须仍在」变成行为断言。
		body = "#!/bin/sh\n" + writeArgs +
			"prev=\n" +
			"for arg; do\n" +
			"  if [ \"$prev\" = \"-i\" ] && [ ! -f \"$arg\" ]; then\n" +
			"    echo \"fake ffmpeg: missing input $arg\" >&2\n" +
			"    exit 3\n" +
			"  fi\n" +
			"  prev=\"$arg\"\n" +
			"done\n" +
			"for last; do :; done\n" +
			"printf 'muxed' > \"$last\"\nexit 0\n"
	default:
		t.Fatalf("未知假 ffmpeg 行为 %q", behavior)
	}
	script := filepath.Join(dir, "fake-ffmpeg.sh")
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写假 ffmpeg 失败: %v", err)
	}
	old := muxer.FFMPEG
	muxer.FFMPEG = script
	t.Cleanup(func() { muxer.FFMPEG = old })
	return argsFile
}

// muxFinalizeFixture 准备一页的混流输入：<aid>/ 下的视频轨、音频轨、附加音轨，以及一个
// 已存在的旧产物（混流失败/取消时不得覆盖它）。
func muxFinalizeFixture(t *testing.T) (wf *Workflow, page entity.Page, savePath, videoPath, audioPath string, materials []entity.AudioMaterial) {
	t.Helper()
	t.Chdir(t.TempDir())
	page = entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t"}
	if err := os.MkdirAll(page.Aid, 0o755); err != nil {
		t.Fatalf("建分P工作目录失败: %v", err)
	}
	videoPath = filepath.Join(page.Aid, "1.P1.2.mp4")
	audioPath = filepath.Join(page.Aid, "1.P1.2.m4a")
	materialPath := filepath.Join(page.Aid, "bg.m4a")
	for path, content := range map[string]string{videoPath: "video", audioPath: "audio", materialPath: "bg"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("写输入 %s 失败: %v", path, err)
		}
	}
	savePath = "out.m4a"
	if err := os.WriteFile(savePath, []byte("existing output"), 0o644); err != nil {
		t.Fatalf("写旧产物失败: %v", err)
	}
	materials = []entity.AudioMaterial{{Title: "bg", Path: materialPath}}
	wf = New(config.DefaultMyOption(), nil)
	return
}

func muxingResidues(savePath string) []string {
	matches, _ := filepath.Glob(strings.TrimSuffix(savePath, filepath.Ext(savePath)) + ".muxing-*")
	return matches
}

func requireMissingFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("文件应当已被删除/未创建: %s (err=%v)", path, err)
	}
}

func requireFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s 内容 = %q，期望 %q", path, got, want)
	}
}

func requireNoMuxingResidues(t *testing.T, savePath string) {
	t.Helper()
	if left := muxingResidues(savePath); len(left) != 0 {
		t.Errorf("不应残留混流临时文件: %v", left)
	}
}

// TestMuxPageProductMuxFailureCleansInputs 复刻上游 FailedMux_PreservesExistingOutputAndCleansInputs：
// 混流失败时旧产物保持不变，输入（视频轨/音频轨/附加音轨）全部清理，无 .muxing-* 残留，
// 失败记进「混流」阶段（供收尾失败清单）。
func TestMuxPageProductMuxFailureCleansInputs(t *testing.T) {
	installFakeFFmpeg(t, "failure")
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	if ok := wf.muxPageProduct(context.Background(), page, savePath, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); ok {
		t.Fatal("混流失败时 muxPageProduct 必须返回 false")
	}
	if wf.pageFailure == nil || wf.pageFailure.Stage != pageStageMux || !strings.Contains(wf.pageFailure.Reason, "合并失败") {
		t.Fatalf("混流失败必须记入混流阶段: %+v", wf.pageFailure)
	}
	requireFileContent(t, savePath, "existing output")
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireMissingFile(t, materials[0].Path)
	requireNoMuxingResidues(t, savePath)
}

// TestMuxPageProductRejectsEmptyOutput 复刻上游 hasValidOutput：ffmpeg 退出码 0 但产物为空时
// 不得提交（否则空文件会被当成完整产物）——失败、清理输入、旧产物保持。
func TestMuxPageProductRejectsEmptyOutput(t *testing.T) {
	installFakeFFmpeg(t, "empty")
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	if ok := wf.muxPageProduct(context.Background(), page, savePath, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); ok {
		t.Fatal("混流产物为空时 muxPageProduct 必须返回 false")
	}
	if wf.pageFailure == nil || wf.pageFailure.Stage != pageStageMux || !strings.Contains(wf.pageFailure.Reason, "混流未产出有效文件") {
		t.Fatalf("空产物必须按混流失败处理: %+v", wf.pageFailure)
	}
	requireFileContent(t, savePath, "existing output")
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireNoMuxingResidues(t, savePath)
}

// TestMuxPageProductCancelBeforeMuxSkipsFFmpeg 复刻上游 CancellationBeforeMux_CleansInputsWithoutStartingMux：
// 已取消的任务连混流都不应开始（这里用 muxAV 接缝直接观察是否被调用——预取消的 ctx 下
// exec 会在启动前失败，光看 argv 落盘文件观察不到 mux 是否被调用），输入照常清理，且取消不算页面失败。
func TestMuxPageProductCancelBeforeMuxSkipsFFmpeg(t *testing.T) {
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	muxCalled := false
	oldMux := muxAV
	muxAV = func(context.Context, bool, string, string, string, string, string, string, string, string, string, string, []entity.Subtitle, bool, bool, bool, []entity.ViewPoint, int64, bool, []entity.AudioMaterial, int) error {
		muxCalled = true
		return fmt.Errorf("混流不应被启动")
	}
	t.Cleanup(func() { muxAV = oldMux })
	if ok := wf.muxPageProduct(ctx, page, savePath, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); ok {
		t.Fatal("已取消的任务不得产出产物")
	}
	if muxCalled {
		t.Error("提交前已取消的任务不得启动混流")
	}
	if wf.pageFailure != nil {
		t.Errorf("取消不是页面失败，不应记入失败清单: %+v", wf.pageFailure)
	}
	requireFileContent(t, savePath, "existing output")
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireMissingFile(t, materials[0].Path)
	requireNoMuxingResidues(t, savePath)
}

// TestMuxPageProductCancelAfterMuxDiscardsCandidate 复刻上游 CancelledMux_DiscardsCandidateAndPreservesExistingOutput：
// 混流已写出候选、提交前取消，则候选必须丢弃（原子发布），旧产物不变，输入清理。
func TestMuxPageProductCancelAfterMuxDiscardsCandidate(t *testing.T) {
	argsFile := installFakeFFmpeg(t, "success")
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldMux := muxAV
	muxAV = func(ctx2 context.Context, useMp4box bool, bvid, videoPath, audioPath, outPath, desc, title, author, episodeID, pic, lang string, subs []entity.Subtitle, audioOnly, videoOnly, simplyMux bool, points []entity.ViewPoint, pubTime int64, isHevc bool, audioMaterial []entity.AudioMaterial, timeoutMinutes int) error {
		err := muxer.MuxAV(ctx2, useMp4box, bvid, videoPath, audioPath, outPath, desc, title, author, episodeID, pic, lang, subs, audioOnly, videoOnly, simplyMux, points, pubTime, isHevc, audioMaterial, timeoutMinutes)
		cancel() // 复刻「混流写出候选后、提交前取消」
		return err
	}
	t.Cleanup(func() { muxAV = oldMux })
	if ok := wf.muxPageProduct(ctx, page, savePath, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); ok {
		t.Fatal("提交前取消不得把候选当成产物发布")
	}
	if wf.pageFailure != nil {
		t.Errorf("取消不是页面失败，不应记入失败清单: %+v", wf.pageFailure)
	}
	if _, err := os.Stat(argsFile); err != nil {
		t.Fatalf("用例前提：混流必须已被启动（argv 落盘文件）: %v", err)
	}
	requireFileContent(t, savePath, "existing output")
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireNoMuxingResidues(t, savePath)
}

// newMuxDownloadHarness 组装一页真实下载路径的夹具（假 TLS playurl + 假 CDN），用于验证
// 「提交后取消算成功」（上游 CancellationAfterCommit）：只有走完 downloadOnePage 才能复刻
// OnSaved 在提交之后才触发的时序。
func newMuxDownloadHarness(t *testing.T) (*Workflow, *parser.Parser, entity.Page, *entity.VInfo) {
	t.Helper()
	t.Chdir(t.TempDir())
	body := make([]byte, 32*1024)
	for i := range body {
		body[i] = byte(i % 241)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(cdn.Close)
	play := fmt.Sprintf(`{"code":0,"data":{"dash":{"duration":100,"audio":[{"id":30280,"codecid":0,"codecs":"mp4a.40.2","bandwidth":64000,"base_url":"%s/a.m4s"}]}}}`, cdn.URL)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, play)
	}))
	t.Cleanup(api.Close)
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.AudioOnly = true
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = false
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(api.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)
	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}
	return New(cfg, client), p, page, vInfo
}

// TestDownloadOnePageCancelAfterCommitStillSucceeds 复刻上游 CancellationAfterCommit：
// 产物已 rename 提交后，OnSaved 里的取消不改变成功结论，产物保留。
func TestDownloadOnePageCancelAfterCommitStillSucceeds(t *testing.T) {
	installFakeFFmpeg(t, "success")
	wf, p, page, vInfo := newMuxDownloadHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	saved := ""
	wf.OnSaved = func(path string) {
		saved = path
		cancel()
	}
	ok := false
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(ctx, p, page, vInfo, vInfo.PagesInfo, "av1", "out.m4a", "web", map[string]int{}, map[string]int{}, "", "", download.DownloadConfig{Client: wf.HTTPClient, RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	if !ok {
		t.Fatalf("提交（rename）之后的取消不应把已发布产物判为失败，终端输出:\n%s", out)
	}
	if ctx.Err() == nil {
		t.Fatal("用例前提：OnSaved 被调用时 ctx 必须已被取消")
	}
	if saved != "out.m4a" {
		t.Errorf("OnSaved 产物路径 = %q，期望 out.m4a", saved)
	}
	requireFileContent(t, "out.m4a", "muxed")
	requireNoMuxingResidues(t, "out.m4a")
	if !strings.Contains(out, "下载P1完毕") {
		t.Errorf("提交后取消仍应打印下载完毕，终端输出:\n%s", out)
	}
}

// TestMuxPageProductInputsPresentAtMuxTime 钉住验收①「混流输入保留至提交」（qa task-57 F2-1）：
// 假 ffmpeg 会真的校验 `-i` 输入是否存在（behavior "inputcheck"），因此「混流启动时输入已被清理」
// 必然让本用例失败；同时钉住成功路径的输入清理（提交后轨道不得留在工作目录）。
//
// 变异验证：在 muxAV 之前插入 cleanupMuxInputs（M6）→ 假 ffmpeg 读不到输入、用例红；
// 删掉成功路径的 cleanupMuxInputs（M5）→ 输入残留、用例红。
func TestMuxPageProductInputsPresentAtMuxTime(t *testing.T) {
	installFakeFFmpeg(t, "inputcheck")
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	if ok := wf.muxPageProduct(context.Background(), page, savePath, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); !ok {
		t.Fatalf("输入齐全时混流应当成功，失败记录: %+v", wf.pageFailure)
	}
	requireFileContent(t, savePath, "muxed")
	// 一测双钉：混流前输入必须仍在（否则上面的 ok 会因假 ffmpeg 退出码 3 变 false），
	// 提交后输入必须清理。
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireMissingFile(t, materials[0].Path)
	requireNoMuxingResidues(t, savePath)
}

// TestMuxPageProductRenameFailureCleansInputs 钉住提交（rename）失败路径：输入同样必须清理
// （否则重跑会复用未验证轨道，上游 e21b406 的动机），失败记「混流」阶段，原路径状态不被破坏。
//
// 跨平台判据：让 savePath 指向一个已存在的**目录**，rename(file, dir) 在 unix/windows 都必然失败
// （不依赖权限位、符号链接创建能力或路径字符串比较）。
//
// 变异验证：删掉 rename 失败分支的 cleanupMuxInputs（M3）→ 输入残留、用例红。
func TestMuxPageProductRenameFailureCleansInputs(t *testing.T) {
	installFakeFFmpeg(t, "inputcheck")
	wf, page, savePath, videoPath, audioPath, materials := muxFinalizeFixture(t)
	// 用同名目录占据产物路径：rename 到已存在目录在三个平台都会失败。
	if err := os.Remove(savePath); err != nil {
		t.Fatalf("删除夹具旧产物失败: %v", err)
	}
	saveDir := savePath
	if err := os.Mkdir(saveDir, 0o755); err != nil {
		t.Fatalf("创建同名目录失败: %v", err)
	}
	if ok := wf.muxPageProduct(context.Background(), page, saveDir, videoPath, audioPath, "desc", "title", "", "", "chi", nil, materials, 0, false); ok {
		t.Fatal("产物路径被目录占据时 muxPageProduct 必须返回 false")
	}
	if wf.pageFailure == nil || wf.pageFailure.Stage != pageStageMux || !strings.Contains(wf.pageFailure.Reason, "合并产物落盘失败") {
		t.Fatalf("rename 失败必须记入混流阶段: %+v", wf.pageFailure)
	}
	requireMissingFile(t, videoPath)
	requireMissingFile(t, audioPath)
	requireMissingFile(t, materials[0].Path)
	requireNoMuxingResidues(t, saveDir)
	if stat, err := os.Stat(saveDir); err != nil || !stat.IsDir() {
		t.Fatalf("产物路径上的目录不应被破坏: stat=%v err=%v", stat, err)
	}
}
