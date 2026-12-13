package util

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// intlSubtitleTestServer 覆盖国际站两条字幕端点，并把命中计数交回调用方。
// 端点变量而非常量就是为这种离线用例留的接缝（同 subtitleWebEndpoint）。
func intlSubtitleTestServer(t *testing.T, web, app http.HandlerFunc) (*int, *int) {
	t.Helper()
	webCalls, appCalls := 0, 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/intl/gateway/web/v2/subtitle":
			webCalls++
			web(w, r)
		case "/intl/gateway/v2/ogv/view/app/season":
			appCalls++
			app(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	restoreWeb, restoreApp := intlSubtitleWebEndpoint, intlSubtitleAppEndpoint
	intlSubtitleWebEndpoint = srv.URL + "/intl/gateway/web/v2/subtitle"
	intlSubtitleAppEndpoint = srv.URL + "/intl/gateway/v2/ogv/view/app/season"
	t.Cleanup(func() {
		intlSubtitleWebEndpoint, intlSubtitleAppEndpoint = restoreWeb, restoreApp
	})
	return &webCalls, &appCalls
}

// TestGetIntlSubtitlesSkipsEmptyEpisodeID 钉住 BBDownT 2be6d32 的空参跳过：
// 国际站番剧以外的条目没有 episode_id，空参请求必然失败还白跑两次网络
// （API1 失败后还会回退 API2）。
//
// 变异验证：删掉 getIntlSubAPI1/2 开头的 TrimSpace + 空值 return → 请求数 > 0，本用例红。
func TestGetIntlSubtitlesSkipsEmptyEpisodeID(t *testing.T) {
	webCalls, appCalls := intlSubtitleTestServer(t,
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	client := NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)

	for _, epid := range []string{"", "   ", "\t\n"} {
		*webCalls, *appCalls = 0, 0
		subs, err := GetSubtitles(context.Background(), client, "1", "2", epid, 1, true, "")
		if err != nil {
			t.Fatalf("epid=%q 时 GetSubtitles 不应报错：%v", epid, err)
		}
		if subs != nil {
			t.Errorf("epid=%q 时应返回空字幕，实际 %+v", epid, subs)
		}
		if *webCalls != 0 || *appCalls != 0 {
			t.Errorf("epid=%q 时不应发起网络请求（web=%d app=%d）", epid, *webCalls, *appCalls)
		}
	}
}

// TestGetIntlSubtitlesMalformedPayloadLogged 钉住 BBDownT 2be6d32 的另一半：
// 响应不是合法 JSON（或 data 不是对象）时既不 panic 也不静默——留一条 debug 行便于排查
// 「字幕侧车缺失」；随后照常回退 API2，两条都失败时 GetSubtitles 返回空。
//
// 变异验证：把两处 json.Unmarshal 错误分支的 LogDebug 删掉 → 本用例因 debug 输出为空而红。
func TestGetIntlSubtitlesMalformedPayloadLogged(t *testing.T) {
	var buf bytes.Buffer
	restoreLogs := RedirectConsoleLogs(&buf)
	t.Cleanup(restoreLogs)
	SetDefaultDebugFn(func() bool { return true })
	t.Cleanup(func() { SetDefaultDebugFn(func() bool { return false }) })

	webCalls, appCalls := intlSubtitleTestServer(t,
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"data":"oops"}`)) },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not-json")) })
	client := NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)

	subs, err := GetSubtitles(context.Background(), client, "1", "2", "12345", 1, true, "")
	if err != nil {
		t.Fatalf("畸形响应不应变成错误返回：%v", err)
	}
	if subs != nil {
		t.Errorf("畸形响应应返回空字幕，实际 %+v", subs)
	}
	if *webCalls != 1 || *appCalls != 1 {
		t.Errorf("两条接口都应被尝试（web=%d app=%d）", *webCalls, *appCalls)
	}
	if got := strings.Count(buf.String(), "国际站字幕接口响应无法解析"); got != 2 {
		t.Errorf("两条接口各应留一条可诊断的 debug 行，实际 %d 条：\n%s", got, buf.String())
	}
}

// TestGetIntlSubtitlesUsesWebEndpointFirst 守住接缝接线：正常响应走变量端点，
// 且 API1 命中后不再发 API2 的回退请求。
func TestGetIntlSubtitlesUsesWebEndpointFirst(t *testing.T) {
	webCalls, appCalls := intlSubtitleTestServer(t,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"subtitles":[{"lang_key":"zh-Hans","url":"https://cdn.example.com/a.ass"}]}}`))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":{"modules":[]}}`))
		})
	client := NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)

	subs, err := GetSubtitles(context.Background(), client, "1", "2", "12345", 1, true, "")
	if err != nil {
		t.Fatalf("GetSubtitles 出错：%v", err)
	}
	if *webCalls != 1 || *appCalls != 0 {
		t.Errorf("API1 命中后不应回退 API2（web=%d app=%d）", *webCalls, *appCalls)
	}
	if len(subs) != 1 || subs[0].Lan != "zh-Hans" || subs[0].URL != "https://cdn.example.com/a.ass" {
		t.Errorf("应解析出 API1 的 zh-Hans 字幕，实际 %+v", subs)
	}
}
