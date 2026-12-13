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
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 本文件钉住 qa task-17 F2-1：--skip-mux / --cover-only / --sub-only / --danmaku-only /
// FLV 分段这些提前返回路径必须把 pageProduct 指向真实存在的产物，否则页间聚合行 stat
// 失败、累计恒为 0（audio-only + --skip-mux 的父目录修复见 page_product_fixb_test.go）。

// TestRunSkipMuxPageProductsPointAtRealFiles 属 Fix-B，已拆到 page_product_fixb_test.go。

// TestVideoOnlySkipMuxPageProductIsRawTrack 钉住 F2-1 的主路径：--video-only --skip-mux
// 保留原始视频轨时，主产物是分P工作目录里的那条轨道，而不是从未创建的 savePath。
// 变异验证：删掉 skip-mux 分支里的 pageProduct 赋值 → pageProduct 退回 "out.mp4"（不存在）→ 红。
func TestVideoOnlySkipMuxPageProductIsRawTrack(t *testing.T) {
	wf, p, page, vInfo := newVideoSkipMuxHarness(t)
	var ok bool
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(context.Background(), p, page, vInfo,
			[]entity.Page{page}, "av1", "out", "web",
			map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: wf.HTTPClient, RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	if !ok {
		t.Fatalf("--video-only --skip-mux 应下载成功，输出: %s", out)
	}
	if wf.pageProduct == "" || wf.pageProduct == "out.mp4" {
		t.Fatalf("pageProduct 应指向真实视频轨，实际 %q", wf.pageProduct)
	}
	if !strings.HasPrefix(wf.pageProduct, "1"+string(os.PathSeparator)) {
		t.Fatalf("pageProduct 应位于分P工作目录，实际 %q", wf.pageProduct)
	}
	if _, err := os.Stat(wf.pageProduct); err != nil {
		t.Fatalf("pageProduct 指向的轨道应存在: %v", err)
	}
	if _, err := os.Stat("out.mp4"); !os.IsNotExist(err) {
		t.Fatalf("--skip-mux 不应产出 savePath out.mp4（stat err=%v）", err)
	}
}

// newVideoSkipMuxHarness 是 m3u/legacy 基座的多轨变体：playurl 同时给视频轨与音频轨，
// 配置只下视频且不混流。
func newVideoSkipMuxHarness(t *testing.T) (*Workflow, *parser.Parser, entity.Page, *entity.VInfo) {
	t.Helper()
	t.Chdir(t.TempDir())

	body := make([]byte, 32<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(cdn.Close)

	playTmpl := "{'code':0,'data':{'dash':{'duration':100," +
		"'video':[{'id':80,'codecid':7,'bandwidth':2000000,'width':1920,'height':1080," +
		"'frame_rate':'30','base_url':'%s/v.m4s'}]," +
		"'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.VideoOnly = true
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	wf := New(cfg, client)

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}
	return wf, p, page, vInfo
}

// TestCoverOnlyPageProductIsCoverFile 钉住 --cover-only 的提前返回：主产物是封面文件，
// 不是从未创建的 savePath（"out.mp4"）。变异验证：删掉该分支的 pageProduct 赋值 → 红。
func TestCoverOnlyPageProductIsCoverFile(t *testing.T) {
	t.Chdir(t.TempDir())

	body := make([]byte, 8<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "cover.jpg", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(cdn.Close)

	playTmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.CoverOnly = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	wf := New(cfg, client)

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100, Cover: cdn.URL + "/cover.jpg"}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}

	var ok bool
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(context.Background(), p, page, vInfo,
			[]entity.Page{page}, "av1", "out", "web",
			map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: client, RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	if !ok {
		t.Fatalf("--cover-only 应下载成功，输出: %s", out)
	}
	if wf.pageProduct != "out.jpg" {
		t.Fatalf("pageProduct = %q，want 封面 out.jpg", wf.pageProduct)
	}
	if _, err := os.Stat("out.jpg"); err != nil {
		t.Fatalf("封面产物应存在: %v", err)
	}
}

// TestFLVSkipMuxPageProductIsMergedFLV 钉住 FLV 分段分支（durl Clips）的 --skip-mux 提前
// 返回：合并出来的 .mp4 就是产物，pageProduct 必须指向它，而不是从未创建的 savePath。
// 变异验证：删掉 FLV 分支的 "w.pageProduct = videoPath" → pageProduct 退回 "out.mp4" → 红。
func TestFLVSkipMuxPageProductIsMergedFLV(t *testing.T) {
	t.Chdir(t.TempDir())

	body := make([]byte, 32<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(cdn.Close)

	// FLV/durl 形态：视频轨没有 base_url，只有 data.durl 分段；accept_quality 供 Dfns。
	playTmpl := "{'code':0,'data':{'quality':'80','video_codecid':'7','timelength':100000," +
		"'accept_quality':[80],'durl':[{'url':'%s/v.m4s','length':100000,'size':32768}]}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	wf := New(cfg, client)

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}

	var ok bool
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(context.Background(), p, page, vInfo,
			[]entity.Page{page}, "av1", "out", "web",
			map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: client, RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	if !ok {
		t.Fatalf("FLV --skip-mux 应下载成功，输出: %s", out)
	}
	want := filepath.Join("1", "1.P1.2.mp4")
	if wf.pageProduct != want {
		t.Fatalf("pageProduct = %q，want 合并后的 FLV 产物 %q", wf.pageProduct, want)
	}
	if info, err := os.Stat(want); err != nil || info.Size() <= 0 {
		t.Fatalf("FLV 产物应存在且非空（stat err=%v）", err)
	}
	if _, err := os.Stat("out.mp4"); !os.IsNotExist(err) {
		t.Fatalf("--skip-mux 不应产出 savePath out.mp4（stat err=%v）", err)
	}
}

// TestDanmakuOnlyPageProductIsASSFile 钉住 --danmaku-only 的提前返回：产物是弹幕 ASS/Xml，
// 不是 savePath（"out.m4a"）。变异验证：删掉 DanmakuOnly 的 pageProduct 赋值 → 红。
func TestDanmakuOnlyPageProductIsASSFile(t *testing.T) {
	t.Chdir(t.TempDir())

	xmlBody := `<?xml version="1.0" encoding="UTF-8"?><i><d p="1.00,1,25,16777215,0,0,abcdef,0">hi</d></i>`
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlBody))
	}))
	t.Cleanup(cdn.Close)
	restoreURL := danmakuCommentURL
	danmakuCommentURL = cdn.URL + "/%s.xml"
	t.Cleanup(func() { danmakuCommentURL = restoreURL })

	playTmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.AudioOnly = true
	cfg.DanmakuOnly = true
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	wf := New(cfg, client)

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}

	var ok bool
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(context.Background(), p, page, vInfo,
			[]entity.Page{page}, "av1", "out", "web",
			map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: client, RetryCount: 1, RetryDelayMs: 1}, true, nil)
	})
	if !ok {
		t.Fatalf("--danmaku-only 应成功，输出: %s", out)
	}
	if wf.pageProduct != "out.ass" {
		t.Fatalf("pageProduct = %q，want 弹幕 ASS out.ass", wf.pageProduct)
	}
	if info, err := os.Stat("out.ass"); err != nil || info.Size() <= 0 {
		t.Fatalf("弹幕 ASS 产物应存在且非空（stat err=%v）", err)
	}
}

