package parser

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// 本文件搬上游 ParserPlayLimitTests：播放限制要给出**原因**，业务错误码只在
// 根是对象且 code 是 JSON 数字时才算错误。

func obj(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

// 上游 v1.7.10 2b8d94d：limit_play_reason 为空、仅 play_detail=PLAY_WHOLE 是正常可播响应，
// 旧判据「任一字段非空即拒绝」会把所有正常番剧在解析第一步判失败。此处锁定放行行为。
func TestUpstreamThrowIfPlayLimitedWholePlayable(t *testing.T) {
	cases := []string{
		`{"code":0,"result":{"play_check":{"limit_play_reason":"","play_detail":"PLAY_WHOLE"}}}`,
		`{"code":0,"result":{"play_check":{"play_detail":"PLAY_WHOLE"}}}`,
		`{"code":0,"result":{"play_check":{"limit_play_reason":"","play_detail":"play_whole"}}}`,
		`{"result":{"play_check":{"limit_play_reason":"  ","play_detail":"PLAY_WHOLE"}}}`,
	}
	for _, js := range cases {
		if err := throwIfPlayLimited(obj(t, js)); err != nil {
			t.Errorf("整片可播不应报错: %s -> %v", js, err)
		}
	}
}

// 上游 v1.7.10 2b8d94d/e96ad89/1f44f4e：限制原因非空时按原因拒绝，且优先于播放范围——
// 即使 play_detail=PLAY_WHOLE 也不能放行；未知原因的 PLAY_PREVIEW 不应套用试看文案。
func TestUpstreamThrowIfPlayLimitedReasonTakesPriority(t *testing.T) {
	cases := []struct{ reason, detail, want string }{
		{"AREA_LIMIT", "PLAY_WHOLE", "区域限制"},
		{"PAY_LIMIT", "PLAY_WHOLE", "付费限制"},
		{"VIP_LIMIT", "PLAY_WHOLE", "需要大会员权限"},
		{"TIME_LOCK", "PLAY_WHOLE", "尚未到可播放时间"},
		{"UNKNOWN_LIMIT", "PLAY_WHOLE", "存在播放限制"},
		{"UNKNOWN_LIMIT", "PLAY_PREVIEW", "存在播放限制"},
	}
	for _, c := range cases {
		js := fmt.Sprintf(`{"result":{"play_check":{"limit_play_reason":%q,"play_detail":%q}}}`, c.reason, c.detail)
		err := throwIfPlayLimited(obj(t, js))
		if err == nil {
			t.Fatalf("%s 应报错", c.reason)
		}
		for _, want := range []string{c.want, "limit_play_reason=" + c.reason, "play_detail=" + c.detail} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("错误信息缺 %q: %v", want, err)
			}
		}
		if c.reason == "UNKNOWN_LIMIT" && strings.Contains(err.Error(), "仅能试看") {
			t.Errorf("明确原因存在时不应套用试看文案: %v", err)
		}
	}
}

// 上游 v1.7.10 e96ad89/1f44f4e：原因为空时 PREVIEW 与 NONE 必须给出可区分、可执行的提示。
func TestUpstreamThrowIfPlayLimitedPreviewAndNoneDistinct(t *testing.T) {
	preview := throwIfPlayLimited(obj(t, `{"result":{"play_check":{"limit_play_reason":"","play_detail":"PLAY_PREVIEW"}}}`))
	if preview == nil {
		t.Fatal("PLAY_PREVIEW 必须报错")
	}
	for _, want := range []string{"仅能试看", "play_detail=PLAY_PREVIEW"} {
		if !strings.Contains(preview.Error(), want) {
			t.Errorf("试看提示缺 %q: %v", want, preview)
		}
	}
	if strings.Contains(preview.Error(), "完全不可播放") {
		t.Errorf("试看提示不应与完全不可播混同: %v", preview)
	}

	none := throwIfPlayLimited(obj(t, `{"result":{"play_check":{"limit_play_reason":"","play_detail":"PLAY_NONE"}}}`))
	if none == nil {
		t.Fatal("PLAY_NONE 必须报错")
	}
	for _, want := range []string{"完全不可播放", "play_detail=PLAY_NONE"} {
		if !strings.Contains(none.Error(), want) {
			t.Errorf("不可播提示缺 %q: %v", want, none)
		}
	}
	if strings.Contains(none.Error(), "仅能试看") {
		t.Errorf("完全不可播提示不应与试看混同: %v", none)
	}
}

