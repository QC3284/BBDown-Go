package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 页重试的接线级回归（上游 ffc0905/c1a02a0）：
//   首轮下载失败 -> 页面重试 -> playurl 返回**重排且地址刷新**的音轨列表。
// 交互选中的那条轨道必须按身份绑定回新列表；手选轨道消失时必须显式失败。
// 只测 resolve 辅助函数不够——撤掉 downloadOnePage 里的接线时用例也必须变红。

type dashRetryHarness struct {
	client   *util.HTTPClient
	p        *parser.Parser
	page     entity.Page
	vInfo    *entity.VInfo
	cfg      config.MyOption
	mu       sync.Mutex
	cdnPaths []string // 假 CDN 收到的全部请求路径（按序）
}

// dashAudioTrackJSON 是一条音轨的 playurl JSON 片段（单引号模板，最后统一换双引号）。
func dashAudioTrackJSON(id, codecs string, bandwidth int64, url string) string {
	return fmt.Sprintf("{'id':%s,'codecid':0,'codecs':'%s','bandwidth':%d,'base_url':'%s'}", id, codecs, bandwidth, url)
}

func dashAudioPlayURL(cdnURL string, tracks ...string) string {
	tmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[" + strings.Join(tracks, ",") + "]}}}"
	return strings.ReplaceAll(tmpl, "'", string('"'))
}

// newDashRetryHarness 造一个「首轮必失败」的重试基座：
//   - 假 API：第一次含 playurl 的请求回 playURL1，之后回 playURL2；
//     （player/wbi/v2 的章节请求不属于 playurl，不计入。）
//   - 假 CDN：路径含 "-1.m4s"（首轮地址）一律 500，其余正常回字节。
func newDashRetryHarness(t *testing.T, playURL1, playURL2 string) *dashRetryHarness {
	t.Helper()
	t.Chdir(t.TempDir())

	payload := make([]byte, 32<<10)
	for i := range payload {
		payload[i] = byte(i % 233)
	}
	h := &dashRetryHarness{}
	// cdnTouched：假 CDN 只要收到过一次请求（首轮下载已开始/已失败），API 就改回重试版 playurl。
	// 用它而不是数 playurl 请求次数——单次解析可能发多次 playurl（实测踩过：首轮就拿到重试版）。
	var cdnTouched atomic.Bool
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnTouched.Store(true)
		h.mu.Lock()
		h.cdnPaths = append(h.cdnPaths, r.URL.Path)
		h.mu.Unlock()
		if strings.Contains(r.URL.Path, "-1.m4s") {
			http.Error(w, "first attempt is wired to fail", http.StatusInternalServerError)
			return
		}
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(payload))
	}))
	t.Cleanup(cdn.Close)

	playURL1 = strings.ReplaceAll(playURL1, "__CDN__", cdn.URL)
	playURL2 = strings.ReplaceAll(playURL2, "__CDN__", cdn.URL)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := playURL1
		if cdnTouched.Load() {
			body = playURL2
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)

	h.client = util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(api.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	h.p = parser.NewParser(h.client, pcfg)
	h.page = entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	h.vInfo = &entity.VInfo{Title: "t", PagesInfo: []entity.Page{h.page}}
	h.cfg = config.DefaultMyOption()
	h.cfg.AudioOnly = true
	h.cfg.SkipCover = true
	h.cfg.SkipSubtitle = true
	h.cfg.SkipMux = true
	h.cfg.ForceReplaceHost = false
	h.cfg.AllowPcdn = true
	h.cfg.RetryDelay = 1
	h.cfg.Interactive = true
	return h
}

func (h *dashRetryHarness) run(t *testing.T) (bool, string) {
	t.Helper()
	cfg := h.cfg
	dlCfg := download.DownloadConfig{Client: h.client, RetryCount: 1, RetryDelayMs: 1}
	var ok bool
	out := captureStdout(t, func() {
		wf := New(cfg, h.client)
		ok = wf.downloadOnePage(context.Background(), h.p, h.page, h.vInfo, []entity.Page{h.page},
			"av1", "out.m4a", "web", map[string]int{}, map[string]int{}, "", "", dlCfg, false, nil)
	})
	return ok, out
}

