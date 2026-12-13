package download

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/entity"
)

func TestFormatSavePath(t *testing.T) {
	page := entity.Page{
		Index:     3,
		Aid:       "170001",
		Cid:       "279786",
		Title:     "第三话",
		OwnerName: "UP主",
		OwnerMid:  "12345",
		PubTime:   1500000000,
	}
	video := &entity.Video{ID: "80", Dfn: "1080P 高清", Codecs: "AVC", Res: "1920x1080", FPS: "30", Bandwidth: 3000}
	audio := &entity.Audio{ID: "30280", Codecs: "M4A", Bandwidth: 192}

	got := FormatSavePath("<videoTitle>/[P<pageNumberWithZero>]<pageTitle>", "标题", video, audio, page, 12, "WEB", 1500000000)
	want := "标题/[P03]第三话"
	if got != want {
		t.Errorf("FormatSavePath = %q, want %q", got, want)
	}

	dateStr := time.Unix(1500000000, 0).Local().Format("2006-01-02_15-04-05")
	got = FormatSavePath("<bvid>_<ownerName>_<ownerMid>_<dfn>_<videoCodecs>_<audioCodecs>_<videoBandwidth>_<audioBandwidth>_<publishDate>", "t", video, audio, page, 1, "WEB", 1500000000)
	want = "BV17x411w7KC_UP主_12345_1080P 高清_AVC_M4A_3000_192_" + dateStr
	if got != want {
		t.Errorf("FormatSavePath(placeholders) = %q, want %q", got, want)
	}
}

func TestFormatSavePathPageNumberPadding(t *testing.T) {
	page := entity.Page{Index: 7}
	got := FormatSavePath("<pageNumberWithZero>", "t", nil, nil, page, 100, "WEB", 0)
	if got != "007" {
		t.Errorf("padding = %q, want 007", got)
	}
	got = FormatSavePath("<pageNumberWithZero>", "t", nil, nil, page, 9, "WEB", 0)
	if got != "7" {
		t.Errorf("padding = %q, want 7", got)
	}
}

func TestSortVideoTracksPriority(t *testing.T) {
	tracks := []entity.Video{
		{ID: "1", Dfn: "1080P 高清", Codecs: "HEVC", Bandwidth: 3000},
		{ID: "2", Dfn: "8K 超高清", Codecs: "AVC", Bandwidth: 8000},
		{ID: "3", Dfn: "1080P 高清", Codecs: "AVC", Bandwidth: 2000},
	}
	// Priority: HEVC first; among AVC, 1080P(0) outranks 8K(1).
	encoding := map[string]int{"HEVC": 0, "AVC": 1}
	dfn := map[string]int{"1080P 高清": 0, "8K 超高清": 1}
	sorted := SortVideoTracks(tracks, dfn, encoding, false)
	if sorted[0].ID != "1" || sorted[1].ID != "3" || sorted[2].ID != "2" {
		t.Errorf("sorted ids = %s,%s,%s", sorted[0].ID, sorted[1].ID, sorted[2].ID)
	}

	// Same priorities: id descending as tiebreak.
	tracks2 := []entity.Video{
		{ID: "16", Dfn: "360P 流畅", Codecs: "AVC", Bandwidth: 300},
		{ID: "32", Dfn: "480P 清晰", Codecs: "AVC", Bandwidth: 300},
	}
	sorted2 := SortVideoTracks(tracks2, nil, nil, false)
	if sorted2[0].ID != "32" {
		t.Errorf("id desc tiebreak failed: first = %s", sorted2[0].ID)
	}
}

func TestSortAudioTracksShortCodecs(t *testing.T) {
	tracks := []entity.Audio{
		{ID: "1", Codecs: "E-AC-3", Bandwidth: 448},
		{ID: "2", Codecs: "M4A", Bandwidth: 192},
	}
	encoding := map[string]int{"EAC3": 0, "M4A": 1}
	sorted := SortAudioTracks(tracks, encoding, false)
	if sorted[0].ID != "1" {
		t.Errorf("first = %s, want E-AC-3 track", sorted[0].ID)
	}
}

// ---- t68：aria2c 预分配出来的残件不再被当成完整文件跳过（吸收上游 1.7.4）----