// 上游 v1.7.10 e96ad89/1f44f4e：play_detail 缺失/空白时回退 result.play_video_type
// （whole/preview/none，大小写不敏感）；play_detail 有值时优先；省略 play_check 也要认。
func TestUpstreamThrowIfPlayLimitedPlayVideoTypeFallback(t *testing.T) {
	cases := []struct{ name, json, want string }{
		{"省略 play_check 的 whole 放行", `{"result":{"play_video_type":"whole"}}`, ""},
		{"省略 play_check 的 preview 拒绝", `{"result":{"play_video_type":"preview"}}`, "仅能试看"},
		{"省略 play_check 的 none 拒绝", `{"result":{"play_video_type":"none"}}`, "完全不可播放"},
		{"空 play_check 回退 whole", `{"result":{"play_check":{},"play_video_type":"whole"}}`, ""},
		{"空白 play_detail 回退 preview", `{"result":{"play_check":{"play_detail":" "},"play_video_type":"preview"}}`, "仅能试看"},
		{"null play_detail 回退 none", `{"result":{"play_check":{"play_detail":null},"play_video_type":"none"}}`, "完全不可播放"},
		{"null play_check 回退 preview", `{"result":{"play_check":null,"play_video_type":"preview"}}`, "仅能试看"},
		{"字符串 play_check 回退 none", `{"result":{"play_check":"legacy","play_video_type":"none"}}`, "完全不可播放"},
		{"明确原因优先于 whole", `{"result":{"play_check":{"limit_play_reason":"VIP_LIMIT"},"play_video_type":"whole"}}`, "需要大会员权限"},
		{"play_detail whole 优先于 preview", `{"result":{"play_check":{"play_detail":"PLAY_WHOLE"},"play_video_type":"preview"}}`, ""},
		{"play_detail preview 优先于 whole", `{"result":{"play_check":{"play_detail":"PLAY_PREVIEW"},"play_video_type":"whole"}}`, "仅能试看"},
		{"无法识别的 detail 不采信 whole", `{"result":{"play_check":{"play_detail":"PLAY_UNRECOGNIZED"},"play_video_type":"whole"}}`, "存在播放限制"},
		{"大写 whole 归一化", `{"result":{"play_video_type":"WHOLE"}}`, ""},
		{"混合大小写 None 归一化", `{"result":{"play_video_type":"None"}}`, "完全不可播放"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := throwIfPlayLimited(obj(t, c.json))
			if c.want == "" {
				if err != nil {
					t.Fatalf("应放行，实际报错: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应报错，实际放行")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("提示应含 %q，实际 %v", c.want, err)
			}
		})
	}
}

// 上游 v1.7.10 e96ad89：TV 接口顶层 result 可能是字符串/数字/数组/null（线上实测 "suee"），
// 非对象 result 下没有 play_check 可读，必须原样放行而不是报错。
func TestUpstreamThrowIfPlayLimitedNonObjectResult(t *testing.T) {
	for _, js := range []string{
		`{"code":0,"result":"suee","durl":[]}`,
		`{"code":0,"result":null}`,
		`{"code":0,"result":123}`,
		`{"code":0,"result":["a"]}`,
		`{"code":0,"result":{"no_play_check":true}}`,
		`{"code":0}`,
	} {
		if err := throwIfPlayLimited(obj(t, js)); err != nil {
			t.Errorf("非对象 result 不应报错: %s -> %v", js, err)
		}
	}
}

