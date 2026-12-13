package workflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 3.2.0 J（上游 v1.7.11 c202c83）：章节与（登录态）web 字幕共用**一次** player/wbi/v2 请求。
//
// 本文件的接缝：playerMetadataAPI 指向假 TLS 服务器并计数，用来断言「一次请求带回两半」、
// 各类产物组合下的门槛、以及 data.subtitle 是对象时的权威语义（空列表也不许再回退老接口）。

// playerMetadataServer 起一个假播放器元数据端点：每次请求计一次，响应体固定为 body。
func playerMetadataServer(t *testing.T, body string) *atomic.Int64 {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	origAPI := playerMetadataAPI
	playerMetadataAPI = srv.URL + "/x/player/wbi/v2"
	t.Cleanup(func() {
		playerMetadataAPI = origAPI
		srv.Close()
	})
	return &hits
}

// playerMetadataBody 带章节 + web 字幕两半的典型响应（subtitle_url 故意用 // 前缀，钉住协议补全）。
const playerMetadataBody = `{"code":0,"data":{
"view_points":[{"content":"开场","from":10,"to":20}],
"subtitle":{"subtitles":[{"lan":"zh-CN","subtitle_url":"//cdn.example/sub.json"}]}}}`

// TestPlayerMetadataSharesOneRequestForChaptersAndSubtitles 钉住 C8 的核心收益：
// 一次请求同时拿到章节与 web 字幕，显示/下载阶段复用同一份缓存，不再各发一次。
//
// 变异验证：删掉 fetchPagePlayerMetadata 里写 subsCache 的那段 → subtitlesFor 会回退
// subtitleFetcher（本用例把它换成一调用就 t.Error 的桩），用例变红。
func TestPlayerMetadataSharesOneRequestForChaptersAndSubtitles(t *testing.T) {
	t.Chdir(t.TempDir())
	hits := playerMetadataServer(t, playerMetadataBody)

	origSub := subtitleFetcher
	subtitleFetcher = func(context.Context, *util.HTTPClient, string, string, string, int, bool, string) ([]entity.Subtitle, error) {
		t.Error("合并请求已经带回 web 字幕，不该再走 util.GetSubtitles 回退")
		return nil, nil
	}
	t.Cleanup(func() { subtitleFetcher = origSub })

	cfg := config.DefaultMyOption()
	cfg.Cookie = "SESSDATA=test"
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	wf := New(cfg, client)
	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}

	wf.fetchPagePlayerMetadata(context.Background(), &page)
	if n := hits.Load(); n != 1 {
		t.Fatalf("章节+字幕应当只发一次播放器元数据请求，实际 %d 次", n)
	}
	// 同时钉住 C13 尾部合成：view_points 只到 20 秒，page.Dur=100（秒）→ 补「正片」20-100。
	if len(page.Points) != 2 ||
		page.Points[0].Title != "开场" || page.Points[0].Start != 10 || page.Points[0].End != 20 ||
		page.Points[1].Title != "正片" || page.Points[1].Start != 20 || page.Points[1].End != 100 {
		t.Fatalf("章节没有从同一响应里解析并补齐片尾：%+v", page.Points)
	}
	subs := wf.subtitlesFor(context.Background(), page)
	if len(subs) != 1 {
		t.Fatalf("字幕应当来自合并响应，实际 %+v", subs)
	}
	if subs[0].URL != "https://cdn.example/sub.json" {
		t.Errorf("// 前缀的 subtitle_url 应当补成 https，实际 %q", subs[0].URL)
	}
	if want := "1/1.2.zh-CN.srt"; subs[0].Path != want {
		t.Errorf("字幕落盘路径 = %q，期望 %q", subs[0].Path, want)
	}
	// 显示阶段调一次、下载阶段再调一次，都命中缓存，不再发请求。
	_ = wf.subtitlesFor(context.Background(), page)
	if n := hits.Load(); n != 1 {
		t.Errorf("缓存命中后仍发了播放器元数据请求：%d 次", n)
	}
}

// TestPlayerMetadataGatingMatrix 钉住「产物用得到哪一半才取哪一半」的门槛
// （上游 c202c83 的 includeChapters/includeSubtitles/includeWebSubtitles）。
//
// 变异验证：把 includeChapters 门槛改回 `!OnlyShowInfo` → 「--skip-mux」行变红；
// 去掉 cookie/INTL 条件 → 匿名与 INTL 行变红。
func TestPlayerMetadataGatingMatrix(t *testing.T) {
	cases := []struct {
		name   string
		apply  func(*config.MyOption)
		hits   int64
		points bool
		cache  bool
	}{
		{"--only-show-info 不发请求", func(c *config.MyOption) { c.OnlyShowInfo = true; c.Cookie = "x" }, 0, false, false},
		{"--skip-mux 且 --skip-subtitle 不发请求", func(c *config.MyOption) { c.SkipMux = true; c.SkipSubtitle = true }, 0, false, false},
		{"--skip-mux + 登录态：只取 web 字幕", func(c *config.MyOption) { c.SkipMux = true; c.Cookie = "x" }, 1, false, true},
		{"--skip-mux + 匿名：不发请求", func(c *config.MyOption) { c.SkipMux = true }, 0, false, false},
		{"--sub-only + 登录态：只取 web 字幕", func(c *config.MyOption) { c.SubOnly = true; c.Cookie = "x" }, 1, false, true},
		{"--use-intl-api：只为章节发请求", func(c *config.MyOption) { c.UseIntlAPI = true; c.Cookie = "x" }, 1, true, false},
		{"默认（需要混流）：章节+字幕一次带回", func(c *config.MyOption) { c.Cookie = "x" }, 1, true, true},
		{"默认 + 匿名：只为章节", func(c *config.MyOption) {}, 1, true, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			hits := playerMetadataServer(t, playerMetadataBody)
			cfg := config.DefaultMyOption()
			c.apply(&cfg)
			client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
			wf := New(cfg, client)
			page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
			wf.fetchPagePlayerMetadata(context.Background(), &page)
			if n := hits.Load(); n != c.hits {
				t.Errorf("播放器元数据请求次数 = %d，期望 %d", n, c.hits)
			}
			if c.points != (len(page.Points) > 0) {
				t.Errorf("章节解析 = %v（%+v），期望 %v", len(page.Points) > 0, page.Points, c.points)
			}
			_, cached := wf.subsCache["2"]
			if cached != c.cache {
				t.Errorf("web 字幕缓存 = %v，期望 %v", cached, c.cache)
			}
		})
	}
}

