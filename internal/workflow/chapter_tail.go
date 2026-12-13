package workflow

import "github.com/QC3284/BBDown-Go/internal/entity"

// 3.2.0 K（BBDownT v2.2.1 5e8197d）: 章节尾部「正片」合成。
//
// 播放器的 view_points 常常只标注片头/片尾/看点，「正片」这一段并不单独出现，章节条会在
// 最后一章处断掉。BBDownT 在 PlayResponseMapper.MapClipInfo 里做两步补齐：先按起点排序并在
// 章节之间的空隙补「正片」，最后若章节仍未覆盖到片尾（duration-lastEnd > 1）再补一段
// [lastEnd, duration]。本任务只移植第二步（尾部补齐；章节之间的空隙不补，差异登记见 §4.x）。
//
// 与 BBDownT 的实现差异（有意）：
//  1. BBDownT 的章节来自 playurl 的 clip_info_list 且只在番剧解析时映射，我们的章节来自
//     播放器 view_points，所有解析模式共用；
//  2. **空章节列表不合成**（len(points)>0 守卫）：我们的章节源是 view_points，普通视频常无
//     章节；若照搬「空即全长正片」，每条无章节的产物都会多出一条全长章节，属于改变默认观感
//     的可见行为。无章节列表也就没有「覆盖片尾」可言（2026-12-13 队长定，登记为有意偏离）；
//  3. 时长不可信（<=0，通常意味着元数据没解析到）时不补：lastEnd 从 0 起算，duration<=0 时
//     判据 duration-lastEnd <= 1 恒成立，自然不补（用例里保留了时长 0 / 负值的边界断言）。
//
// 变异验证：把 durationSec-lastEnd <= 1 改成 < 1 → 「只差 1 秒」用例红；
// 把 lastEnd 的取最大值改成取末元素 End → 无序章节用例红；
// 删掉 len(points)>0 守卫 → 空章节用例红；撤掉调用点接线 → 接线用例红。
func appendTailViewPoint(points []entity.ViewPoint, durationSec int) []entity.ViewPoint {
	if len(points) == 0 {
		return points
	}
	lastEnd := 0
	for _, p := range points {
		if p.End > lastEnd {
			lastEnd = p.End
		}
	}
	// BBDownT 的判据是严格大于 1 秒：片尾只差 1 秒属于取整误差，不补。
	if durationSec-lastEnd <= 1 {
		return points
	}
	tail := make([]entity.ViewPoint, 0, len(points)+1)
	tail = append(tail, points...)
	return append(tail, entity.ViewPoint{Title: "正片", Start: lastEnd, End: durationSec})
}
