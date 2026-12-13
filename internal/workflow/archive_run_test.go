package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/fetcher"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// archiveRunHarness 让 Run 全程不碰真实网络，只驱动「分P筛选 × 归档」这条编排链：
//   - URL 用 "av170001"（ResolveURL 本地解析，不发请求）；
//   - fetchVideoInfo 接缝返回一份合成的多分P稿件（同一个 aid）；
//   - 解析器/下载器指向假 TLS playurl + 假 CDN（与 residue_test.go 同一套）；
//   - 只下音频且 --skip-mux，因此不需要 ffmpeg；
//   - appDirFunc 指向临时目录，BBDown.archives 就落在那里。
type archiveRunHarness struct {
	t    *testing.T
	arch string
	cfg  config.MyOption
}

func newArchiveRunHarness(t *testing.T, pageCount int) *archiveRunHarness {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)

	body := make([]byte, 32<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(cdn.Close)

	// 单引号模板再换成双引号：避免在 Go 字符串里写一堆转义。
	playTmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	cfg := config.DefaultMyOption()
	cfg.URL = "av170001"
	cfg.AudioOnly = true
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	cfg.Wbi = "test_wbi_key"
	cfg.SaveArchivesToFile = true
	cfg.Host = strings.TrimPrefix(srv.URL, "https://")
	cfg.TvHost = cfg.Host
	cfg.EpHost = cfg.Host

	pages := make([]entity.Page, 0, pageCount)
	for i := 1; i <= pageCount; i++ {
		pages = append(pages, entity.Page{Index: i, Aid: "1", Cid: fmt.Sprintf("%d", i+1), Title: fmt.Sprintf("P%d", i), Dur: 100})
	}
	h := &archiveRunHarness{t: t, arch: filepath.Join(dir, "BBDown.archives"), cfg: cfg}

	origAppDir := appDirFunc
	appDirFunc = func() string { return dir }
	origFetch := fetchVideoInfo
	fetchVideoInfo = func(ctx context.Context, f fetcher.Fetcher, aidOri string) (*entity.VInfo, error) {
		return &entity.VInfo{Title: "多P稿件", PagesInfo: pages}, nil
	}
	// 3.2.0 J：章节+web 字幕合并成一次播放器元数据请求。基座是 AudioOnly+--skip-mux，门槛本就
	// 不发请求；换掉接缝只是防止门槛日后变动时把用例拖到真实网络。
	origMetadata := playerMetadataFunc
	playerMetadataFunc = func(ctx context.Context, client *util.HTTPClient, cid, aid string, needChapters, needSubtitles bool) playerMetadata {
		return playerMetadata{}
	}
	t.Cleanup(func() {
		appDirFunc = origAppDir
		fetchVideoInfo = origFetch
		playerMetadataFunc = origMetadata
	})
	return h
}

// run 跑一次完整的 Run，并把日志收走（避免污染测试输出）。
func (h *archiveRunHarness) run() (string, error) {
	wf := New(h.cfg, util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil))
	var runErr error
	out := captureStdout(h.t, func() { runErr = wf.Run(context.Background()) })
	return out, runErr
}

// archiveContent 读 BBDown.archives；文件不存在等于「从未归档」。
func (h *archiveRunHarness) archiveContent() string {
	data, err := os.ReadFile(h.arch)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		h.t.Fatalf("读取归档文件失败: %v", err)
	}
	return string(data)
}

// TestRunArchivesSubmissionOnlyAfterEveryPageProcessed 钉住上游 173e441 的归档粒度：
// 归档按整个稿件计数，分P筛选只决定本次处理哪些页。
//
// 第一轮只选 P1/P3：P2 未处理，同一 aid 不完整，不得写归档；
// 第二轮选 ALL 补齐 P2：三页都完成，恰好归档一次。
//
// 变异验证：把 Run 里的 vInfo.PagesInfo 换回筛选后的 pagesInfo（旧实现）→ 本轮第一段红
// （会提前写入 1|）。
func TestRunArchivesSubmissionOnlyAfterEveryPageProcessed(t *testing.T) {
	h := newArchiveRunHarness(t, 3)

	h.cfg.SelectPage = "1,3"
	out, err := h.run()
	if err != nil {
		t.Fatalf("第一轮（只选 P1/P3）Run 失败: %v，输出: %s", err, out)
	}
	if got := h.archiveContent(); got != "" {
		t.Fatalf("只处理 P1/P3 时不应归档整个稿件（还有 P2 未处理），archives=%q，输出: %s", got, out)
	}

	h.cfg.SelectPage = "ALL"
	out, err = h.run()
	if err != nil {
		t.Fatalf("第二轮（选 ALL）Run 失败: %v，输出: %s", err, out)
	}
	if got := h.archiveContent(); got != "1|" {
		t.Errorf("三页全部完成后应恰好归档一次（1|），archives=%q，输出: %s", got, out)
	}
}

// TestRunOnlyShowInfoNeverWritesArchive 钉住上游 OnlyShowInfo 语义：
// -I 仅解析不下载，既不写归档，也不把已归档的稿件当「下载跳过」吞掉。
//
// 变异验证：去掉 archiveTrackerForRun 里的 OnlyShowInfo 条件 → 第一段红（-I 会写 1|）。
func TestRunOnlyShowInfoNeverWritesArchive(t *testing.T) {
	h := newArchiveRunHarness(t, 2)
	h.cfg.OnlyShowInfo = true

	out, err := h.run()
	if err != nil {
		t.Fatalf("-I Run 失败: %v，输出: %s", err, out)
	}
	if got := h.archiveContent(); got != "" {
		t.Fatalf("-I 不得写归档，archives=%q，输出: %s", got, out)
	}

	// 已归档的稿件在 -I 下仍要解析（上游 OnlyShowInfo_InspectsArchivedPagesWithoutRecordingNewOnes）。
	if err := os.WriteFile(h.arch, []byte("1|"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = h.run()
	if err != nil {
		t.Fatalf("已归档稿件的 -I Run 失败: %v，输出: %s", err, out)
	}
	if strings.Contains(out, "已下载过, 跳过下载") {
		t.Errorf("-I 不应把已归档的稿件当下载跳过，输出: %s", out)
	}
	if got := h.archiveContent(); got != "1|" {
		t.Errorf("-I 不得改写已有归档，archives=%q", got)
	}
}
