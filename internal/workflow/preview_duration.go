package workflow

import "strings"

// previewDeclaredDuration 选择充电试看时长交叉校验使用的「声明时长」。
//
// 上游 v1.7.10 c8c3843：国内番剧（aidOri 形如 ep:<id>，且未开 --use-intl-api）
// 的 season 时长只用于分P清单展示与体积估算，不能拿去和 playurl 的实际时长比较——
// 试看判定本身仍由充电权限位（IsUpowerExclusive/IsUpowerPlay）负责；传 0 让
// InspectUpower 跳过时长维度（declaredDurationSec > 0 短路）。
//
// AV/BV 稿件即使原链接跳转到番剧（aidOri 仍是 av/bv）与 INTL 都沿用 Page.Dur：
// 前者来自 view 接口、后者来自国际版 season，都是可比的口径（本仓已把番剧时长统一为秒）。
func previewDeclaredDuration(aidOri string, useIntlAPI bool, pageDur int) int {
	if !useIntlAPI && strings.HasPrefix(aidOri, "ep:") {
		return 0
	}
	return pageDur
}