// TestSubOnlyPageProductIsRenamedSubtitle 钉住 --sub-only 的提前返回：字幕文件被改名成
// 目标名后就是产物，pageProduct 必须指向它，而不是 savePath（"out.m4a"）。
// 变异验证：删掉 SubOnly 循环里的 pageProduct 赋值 → 红。
func TestSubOnlyPageProductIsRenamedSubtitle(t *testing.T) {
	t.Chdir(t.TempDir())

	subJSON := `{"body":[{"from":0,"to":1,"content":"hi"}]}`
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(subJSON))
	}))
	t.Cleanup(cdn.Close)

	playTmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.AudioOnly = true
	cfg.SubOnly = true
	cfg.SkipCover = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1
	wf := New(cfg, client)

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}
	// 字幕清单走接缝注入：本用例只钉「--sub-only 落盘后的 pageProduct」，字幕接口在 util
	// 里已有自己的离线用例，不在编排层重复打桩（downloadOnePage 会重建 subsCache，直接塞
	// 缓存会被清掉）。
	restoreFetch := subtitleFetcher
	subtitleFetcher = func(_ context.Context, _ *util.HTTPClient, _, _, _ string, _ int, _ bool, _ string) ([]entity.Subtitle, error) {
		return []entity.Subtitle{{Lan: "chi", URL: cdn.URL + "/sub.json", Path: "raw.srt"}}, nil
	}
	t.Cleanup(func() { subtitleFetcher = restoreFetch })

	var ok bool
	out := captureStdout(t, func() {
		ok = wf.downloadOnePage(context.Background(), p, page, vInfo,
			[]entity.Page{page}, "av1", "out", "web",
			map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: client, RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	if !ok {
		t.Fatalf("--sub-only 应成功，输出: %s", out)
	}
	want := "out.chi.srt"
	if wf.pageProduct != want {
		t.Fatalf("pageProduct = %q，want 字幕产物 %q", wf.pageProduct, want)
	}
	if info, err := os.Stat(want); err != nil || info.Size() <= 0 {
		t.Fatalf("字幕产物应存在且非空（stat err=%v）", err)
	}
	if _, err := os.Stat("raw.srt"); !os.IsNotExist(err) {
		t.Fatalf("落盘后原始字幕应已改名（stat err=%v）", err)
	}
}