func TestUpstreamThrowIfBizError(t *testing.T) {
	// 非 0 数字 code：报错并带上 message
	err := throwIfBizError(obj(t, `{"code":86038,"message":"无法观看"}`))
	if err == nil {
		t.Fatal("非 0 code 必须报错")
	}
	for _, want := range []string{"86038", "无法观看"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息缺 %q: %v", want, err)
		}
	}

	// 0 / 缺失 / 字符串 code / 根非对象 → 不报错
	for _, js := range []string{
		`{"code":0,"message":"success","data":{}}`,
		`{"data":{}}`,
		`{"code":"-412","data":{}}`,
	} {
		if err := throwIfBizError(obj(t, js)); err != nil {
			t.Errorf("%s 不应报错: %v", js, err)
		}
	}
	if err := throwIfBizError(map[string]interface{}{}); err != nil {
		t.Errorf("空对象不应报错: %v", err)
	}
	// message 缺失时给出兜底文案
	err = throwIfBizError(obj(t, `{"code":-404}`))
	if err == nil || !strings.Contains(err.Error(), "-404") {
		t.Errorf("message 缺失时应给出含 code 的兜底文案: %v", err)
	}
}

func TestUpstreamIsVipRestrictedResponse(t *testing.T) {
	jsonCases := []struct {
		json string
		want bool
	}{
		{`{"code":-10403,"message":"大会员专享限制"}`, true},
		{`{"code":-10403,"message":"大会员专享限制","data":{}}`, true},
		{`{"code":0,"message":"success","data":{}}`, false}, // 正常响应
		{`{"code":-10403,"message":"版权受限"}`, false},         // 其它限制文案不算大会员
		{`{"data":{}}`, false}, // 无 message
	}
	for _, c := range jsonCases {
		if got := isVipRestricted(c.json); got != c.want {
			t.Errorf("isVipRestricted(%s) = %v，上游期望 %v", c.json, got, c.want)
		}
	}

	// 非 JSON：回落到裸子串匹配
	if !isVipRestricted(`<html>window.__playinfo__="大会员专享限制"</html>`) {
		t.Error("非 JSON 页面应回落到子串匹配")
	}
	if isVipRestricted("<html>risk-control</html>") {
		t.Error("非 JSON 且无命中时不应判为大会员限制")
	}
}

// 上游 v1.7.10 2b8d94d：limit_play_reason 为空 + play_detail=PLAY_WHOLE 的线上正常番剧响应
// 必须继续解析出轨道，而不是在解析第一步抛「存在播放限制」。
func TestFixturePlayWholeBangumiParsesTracks(t *testing.T) {
	res, err := extractFixtureWithEpid(t, "bangumi-play-whole", "307930")
	if err != nil {
		t.Fatalf("PLAY_WHOLE 可播番剧不应解析失败: %v", err)
	}
	if len(res.VideoTracks) != 1 || len(res.AudioTracks) != 1 {
		t.Fatalf("tracks = video %d / audio %d，want 1/1", len(res.VideoTracks), len(res.AudioTracks))
	}
}

// 上游 v1.7.10 e96ad89/1f44f4e：响应省略 play_check、只在 result.play_video_type 给 whole，
// 回退判定同样要放行并解析出轨道（play_detail 与 play_video_type 两种载体各一条端到端回归）。
func TestFixturePlayVideoTypeWholeFallbackParsesTracks(t *testing.T) {
	res, err := extractFixtureWithEpid(t, "bangumi-play-video-type-whole", "307930")
	if err != nil {
		t.Fatalf("play_video_type=whole 的响应不应解析失败: %v", err)
	}
	if len(res.VideoTracks) != 1 || len(res.AudioTracks) != 1 {
		t.Fatalf("tracks = video %d / audio %d，want 1/1", len(res.VideoTracks), len(res.AudioTracks))
	}
}
