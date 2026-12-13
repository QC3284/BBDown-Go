package parser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// firstTVRequest 用假 TV 接口捕获第一条 playurl 请求的 path+query。响应体故意留空：
// 本用例只钉请求形态，解析失败不影响断言。
func firstTVRequest(t *testing.T, aidOri, aid, cid, epid string) string {
	t.Helper()
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()

	cfg := config.DefaultAppSettings()
	cfg.Host = strings.TrimPrefix(srv.URL, "https://")
	cfg.TvHost = cfg.Host
	cfg.Wbi = "test_wbi_key"
	cfg.Cookie = ""
	cfg.Token = ""
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	// 只关心请求是否带 is_proj；空响应解析失败属预期，错误忽略。
	_, _ = NewParser(client, cfg).ExtractTracks(context.Background(), aidOri, aid, cid, epid, true, false, false, "", false, "0")
	if len(seen) == 0 {
		t.Fatal("TV playurl 请求没有到达假服务端")
	}
	return seen[0]
}

// TestTVRequestCarriesIsProjForNonBangumi 是 BBDownT v2.2.3 ee72765 的回归：
// 非番剧 TV playurl 缺 is_proj=1 时竖屏视频最高只有 480P。参数位置也对齐上游
// （fourk 之后、mid 之前），避免签名串与上游分叉。
func TestTVRequestCarriesIsProjForNonBangumi(t *testing.T) {
	req := firstTVRequest(t, "av170001", "170001", "999", "")
	if !strings.HasPrefix(req, "/x/tv/playurl?") {
		t.Errorf("request path = %q, want /x/tv/playurl", req)
	}
	if !strings.Contains(req, "&fourk=1&is_proj=1&mid=0&") {
		t.Errorf("非番剧 TV 请求缺少固定在 fourk/mid 之间的 is_proj=1：%s", req)
	}
	for _, want := range []string{"mobi_app=android_tv_yst", "playurl_type=1", "sign="} {
		if !strings.Contains(req, want) {
			t.Errorf("非番剧 TV 请求缺少 %s：%s", want, req)
		}
	}
}

// TestTVBangumiRequestKeepsParamsWithoutIsProj 是「番剧路径不变量」：
// ep/cheese 走 playurltv，不得出现 is_proj（上游只给 !bangumi 补该参数）。
func TestTVBangumiRequestKeepsParamsWithoutIsProj(t *testing.T) {
	cases := []struct {
		name, aidOri, aid, epid string
	}{
		{"番剧 ep", "ep:1234", "1234", "1234"},
		{"课程 cheese", "cheese:264", "264", "264"},
	}
	for _, c := range cases {
		req := firstTVRequest(t, c.aidOri, c.aid, "999", c.epid)
		if !strings.HasPrefix(req, "/pgc/player/api/playurltv?") {
			t.Errorf("%s: request path = %q, want /pgc/player/api/playurltv", c.name, req)
		}
		if strings.Contains(req, "is_proj") {
			t.Errorf("%s: 番剧 TV 请求不应带 is_proj：%s", c.name, req)
		}
		if !strings.Contains(req, "ep_id="+c.epid) || !strings.Contains(req, "&expire=0") {
			t.Errorf("%s: 番剧 TV 请求参数不完整：%s", c.name, req)
		}
	}
}
