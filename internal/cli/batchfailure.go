package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/util"
	"github.com/QC3284/BBDown-Go/internal/workflow"
)

// batchFailure 是一个失败目标的收尾信息：目标本身、Run 的最终错误、以及 workflow
// 收集到的分P级失败原因（UI Gap2-A）。PageFailures 在 Run 返回后读取，和 Run 同一条
// goroutine，不需要额外同步。
type batchFailure struct {
	Target     string
	ErrText    string
	Pages      []workflow.PageFailure
	TotalPages int
}

// failureListAllowed 决定收尾失败清单打不打：与页间事件行同一道闸门——只有交互终端、
// 且不是任何机器输出模式（--progress-json / --info-json / --print-urls / --only-show-info）
// 时才打。非交互终端的 stdout/stderr 与改动前逐字一致。
func failureListAllowed(cfg config.MyOption, progressJSON bool) bool {
	return pageProgressAllowed(cfg, progressJSON)
}

// failureListWidth 收敛清单宽度：终端宽度封顶 80 列（过宽的清单在宽屏上也会散架），
// 终端宽度拿不到时按 80 算。
func failureListWidth() int {
	width := util.TerminalWidth()
	if width <= 0 {
		width = 80
	}
	if width > 80 {
		width = 80
	}
	return width
}

// formatFailureList 生成收尾失败清单的纯文本行（withColor=false 时不含 ANSI，供用例
// 直接量显示宽度）。形状按目标数/分P数分三种：
//   - 多目标：每个失败目标一行 ✗ + 该目标的分P子行；
//   - 单目标多P：不打 ✗ 目标行，只打分P子行；
//   - 单目标单P：不打框，只留一行 resume 提示。
func formatFailureList(failures []batchFailure, targetCount, width int, withColor bool) []string {
	if len(failures) == 0 {
		return nil
	}
	if width <= 0 {
		width = 80
	}
	lines := make([]string, 0, 1+len(failures)*2)
	showBox := targetCount > 1 || hasMultiPageFailure(failures)
	if showBox {
		sep := strings.Repeat("─", width)
		lines = append(lines, paint(sep, util.AnsiDarkGray, withColor))
		lines = append(lines, paint("收尾失败清单", util.AnsiDarkGray, withColor))
	}
	for _, f := range failures {
		if targetCount > 1 {
			plain := util.TruncateDisplay(fmt.Sprintf("✗ %s  %s", f.Target, f.ErrText), width)
			lines = append(lines, paintMark(plain, "✗", util.AnsiRed, withColor))
		}
		for _, page := range f.Pages {
			// 单目标单P 失败只留提示：没有「别的分P」可对照，子行只是噪音。
			if targetCount == 1 && f.TotalPages <= 1 {
				continue
			}
			plain := util.TruncateDisplay(fmt.Sprintf("    · P%d  %s失败：%s", page.Index, page.Stage, page.Reason), width)
			lines = append(lines, plain)
		}
	}
	if showBox {
		lines = append(lines, paint(strings.Repeat("─", width), util.AnsiDarkGray, withColor))
	}
	var hint string
	if targetCount > 1 {
		hint = fmt.Sprintf("→ %d 个任务已登记待处理，运行 bbdown resume 重试（已完成的 P 自动跳过）", len(failures))
	} else {
		hint = "→ 该任务已登记待处理，运行 bbdown resume 重试（已完成的 P 自动跳过）"
	}
	hint = util.TruncateDisplay(hint, width)
	lines = append(lines, paintMark(hint, "→", util.AnsiDarkYellow, withColor))
	return lines
}

// hasMultiPageFailure 判断是否存在「多P 稿件里的单P 失败」：这类失败只凭 PageFailures
// 分不出单P还是多P，所以由 workflow 在 PageTotalPages 里回报总页数。
func hasMultiPageFailure(failures []batchFailure) bool {
	for _, f := range failures {
		if f.TotalPages > 1 && len(f.Pages) > 0 {
			return true
		}
	}
	return false
}

// paint 给整行套一种颜色；withColor=false 时原样返回（用例量宽度用）。
func paint(s, color string, withColor bool) string {
	if !withColor {
		return s
	}
	return color + s + util.AnsiReset
}

// paintMark 只给行首标记（✗ / →）上色，其余保持默认色，避免整行被 ANSI 包住后
// 在窄终端里截断长度失真。
func paintMark(s, mark, color string, withColor bool) string {
	if !withColor || !strings.HasPrefix(s, mark) {
		return s
	}
	return color + mark + util.AnsiReset + s[len(mark):]
}

// printFailureList 把清单打到 stdout。只在 failureListAllowed 通过后调用，因此这里
// 允许带颜色；行级输出不走 util.Log，避免时间戳把清单挤成一片。
func printFailureList(failures []batchFailure, targetCount int) {
	for _, line := range formatFailureList(failures, targetCount, failureListWidth(), true) {
		fmt.Fprintln(os.Stdout, line)
	}
}
