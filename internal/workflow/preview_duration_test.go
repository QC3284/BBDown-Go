package workflow

import (
	"testing"

	"github.com/QC3284/BBDown-Go/internal/util"
)

// TestPreviewDeclaredDuration 钉住上游 v1.7.10 c8c3843 的适用范围：
// 只有国内番剧正片（ep: + 未开 INTL）把声明时长置 0（跳过时长交叉校验）；
// 课程、AV/BV 稿件与 INTL 都沿用 Page.Dur，保持原判定。
func TestPreviewDeclaredDuration(t *testing.T) {
	cases := []struct {
		name    string
		aidOri  string
		useIntl bool
		pageDur int
		want    int
	}{
		{"国内番剧正片跳过时长维度", "ep:32374", false, 304, 0},
		{"国内番剧无时长仍为0", "ep:32374", false, 0, 0},
		{"课程保留声明时长", "cheese:264", false, 304, 304},
		{"AV稿件保留view时长", "av170001", false, 304, 304},
		{"BV稿件保留view时长", "bv:1xx411c7mD", false, 304, 304},
		{"国际版番剧保留season时长", "ep:32374", true, 304, 304},
	}
	for _, c := range cases {
		if got := previewDeclaredDuration(c.aidOri, c.useIntl, c.pageDur); got != c.want {
			t.Errorf("%s: previewDeclaredDuration(%q, %v, %d) = %d, want %d",
				c.name, c.aidOri, c.useIntl, c.pageDur, got, c.want)
		}
	}
}

// TestBangumiSeasonDurationDoesNotTriggerPreviewWarning 是「正常番剧被误报试看片段」的回归：
// 修复前 season 的毫秒原值直接当秒参与交叉校验，304458 对 304 秒的实际时长必然判成试看；
// 修复后换算为秒、并对国内番剧正片跳过时长维度，正常番剧不再打试看警告——
// 但充电权限位判定必须原样保留（无权限/无播放权仍拦截）。
func TestBangumiSeasonDurationDoesNotTriggerPreviewWarning(t *testing.T) {
	const actual = 304 // playurl 实际时长（秒）

	// 前置：证明这个场景在修复前确实会误报（否则本用例只是空转）。
	legacy := util.InspectUpower(false, false, 304458, actual)
	if !legacy.IsPreview {
		t.Fatalf("前置场景失效：304458 毫秒当秒使用应触发试看判定，实际 %+v", legacy)
	}

	pageDur := 304458 / 1000 // 换算后的 Page.Dur
	verdict := util.InspectUpower(false, false, previewDeclaredDuration("ep:32374", false, pageDur), actual)
	if verdict.IsPreview {
		t.Errorf("国内番剧正常播放不应再报试看片段: %+v", verdict)
	}

	// 收紧只作用于时长维度：充电权限位仍然生效（无权限 = 试看）。
	if perm := util.InspectUpower(true, false, previewDeclaredDuration("ep:32374", false, pageDur), actual); !perm.IsPreview {
		t.Errorf("充电权限位判定被误关: %+v", perm)
	}

	// 即使 season 时长元数据本身有偏差（声明 400s、playurl 实际 304s），国内番剧正片
	// 也不应因为时长交叉校验被误拦——这是「收紧判定」这一半行为面的直接回归。
	if raw := util.InspectUpower(false, false, 400, actual); !raw.IsPreview {
		t.Fatalf("前置场景失效：400s 对 304s 应触发时长交叉判定，实际 %+v", raw)
	}
	if mismatch := util.InspectUpower(false, false, previewDeclaredDuration("ep:32374", false, 400), actual); mismatch.IsPreview {
		t.Errorf("国内番剧正片的时长交叉校验应被跳过: %+v", mismatch)
	}

	// AV/BV 与 INTL 保持原判定：声明时长明显长于实际时仍识别为试看。
	for _, c := range []struct {
		name    string
		aidOri  string
		useIntl bool
	}{
		{"AV稿件", "av170001", false},
		{"BV稿件", "bv:1xx411c7mD", false},
		{"INTL番剧", "ep:32374", true},
	} {
		v := util.InspectUpower(false, false, previewDeclaredDuration(c.aidOri, c.useIntl, 300), 30)
		if !v.IsPreview {
			t.Errorf("%s 的时长交叉校验应保留：%+v", c.name, v)
		}
	}
}
