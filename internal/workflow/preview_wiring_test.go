package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// previewWiringHarness 复用 m3u_wiring_test.go 的离线回放基座（假 playurl + 假 CDN），
// 但把「页面声明时长」做成参数：试看门是按时长交叉校验判定的，只有让 page.Dur 与
// playurl 实际时长（固定 100 秒）拉开差距，才能区分「接线生效」与「接线被撤」。
type previewWiringHarness struct {
	wf      *Workflow
	p       *parser.Parser
	page    entity.Page
	vInfo   *entity.VInfo
	cdnHits *int
}

func newPreviewWiringHarness(t *testing.T, pageDur int) *previewWiringHarness {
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

	// playurl 的实际时长固定 100 秒；单引号模板再换成双引号，少写转义。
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

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: pageDur}
	return &previewWiringHarness{
		wf:      wf,
		p:       p,
		page:    page,
		vInfo:   &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}},
		cdnHits: &hits,
	}
}

func (h *previewWiringHarness) run(t *testing.T, aidOri string) (bool, string) {
	t.Helper()
	var ok bool
	out := captureStdout(t, func() {
		ok = h.wf.downloadOnePage(context.Background(), h.p, h.page, h.vInfo, []entity.Page{h.page},
			aidOri, "out.m4a", "web", map[string]int{}, map[string]int{}, "", "",
			download.DownloadConfig{Client: util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil), RetryCount: 1, RetryDelayMs: 1}, false, nil)
	})
	return ok, out
}

// TestPreviewGateWiringUsesBangumiDeclaredDuration 是 C2 修复的**生产接线**回归
// （qa task-25 F2）：preview_duration_test.go 只直接调用 previewDeclaredDuration /
// util.InspectUpower，撤掉 downloadOnePage 里的 declaredDur := previewDeclaredDuration(...)
// 改回 declaredDur := page.Dur 时仍然全绿，钉不住接线。
//
// 场景：国内番剧正片 ep，season 秒时长 400s、playurl 实际 100s——若直接把 page.Dur
// 交给交叉校验必然判成试看片段；接线生效时声明时长置 0，跳过时长维度正常下载。
//
// 变异验证（编辑器改回、不 commit）：把 declaredDur 改回 page.Dur → 本用例第一个子测试红
// （误报充电专属视频并跳过下载，ok=false、无 out.m4a）；第二个子测试（AV 稿件保持原判定）
// 在前置场景中证明 400s 对 100s 确实会触发试看判定，红色不是空转。
func TestPreviewGateWiringUsesBangumiDeclaredDuration(t *testing.T) {
	// 前置：本用例的时长组合在「未收紧」时确实会触发试看判定，否则用例只是空转。
	if legacy := util.InspectUpower(false, false, 400, 100); !legacy.IsPreview {
		t.Fatalf("前置场景失效：声明 400s 对实际 100s 应触发试看判定，实际 %+v", legacy)
	}

	t.Run("国内番剧正片不误报试看且正常下载", func(t *testing.T) {
		h := newPreviewWiringHarness(t, 400)
		ok, out := h.run(t, "ep:32374")
		if !ok {
			t.Fatalf("国内番剧正片应正常下载（试看门接线失效？实际 ok=false），输出: %s", out)
		}
		for _, bad := range []string{"充电专属视频", "已跳过。如需下载试看片段"} {
			if strings.Contains(out, bad) {
				t.Errorf("国内番剧正片被误报试看片段（%q），输出: %s", bad, out)
			}
		}
		info, err := os.Stat("out.m4a")
		if err != nil || info.Size() == 0 {
			t.Fatalf("正常下载应产出 out.m4a，Stat err=%v，输出: %s", err, out)
		}
		if *h.cdnHits == 0 {
			t.Error("正常下载应真实请求 CDN")
		}
	})

	t.Run("AV稿件仍按原判定拦截", func(t *testing.T) {
		h := newPreviewWiringHarness(t, 400)
		ok, out := h.run(t, "av170001")
		if ok {
			t.Fatalf("AV 稿件声明 400s 对实际 100s 应判试看并跳过，实际 ok=true，输出: %s", out)
		}
		if !strings.Contains(out, "充电专属视频") {
			t.Errorf("AV 稿件试看拦截应打出警告，输出: %s", out)
		}
		if _, err := os.Stat("out.m4a"); !os.IsNotExist(err) {
			t.Errorf("试看拦截不应产出文件，Stat err=%v", err)
		}
	})
}
