package workflow

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/fetcher"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// pageFailureHarness 与 archiveRunHarness 同一套假网络（本地解析的 av 地址、合成多分P
// 稿件、假 TLS playurl、假 CDN），区别只在 CDN 恒失败：用它把 downloadOnePage 的
// 失败出口跑成真实的 Run 级失败（UI Gap2-A 的数据源）。
type pageFailureHarness struct {
	t   *testing.T
	cfg config.MyOption
	wf  *Workflow
}

func newPageFailureHarness(t *testing.T, pageCount int) *pageFailureHarness {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cdn boom", http.StatusInternalServerError)
	}))
	t.Cleanup(cdn.Close)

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
	cfg.Host = strings.TrimPrefix(srv.URL, "https://")
	cfg.TvHost = cfg.Host
	cfg.EpHost = cfg.Host

	pages := make([]entity.Page, 0, pageCount)
	for i := 1; i <= pageCount; i++ {
		pages = append(pages, entity.Page{Index: i, Aid: "1", Cid: fmt.Sprintf("%d", i+1), Title: fmt.Sprintf("P%d", i), Dur: 100})
	}
	h := &pageFailureHarness{t: t, cfg: cfg}

	origAppDir := appDirFunc
	appDirFunc = func() string { return dir }
	origFetch := fetchVideoInfo
	fetchVideoInfo = func(ctx context.Context, f fetcher.Fetcher, aidOri string) (*entity.VInfo, error) {
		return &entity.VInfo{Title: "多P稿件", PagesInfo: pages}, nil
	}
	// 3.2.0 J：章节与 web 字幕合并成一次播放器元数据请求；这两个基座是 AudioOnly+--skip-mux，
	// 门槛本来就不会发请求，换掉接缝只是防止日后门槛变动把用例拖到真实网络。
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

func (h *pageFailureHarness) run() (string, error) {
	h.wf = New(h.cfg, util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil))
	var runErr error
	out := captureStdout(h.t, func() { runErr = h.wf.Run(context.Background()) })
	return out, runErr
}

// TestRunCollectsPageFailures 钉住 UI Gap2-A 的数据源：Run 跑完后 PageFailures 必须带上
// 每个失败分P 的序号/阶段/原因，PageTotalPages 报出计划页数，且错误文案仍是 3.1.x 的
// 「共 N 个分P下载失败」不变。
//
// 变异验证：删掉 runPageLoop 里把 *w.pageFailure 追加进 PageFailures 的那段 → 本用例红。
func TestRunCollectsPageFailures(t *testing.T) {
	h := newPageFailureHarness(t, 2)
	out, err := h.run()
	if err == nil {
		t.Fatal("CDN 恒 500 时 Run 应当失败")
	}
	if !strings.Contains(err.Error(), "共 2 个分P下载失败") {
		t.Fatalf("失败错误文案应保持「共 N 个分P下载失败」：%v", err)
	}
	if h.wf.PageTotalPages != 2 {
		t.Fatalf("PageTotalPages 应为计划页数 2，实际 %d", h.wf.PageTotalPages)
	}
	if len(h.wf.PageFailures) != 2 {
		t.Fatalf("两个分P都失败时应收 2 条 PageFailures，实际 %d 条：%+v", len(h.wf.PageFailures), h.wf.PageFailures)
	}
	for i, page := range h.wf.PageFailures {
		if page.Index != i+1 {
			t.Errorf("第 %d 条失败应属于 P%d，实际 P%d", i+1, i+1, page.Index)
		}
		if page.Stage != pageStageDownload {
			t.Errorf("P%d 的失败阶段应为「%s」，实际「%s」", page.Index, pageStageDownload, page.Stage)
		}
		if !strings.Contains(page.Reason, "音频下载失败") {
			t.Errorf("P%d 的失败原因应保留现场日志文案，实际 %q", page.Index, page.Reason)
		}
	}
	// 失败原因与屏幕上的日志同一句：阶段词与下载失败同现，用户对照日志不会对不上。
	if !strings.Contains(out, "音频下载失败") {
		t.Fatalf("屏幕日志应含下载失败原因，实际输出：%s", out)
	}
}

// TestRunOrderedFailureIndicesForSelectedPages 钉住「失败清单按实际处理顺序」：只选 P2/P3
// 时清单只含这两页，序号不被 renumber（P2、P3 而不是 1、2）。
func TestRunOrderedFailureIndicesForSelectedPages(t *testing.T) {
	h := newPageFailureHarness(t, 3)
	h.cfg.SelectPage = "2,3"
	_, err := h.run()
	if err == nil {
		t.Fatal("CDN 恒 500 时 Run 应当失败")
	}
	if h.wf.PageTotalPages != 2 {
		t.Fatalf("只选 2 页时 PageTotalPages 应为 2，实际 %d", h.wf.PageTotalPages)
	}
	if len(h.wf.PageFailures) != 2 {
		t.Fatalf("应收到 2 条 PageFailures，实际 %d", len(h.wf.PageFailures))
	}
	if h.wf.PageFailures[0].Index != 2 || h.wf.PageFailures[1].Index != 3 {
		t.Fatalf("失败序号应按 P2、P3 记录，实际 %+v", h.wf.PageFailures)
	}
}
