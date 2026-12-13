package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// TestLegacyPageWidths 钉住「历史补零宽度」的集合：
// 现行命名用 digits(pagesCount) 位，旧版曾用固定两位（Go 重写 2e3742f）与 1~3 位（上游 C#），
// 三者并集再排除当前宽度。
func TestLegacyPageWidths(t *testing.T) {
	const token = "t/[P<pageNumberWithZero>]t"
	cases := []struct {
		name       string
		format     string
		pagesCount int
		want       []int
	}{
		{"5P 当前一位，旧两位/三位", token, 5, []int{2, 3}},
		{"12P 当前两位，旧一位/三位", token, 12, []int{1, 3}},
		{"120P 当前三位，旧一位/两位", token, 120, []int{1, 2}},
		{"1200P 当前四位，旧一位/两位/三位", token, 1200, []int{1, 2, 3}},
		{"单P 也要识别历史补零（连载番剧未完结 -p 单集仍用多P模板）", token, 1, []int{2, 3}},
		{"零P 与单页同公式（真实流程不会出现 0 页）", token, 0, []int{2, 3}},
		{"模板不含补零占位符", "t/<videoTitle>", 12, nil},
		{"--no-padding-page-num 的 <pageNumber> 无历史差异", "t/[P<pageNumber>]t", 12, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := legacyPageWidths(c.format, c.pagesCount); !reflect.DeepEqual(got, c.want) {
				t.Errorf("legacyPageWidths(%q, %d) = %v, want %v", c.format, c.pagesCount, got, c.want)
			}
		})
	}
}

// TestFormatPageWidth 只替换补零占位符，其余占位符留给 FormatSavePath。
func TestFormatPageWidth(t *testing.T) {
	cases := []struct {
		format string
		width  int
		index  int
		want   string
	}{
		{"[P<pageNumberWithZero>]t", 1, 7, "[P7]t"},
		{"[P<pageNumberWithZero>]t", 2, 7, "[P07]t"},
		{"[P<pageNumberWithZero>]t", 3, 7, "[P007]t"},
		{"<videoTitle>/[P<pageNumberWithZero>]t", 2, 7, "<videoTitle>/[P07]t"},
	}
	for _, c := range cases {
		if got := formatPageWidth(c.format, c.width, c.index); got != c.want {
			t.Errorf("formatPageWidth(%q, %d, %d) = %q, want %q", c.format, c.width, c.index, got, c.want)
		}
	}
}

// legacySkipHarness 复用 m3u_wiring_test.go 的离线回放基座：假 playurl + 假 CDN，
// 并统计 CDN 命中次数——「跳过下载」必须表现为 0 次请求。
type legacySkipHarness struct {
	wf       *Workflow
	p        *parser.Parser
	page     entity.Page
	allPages []entity.Page
	vInfo    *entity.VInfo
	cdnHits  *int
}

