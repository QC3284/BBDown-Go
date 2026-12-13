package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 播放器元数据请求（player/wbi/v2）按「产物到底用不用得到章节/字幕」开关：
//
//   - -I（--only-show-info）只打印流信息，混流在它之前就返回了 → 章节没有去处（ROADMAP O2）；
//   - AudioOnly + --skip-mux 等跳过混流的组合同样不需要章节（3.2.0 J，上游 c202c83 的 includeChapters）；
//   - 需要混流时章节要写进产物元数据 → 必须抓（否则上面的断言对「无条件跳过」也成立）。
//
// 请求 URL 硬编码 api.bilibili.com（与上游一致），假服务器拦不下它，所以用接缝计数——
// 既能离线断言，也刚好钉住门槛。
//
// 变异验证：把 downloadOnePage 里的 w.fetchPagePlayerMetadata 换成无条件调用 → 前两行变红；
// 把 includeChapters 门槛改成恒真 → 第二行变红。
func TestChapterMetadataGatingSkipsPlayerMetadata(t *testing.T) {
	t.Chdir(t.TempDir())

	var calls atomic.Int64
	orig := playerMetadataFunc
	playerMetadataFunc = func(context.Context, *util.HTTPClient, string, string, bool, bool) playerMetadata {
		calls.Add(1)
		return playerMetadata{}
	}
	t.Cleanup(func() { playerMetadataFunc = orig })

	body := make([]byte, 32<<10)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	defer cdn.Close()

	playTmpl := "{'code':0,'data':{'dash':{'duration':100," +
		"'video':[{'id':80,'codecid':7,'codecs':'avc1.640032','bandwidth':2000000,'width':1920,'height':1080,'frame_rate':'30','base_url':'%s/v.m4s'}]," +
		"'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL, cdn.URL), "'", string('"'))
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	defer api.Close()

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(api.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"
	p := parser.NewParser(client, pcfg)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	vInfo := &entity.VInfo{Title: "t", PagesInfo: []entity.Page{page}}
	pages := []entity.Page{page}

	run := func(cfg config.MyOption) {
		captureStdout(t, func() {
			wfRun(cfg, client, p, page, vInfo, pages, download.DownloadConfig{Client: client, RetryCount: 2, RetryDelayMs: 1})
		})
	}

	// 1) -I：只打印流，章节用不到 → 不该调用。
	cfgShow := config.DefaultMyOption()
	cfgShow.OnlyShowInfo = true
	cfgShow.SkipCover = true
	run(cfgShow)
	if n := calls.Load(); n != 0 {
		t.Errorf("-I 模式抓了 %d 次播放器元数据，期望 0 次", n)
	}

	// 2) AudioOnly + --skip-mux：没有混流产物，章节同样用不到（3.2.0 J 收紧，旧行为会白发一次）。
	calls.Store(0)
	cfgNoMux := config.DefaultMyOption()
	cfgNoMux.AudioOnly = true
	cfgNoMux.SkipMux = true
	cfgNoMux.SkipSubtitle = true
	cfgNoMux.SkipCover = true
	cfgNoMux.RetryDelay = 1
	run(cfgNoMux)
	if n := calls.Load(); n != 0 {
		t.Errorf("--skip-mux 不产出混流产物，却抓了 %d 次播放器元数据，期望 0 次", n)
	}

	// 3) 需要混流：章节要进产物 → 必须抓（这个夹具没有 ffmpeg，页面会失败并走满页面级重试，
	// 每轮都重抓章节，与上游一致；这里只要求「抓过」）。
	calls.Store(0)
	cfgFull := config.DefaultMyOption()
	cfgFull.SkipCover = true
	cfgFull.SkipSubtitle = true
	cfgFull.RetryDelay = 1
	run(cfgFull)
	if n := calls.Load(); n == 0 {
		t.Error("需要混流时一次播放器元数据都没抓：门槛写反了（章节要写进产物元数据）")
	}
}

// wfRun 把 downloadOnePage 的固定参数收在一处，避免两段用例漂移。
func wfRun(cfg config.MyOption, client *util.HTTPClient, p *parser.Parser, page entity.Page,
	vInfo *entity.VInfo, pages []entity.Page, dlCfg download.DownloadConfig) bool {
	wf := New(cfg, client)
	return wf.downloadOnePage(context.Background(), p, page, vInfo, pages, "av1", "out.m4a", "web",
		map[string]int{}, map[string]int{}, "", "", dlCfg, false, nil)
}