// TestPlayerMetadataSubtitleFallback 钉住「权威答案 vs 回退」的分界（上游 c202c83）：
// data.subtitle 缺失 → 字幕仍走 util.GetSubtitles 老链；data.subtitle 是对象（哪怕空）
// → 权威答案，不再回退。
//
// 变异验证：把「缺 data.subtitle 时 SubtitlesAnswered=false」改成无条件 true → 第二段用例红。
func TestPlayerMetadataSubtitleFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	// 没有 data.subtitle：合并响应只回答章节，字幕必须回退老接口。
	playerMetadataServer(t, `{"code":0,"data":{"view_points":[]}}`)

	var fallbackCalls atomic.Int64
	origSub := subtitleFetcher
	subtitleFetcher = func(context.Context, *util.HTTPClient, string, string, string, int, bool, string) ([]entity.Subtitle, error) {
		fallbackCalls.Add(1)
		return []entity.Subtitle{{Lan: "zh"}}, nil
	}
	t.Cleanup(func() { subtitleFetcher = origSub })

	cfg := config.DefaultMyOption()
	cfg.Cookie = "SESSDATA=test"
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	wf := New(cfg, client)
	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	wf.fetchPagePlayerMetadata(context.Background(), &page)
	if _, cached := wf.subsCache["2"]; cached {
		t.Fatal("data.subtitle 缺失时不该写字幕缓存，应留给回退链")
	}
	if subs := wf.subtitlesFor(context.Background(), page); len(subs) != 1 || subs[0].Lan != "zh" {
		t.Fatalf("字幕应当来自回退链，实际 %+v", subs)
	}
	if n := fallbackCalls.Load(); n != 1 {
		t.Errorf("回退链调用次数 = %d，期望 1", n)
	}

	// data.subtitle 是空对象：权威答案就是「没有字幕」，不许再回退。
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"view_points":[],"subtitle":{}}}`))
	}))
	t.Cleanup(srv.Close)
	api := playerMetadataAPI
	playerMetadataAPI = srv.URL + "/x/player/wbi/v2"
	t.Cleanup(func() { playerMetadataAPI = api })
	fallbackCalls.Store(0)
	wf2 := New(cfg, client)
	page2 := entity.Page{Index: 1, Aid: "1", Cid: "3", Title: "t", Dur: 100}
	wf2.fetchPagePlayerMetadata(context.Background(), &page2)
	if subs := wf2.subtitlesFor(context.Background(), page2); len(subs) != 0 {
		t.Fatalf("权威空字幕时不该回退，实际 %+v", subs)
	}
	if n := fallbackCalls.Load(); n != 0 {
		t.Errorf("权威空字幕仍回退了 %d 次", n)
	}
}

// TestPlayerMetadataFiltersAuthoritativeSubtitles 钉住合并路径的 t78 筛选接线
// （3.2.0 J，qa task-58 F2-1）：权威 web 字幕清单同样必须吃 --subtitle-language /
// --ai-subtitle-policy，否则登录态用户会绕过筛选（zh-CN/en-US 混入 = 用户可见旁路）。
//
// 变异验证：把 player_metadata.go 的 util.ApplySubtitleSelection(meta.Subtitles) 换成
// meta.Subtitles 直通 → subsCache 里出现 en-US（2 条），用例红。
func TestPlayerMetadataFiltersAuthoritativeSubtitles(t *testing.T) {
	origLangs, origPolicy := util.SubtitleSelection()
	t.Cleanup(func() { util.SetSubtitleSelection(origLangs, origPolicy) })
	util.SetSubtitleSelection([]string{"zh"}, util.AISubtitleUnset)

	t.Chdir(t.TempDir())
	playerMetadataServer(t, `{"code":0,"data":{
"view_points":[],
"subtitle":{"subtitles":[
{"lan":"zh-CN","subtitle_url":"//cdn.example/zh.json"},
{"lan":"en-US","subtitle_url":"//cdn.example/en.json"}]}}}`)

	cfg := config.DefaultMyOption()
	cfg.Cookie = "SESSDATA=test"
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	wf := New(cfg, client)
	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	wf.fetchPagePlayerMetadata(context.Background(), &page)

	got := wf.subsCache["2"]
	if len(got) != 1 || got[0].Lan != "zh-CN" {
		t.Fatalf("权威字幕必须按 --subtitle-language 筛选（期望仅 zh-CN），实际 %+v", got)
	}
}