func (h *dashRetryHarness) requestedPaths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.cdnPaths...)
}

// 首轮：排序后 [30232-300, 30280-200, 30250-100]，输入 1 选中 30280（aac）。
// 重试：排序后 [30232-300, 30250-250, 30280-160]——旧下标 1 会落到 30250（错），
// 按身份绑定才会继续取 30280 的刷新地址。
func dashRetryPlayURLs() (string, string) {
	first := dashAudioPlayURL("__CDN__",
		dashAudioTrackJSON("30232", "ec-3", 300, "__CDN__/a-30232-1.m4s"),
		dashAudioTrackJSON("30280", "mp4a.40.2", 200, "__CDN__/a-30280-1.m4s"),
		dashAudioTrackJSON("30250", "ec-3", 100, "__CDN__/a-30250-1.m4s"),
	)
	second := dashAudioPlayURL("__CDN__",
		dashAudioTrackJSON("30232", "ec-3", 300, "__CDN__/a-30232-2.m4s"),
		dashAudioTrackJSON("30250", "ec-3", 250, "__CDN__/a-30250-2.m4s"),
		dashAudioTrackJSON("30280", "mp4a.40.2", 160, "__CDN__/a-30280-2.m4s"),
	)
	return first, second
}

// TestPageRetryRebindsManualAudioSelectionByIdentity 钉住 ffc0905 的接线：
// 重试后按身份选回 30280 的刷新地址，而不是旧下标 1（那会拿到 30250 的地址）。
func TestPageRetryRebindsManualAudioSelectionByIdentity(t *testing.T) {
	first, second := dashRetryPlayURLs()
	h := newDashRetryHarness(t, first, second)
	setStdin(t, "1\n")

	ok, out := h.run(t)
	if !ok {
		t.Fatalf("重试后应成功，实际失败；输出：%s", out)
	}
	if _, err := os.Stat("out.m4a"); err != nil {
		t.Fatalf("产物 out.m4a 不存在: %v", err)
	}
	paths := h.requestedPaths()
	if len(paths) == 0 {
		t.Fatal("假 CDN 没收到任何请求：用例没走到下载路径")
	}
	if paths[0] != "/a-30280-1.m4s" {
		t.Fatalf("首轮应下载手选轨道 30280，实际第一个请求是 %q（全部 %v）", paths[0], paths)
	}
	foundResolved := false
	for _, p := range paths {
		if p == "/a-30280-2.m4s" {
			foundResolved = true
		}
		if strings.Contains(p, "30250-2.m4s") {
			t.Fatalf("重试按旧下标选了 30250（另一个等身份轨道）：%v", paths)
		}
	}
	if !foundResolved {
		t.Fatalf("重试应下载按身份绑定回的 30280 刷新地址，实际请求：%v", paths)
	}
}

// TestPageRetryFailsWhenManualSelectionDisappears 钉住 c1a02a0 的接线：
// 重试返回的列表里没有手选轨道时必须显式失败，不能悄悄改用别的轨道。
func TestPageRetryFailsWhenManualSelectionDisappears(t *testing.T) {
	first, _ := dashRetryPlayURLs()
	second := dashAudioPlayURL("__CDN__",
		dashAudioTrackJSON("30232", "ec-3", 300, "__CDN__/a-30232-2.m4s"),
		dashAudioTrackJSON("30250", "ec-3", 250, "__CDN__/a-30250-2.m4s"),
	)
	h := newDashRetryHarness(t, first, second)
	setStdin(t, "1\n")

	ok, out := h.run(t)
	if ok {
		t.Fatalf("手选轨道消失时页面必须失败，实际成功；输出：%s", out)
	}
	if !strings.Contains(out, "重试时未找到之前选择的音频流") {
		t.Fatalf("失败原因应明确指出手选音频流消失，实际输出：%s", out)
	}
	if _, err := os.Stat("out.m4a"); !os.IsNotExist(err) {
		t.Fatalf("失败时不应产出 out.m4a（err=%v）", err)
	}
	for _, p := range h.requestedPaths() {
		if strings.Contains(p, "-2.m4s") {
			t.Fatalf("解析阶段就应失败，不该发出第二轮下载请求：%v", h.requestedPaths())
		}
	}
}