// TestExistingDownloadComplete 钉住判定顺序：大小相等只是**必要条件**，旁边还有 aria2 控制
// 文件就说明这是预分配出来的残件——不能按完整跳过（否则后续混流会拿半个视频去 mux）。
//
// 变异验证：把 existingDownloadComplete 里的 hasAria2ControlFile 判定去掉（退回只比大小）→ 本用例红。
func TestExistingDownloadComplete(t *testing.T) {
	dir := t.TempDir()
	complete := filepath.Join(dir, "complete.bin")
	incomplete := filepath.Join(dir, "preallocated.bin")
	incompleteTemp := filepath.Join(dir, "preallocated-temp.bin")
	short := filepath.Join(dir, "short.bin")
	missing := filepath.Join(dir, "missing.bin")

	for path, size := range map[string]int{complete: 10, incomplete: 10, incompleteTemp: 10, short: 5} {
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 预分配残件：长度已等于远端总长，但 aria2c 的控制文件还在。
	if err := os.WriteFile(aria2ControlPath(incomplete), []byte("control"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 同一种残件的 Windows + stdin 形态：只有控制文件中间态 .aria2__temp（上游 v1.7.9 85fabe1）。
	if err := os.WriteFile(aria2TempControlPath(incompleteTemp), []byte("temp"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !existingDownloadComplete(complete, 10) {
		t.Error("大小相等且没有控制文件 → 应当判完整（行为与改前一致）")
	}
	if existingDownloadComplete(incomplete, 10) {
		t.Error("大小相等但存在 aria2 控制文件 → 必须判未完成（t68 的核心）")
	}
	if existingDownloadComplete(incompleteTemp, 10) {
		t.Error("大小相等但存在 .aria2__temp 中间态 → 必须判未完成（上游 v1.7.9 85fabe1）")
	}
	if existingDownloadComplete(short, 10) {
		t.Error("大小不符不该判完整")
	}
	if existingDownloadComplete(missing, 10) {
		t.Error("文件不存在不该判完整")
	}
	if existingDownloadComplete(complete, 0) {
		t.Error("远端长度未知（<=0）不该判完整")
	}

	// 控制文件消失后恢复「完整」：证明判定确实是由控制文件驱动的，不是别的副作用。
	if err := os.Remove(aria2ControlPath(incomplete)); err != nil {
		t.Fatal(err)
	}
	if !existingDownloadComplete(incomplete, 10) {
		t.Error("控制文件清掉之后应当判完整")
	}
	if err := os.Remove(aria2TempControlPath(incompleteTemp)); err != nil {
		t.Fatal(err)
	}
	if !existingDownloadComplete(incompleteTemp, 10) {
		t.Error(".aria2__temp 清掉之后应当判完整")
	}
}

// newAria2TestServer 造一个支持 HEAD 的假 CDN：body 由调用方给，hits 记录真正的 GET 次数。
func newAria2TestServer(t *testing.T, body []byte) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestDownloadFileRedownloadsPreallocatedWithControlFile 是行为级用例（t68 ①）：
// 磁盘上已有**等于远端总长**的文件 + 遗留的 .aria2 控制文件（aria2c 预分配后中断的形态）
// → 必须真的重新下载，而不是「大小相等，跳过」。成功之后控制文件要清掉（否则下一次又会白重下）。
//
// 变异验证：撤掉 existingDownloadComplete 里的控制文件检查 → 本用例红（GET 次数为 0）。
func TestDownloadFileRedownloadsPreallocatedWithControlFile(t *testing.T) {
	body := []byte("0123456789")
	srv, hits := newAria2TestServer(t, body)
	dest := filepath.Join(t.TempDir(), "out.bin")
	// 预分配残件：长度 == 远端总长，内容其实是零；控制文件还在。
	if err := os.WriteFile(dest, make([]byte, len(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aria2ControlPath(dest), []byte("control"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("残件应当被重新下载：%v", err)
	}
	if atomic.LoadInt32(hits) == 0 {
		t.Error("大小相等但存在控制文件时必须重新下载，实际一次 GET 都没发（被当成完整文件跳过了）")
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("产物应当是本次下载的内容，实际 %q", got)
	}
	if _, err := os.Stat(aria2ControlPath(dest)); !os.IsNotExist(err) {
		t.Errorf("成功重写之后应当清掉遗留的 aria2 控制文件（否则下次还会白重下）：%v", err)
	}
}

// TestDownloadFileRedownloadsPreallocatedWithTempControlFile 是 t68 的 Windows 形态（上游
// v1.7.9 85fabe1）:等长产物 + 只有 .aria2__temp 中间态 → 同样必须重下，而不是「大小相等，
// 跳过」;成功之后两种控制文件都要清掉（否则下次还会白重下）。
//
// 变异验证：把 hasAria2ControlFile 退回只看 .aria2 → 本用例红（GET 次数为 0）。
func TestDownloadFileRedownloadsPreallocatedWithTempControlFile(t *testing.T) {
	body := []byte("0123456789")
	srv, hits := newAria2TestServer(t, body)
	dest := filepath.Join(t.TempDir(), "out.bin")
	// 预分配残件：长度 == 远端总长，内容其实是零；只有控制文件中间态。
	if err := os.WriteFile(dest, make([]byte, len(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aria2TempControlPath(dest), []byte("unfinished"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("中间态残件应当被重新下载：%v", err)
	}
	if atomic.LoadInt32(hits) == 0 {
		t.Error("大小相等但存在 .aria2__temp 时必须重新下载，实际一次 GET 都没发（被当成完整文件跳过了）")
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("产物应当是本次下载的内容，实际 %q", got)
	}
	if _, err := os.Stat(aria2TempControlPath(dest)); !os.IsNotExist(err) {
		t.Errorf("成功重写之后应当清掉 .aria2__temp（否则下次还会白重下）：%v", err)
	}
}

// TestDownloadFileShowsProgressWhenProbeFails 钉住「探测失败 ≠ 下载失败」：HEAD 探测挂掉
// （pr.size=0）但 GET 正常时，≥1MiB 的下载照样要画终端进度条——进度条的门槛不许跟着探测
// 一起消失（整页重试的续轮里 HEAD 更容易先吃到 412/超时，用户看到的就是「重试时不显示
// 进度条」）。尺寸门槛回退到本次响应自报的 Content-Length，1MiB 以下仍按既有口径抑制。
//
// 变异验证：把门槛退回只看 pr.size → 本用例红（一帧都不画）。
func TestDownloadFileShowsProgressWhenProbeFails(t *testing.T) {
	body := make([]byte, 2<<20)
	for i := range body {
		body[i] = byte(i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	defer srv.Close()

	withFakeTerminal(t)
	dest := filepath.Join(t.TempDir(), "out.bin")
	out := captureStdout(t, func() {
		cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
		if err := DownloadFile(context.Background(), srv.URL+"/a.bin", dest, cfg); err != nil {
			t.Errorf("探测失败不应影响下载: %v", err)
		}
	})
	if !bytes.Contains([]byte(out), []byte("\r")) {
		t.Error("HEAD 探测失败但 GET 正常时，≥1MiB 下载应当照画进度条，实际一帧都没有")
	}
}

// TestDownloadFileStillSuppressesBarForSmallFileWhenProbeFails 钉住门槛的另一半：探测失败
// 时 1MiB 以下的小文件仍按既有口径抑制进度条（辅助资源只留一行 100% 噪声的问题不复发）。
func TestDownloadFileStillSuppressesBarForSmallFileWhenProbeFails(t *testing.T) {
	body := make([]byte, 64<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	defer srv.Close()

	withFakeTerminal(t)
	dest := filepath.Join(t.TempDir(), "out.bin")
	out := captureStdout(t, func() {
		cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
		if err := DownloadFile(context.Background(), srv.URL+"/a.bin", dest, cfg); err != nil {
			t.Errorf("探测失败不应影响下载: %v", err)
		}
	})
	if bytes.Contains([]byte(out), []byte("\r")) {
		t.Errorf("探测失败 + 小文件仍应抑制进度条，实际画了帧: %q", out)
	}
}

// TestDownloadFileSkipsCompleteWithoutControlFile 钉住「真完整照旧跳过」（t68 ③）：
// 没有控制文件、大小相等 → 不做下载 GET、直接返回。
//
// 注：3.2.0 起跳过路径会先发一次 GET Range: bytes=0-0 复核权威总长（上游 v1.7.12
// VerifyExistingTargetAsync 同款），因此这里只允许**那一次**复核请求；磁盘内容刻意
// 与远端同长但不同字节，若复核被误当成重新下载，产物就会被覆盖成 body。
func TestDownloadFileSkipsCompleteWithoutControlFile(t *testing.T) {
	body := []byte("0123456789")
	srv, hits := newAria2TestServer(t, body)
	dest := filepath.Join(t.TempDir(), "out.bin")
	local := []byte("ABCDEFGHIJ") // 同长不同内容：跳过时不得被改写
	if err := os.WriteFile(dest, local, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("完整文件应当直接跳过：%v", err)
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Errorf("真完整的文件只该有 1 次权威总长复核 GET，实际 %d 次", n)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, local) {
		t.Errorf("跳过时不该改动产物：%q", got)
	}
}

// TestFailedDownloadKeepsAria2ControlFile 钉住 t68 ②：下载**失败**时控制文件必须留着
// （它是 aria2c 续传的凭证，删了就得从头再下）。
func TestFailedDownloadKeepsAria2ControlFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "fail.bin")
	if err := os.WriteFile(aria2ControlPath(dest), []byte("control"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/a.m4s", dest, cfg); err == nil {
		t.Fatal("服务器 500 时应当报错")
	}
	if _, err := os.Stat(aria2ControlPath(dest)); err != nil {
		t.Errorf("失败后控制文件必须保留（续传凭证）：%v", err)
	}
}