func newLegacySkipHarness(t *testing.T, pagesCount int) *legacySkipHarness {
	t.Helper()
	t.Chdir(t.TempDir())

	body := make([]byte, 32<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	hits := 0
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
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

	pages := make([]entity.Page, pagesCount)
	for i := range pages {
		pages[i] = entity.Page{Index: i + 1, Aid: "1", Cid: fmt.Sprintf("%d", i+2), Title: fmt.Sprintf("t%d", i+1), Dur: 100}
	}
	page := pages[0]
	return &legacySkipHarness{
		wf:       wf,
		p:        p,
		page:     page,
		allPages: pages,
		vInfo:    &entity.VInfo{Title: "t", PagesInfo: pages},
		cdnHits:  &hits,
	}
}

func (h *legacySkipHarness) run(t *testing.T, format string) (bool, string) {
	t.Helper()
	var ok bool
	out := captureStdout(t, func() {
		ok = h.wf.downloadOnePage(context.Background(), h.p, h.page, h.vInfo, h.allPages,
			"av1", format, "web", map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil), RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	return ok, out
}

// TestDownloadOnePageSkipsLegacyPaddedProduct 端到端钉住 BBDownT 1f39177：
// 本页新命名不存在、但历史补零命名的产物已存在时，必须按「已存在, 跳过下载」处理，
// 不能重下一次并在旁边多出第二份文件。
//
// 变异验证：把 downloadOnePage 的存在性检查从 existingProductPath(candidates) 改回
// 只看 savePath → 四个正例都红（CDN 命中数从 0 变正、旧产物旁多出新产物）。
func TestDownloadOnePageSkipsLegacyPaddedProduct(t *testing.T) {
	const format = "[P<pageNumberWithZero>]t"

	t.Run("旧两位补零 [P1]", func(t *testing.T) {
		h := newLegacySkipHarness(t, 12)
		if err := os.WriteFile("[P1]t.m4a", []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, out := h.run(t, format)
		if !ok || !strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("应以「已存在」判成功，实际 ok=%v 输出=%s", ok, out)
		}
		if *h.cdnHits != 0 {
			t.Errorf("跳过分支不应再请求 CDN，实际 %d 次", *h.cdnHits)
		}
		if _, err := os.Stat("[P01]t.m4a"); !os.IsNotExist(err) {
			t.Errorf("不应产出当前命名的第二份文件，Stat err=%v", err)
		}
		if got, err := os.ReadFile("[P1]t.m4a"); err != nil || string(got) != "legacy" {
			t.Errorf("历史产物不应被改写，内容 %q err=%v", got, err)
		}
	})

	t.Run("旧三位补零 [P001]", func(t *testing.T) {
		h := newLegacySkipHarness(t, 12)
		if err := os.WriteFile("[P001]t.m4a", []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, out := h.run(t, format)
		if !ok || !strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("应以「已存在」判成功，实际 ok=%v 输出=%s", ok, out)
		}
		if *h.cdnHits != 0 {
			t.Errorf("跳过分支不应再请求 CDN，实际 %d 次", *h.cdnHits)
		}
		if _, err := os.Stat("[P01]t.m4a"); !os.IsNotExist(err) {
			t.Errorf("不应产出当前命名的第二份文件，Stat err=%v", err)
		}
	})

	t.Run("当前一位补零页识别旧两位补零", func(t *testing.T) {
		h := newLegacySkipHarness(t, 5)
		if err := os.WriteFile("[P01]t.m4a", []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, out := h.run(t, format)
		if !ok || !strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("应以「已存在」判成功，实际 ok=%v 输出=%s", ok, out)
		}
		if *h.cdnHits != 0 {
			t.Errorf("跳过分支不应再请求 CDN，实际 %d 次", *h.cdnHits)
		}
		if _, err := os.Stat("[P1]t.m4a"); !os.IsNotExist(err) {
			t.Errorf("不应产出当前命名的第二份文件，Stat err=%v", err)
		}
	})

	t.Run("其他分P的补零文件不算本页", func(t *testing.T) {
		h := newLegacySkipHarness(t, 12)
		for _, p := range []string{"[P10]t.m4a", "[P010]t.m4a"} {
			if err := os.WriteFile(p, []byte("other-page"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ok, out := h.run(t, format)
		if !ok {
			t.Fatalf("其他分P的文件不构成跳过，本页应正常下载：%s", out)
		}
		if strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("其他分P的文件被误认成本页产物：%s", out)
		}
		if *h.cdnHits == 0 {
			t.Error("本页产物不存在时应真实请求 CDN")
		}
		info, err := os.Stat("[P01]t.m4a")
		if err != nil || info.Size() == 0 {
			t.Fatalf("应产出当前命名的本页产物，Stat err=%v", err)
		}
	})

	t.Run("单页也要识别旧两位补零（qa task-28 F2）", func(t *testing.T) {
		h := newLegacySkipHarness(t, 1)
		if err := os.WriteFile("[P01]t.m4a", []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, out := h.run(t, format)
		if !ok || !strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("单页 + 旧补零产物应以「已存在」判成功，实际 ok=%v 输出=%s", ok, out)
		}
		if *h.cdnHits != 0 {
			t.Errorf("跳过分支不应再请求 CDN，实际 %d 次", *h.cdnHits)
		}
		if _, err := os.Stat("[P1]t.m4a"); !os.IsNotExist(err) {
			t.Errorf("不应产出当前命名的第二份文件，Stat err=%v", err)
		}
		if got, err := os.ReadFile("[P01]t.m4a"); err != nil || string(got) != "legacy" {
			t.Errorf("历史产物不应被改写，内容 %q err=%v", got, err)
		}
	})
}
