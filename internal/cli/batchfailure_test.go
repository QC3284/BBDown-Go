package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/util"
	"github.com/QC3284/BBDown-Go/internal/workflow"
)

// TestFormatFailureListShapes 钉住收尾失败清单的三种形状（UI Gap2-A）：
//   - 多目标：每个失败目标一行 ✗ + 该目标的分P子行；
//   - 单目标多P：不打 ✗ 目标行，只打分P子行；
//   - 单目标单P：不打框，只留 resume 提示。
func TestFormatFailureListShapes(t *testing.T) {
	multiTarget := []batchFailure{
		{Target: "https://a", ErrText: "err-a", Pages: []workflow.PageFailure{{Index: 2, Stage: "解析", Reason: "r"}}, TotalPages: 3},
		{Target: "https://b", ErrText: "err-b"},
	}
	lines := formatFailureList(multiTarget, 2, 80, false)
	if len(lines) != 7 {
		t.Fatalf("多目标清单应为 7 行（框线/标题/2 目标行/1 子行/框线/提示），实际 %d 行：%q", len(lines), lines)
	}
	if !strings.Contains(lines[2], "✗ https://a") || !strings.Contains(lines[2], "err-a") {
		t.Errorf("多目标应逐目标打 ✗ 行，实际第 3 行 %q", lines[2])
	}
	if lines[3] != "    · P2  解析失败：r" {
		t.Errorf("分P子行格式不符：%q", lines[3])
	}
	if !strings.Contains(lines[6], "→ 2 个任务已登记待处理") {
		t.Errorf("多目标提示应为 N 个任务：%q", lines[6])
	}

	singleMulti := []batchFailure{{Target: "https://a", ErrText: "err-a", Pages: []workflow.PageFailure{{Index: 1, Stage: "下载", Reason: "r"}}, TotalPages: 2}}
	lines = formatFailureList(singleMulti, 1, 80, false)
	if len(lines) != 5 {
		t.Fatalf("单目标多P 应为 5 行（框线/标题/子行/框线/提示），实际 %d 行：%q", len(lines), lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "✗") {
			t.Errorf("单目标多P 不应打 ✗ 目标行：%q", line)
		}
	}
	if !strings.Contains(lines[4], "→ 该任务已登记待处理") {
		t.Errorf("单目标提示应为「该任务」：%q", lines[4])
	}

	singleOne := []batchFailure{{Target: "https://a", ErrText: "err-a", Pages: []workflow.PageFailure{{Index: 1, Stage: "解析", Reason: "r"}}, TotalPages: 1}}
	lines = formatFailureList(singleOne, 1, 80, false)
	if len(lines) != 1 {
		t.Fatalf("单目标单P 应只留一行 resume 提示，实际 %d 行：%q", len(lines), lines)
	}
	if strings.Contains(lines[0], "收尾失败清单") || !strings.Contains(lines[0], "运行 bbdown resume") {
		t.Errorf("单目标单P 的形状不符：%q", lines[0])
	}
}

// TestFormatFailureListFitsWidth 钉住宽度：每一行（含提示）都不得超过给定列数，
// 超宽行以「…」收尾；80 列是终端上限，越宽的终端也不会把清单拉长。
func TestFormatFailureListFitsWidth(t *testing.T) {
	long := strings.Repeat("很长的目标", 20)
	failures := []batchFailure{{Target: long, ErrText: strings.Repeat("错误", 30), Pages: []workflow.PageFailure{{Index: 1, Stage: "下载", Reason: strings.Repeat("原因", 40)}}, TotalPages: 2}}
	for _, width := range []int{80, 60, 40} {
		lines := formatFailureList(failures, 2, width, false)
		truncated := false
		for _, line := range lines {
			if got := util.DisplayWidth(line); got > width {
				t.Errorf("宽度 %d 时越界：%d 列 %q", width, got, line)
			}
			if strings.HasSuffix(line, "…") {
				truncated = true
			}
		}
		if !truncated {
			t.Errorf("宽度 %d 时长内容和提示都应被截断", width)
		}
	}
}

// TestFailureListWidthCapsAtEighty 钉住宽度口径：清单最宽 80 列（终端更宽也不再拉长），
// 终端宽度拿不到时按 80；指定更窄终端时按终端宽度。
func TestFailureListWidthCapsAtEighty(t *testing.T) {
	for _, c := range []struct {
		terminal int
		want     int
	}{{120, 80}, {100, 80}, {80, 80}, {40, 40}} {
		restore := util.SetTerminalWidthForTest(c.terminal)
		if got := failureListWidth(); got != c.want {
			t.Errorf("终端 %d 列时清单宽度应为 %d，实际 %d", c.terminal, c.want, got)
		}
		restore()
	}

	// 最宽行（含框线/提示）在 80 列上限下都不越界。
	restore := util.SetTerminalWidthForTest(120)
	defer restore()
	wide := []batchFailure{{Target: strings.Repeat("宽", 80), ErrText: strings.Repeat("错", 80), Pages: []workflow.PageFailure{{Index: 1, Stage: "下载", Reason: strings.Repeat("因", 80)}}, TotalPages: 2}}
	for _, line := range formatFailureList(wide, 2, failureListWidth(), false) {
		if got := util.DisplayWidth(line); got > 80 {
			t.Errorf("80 列上限下越界：%d 列 %q", got, line)
		}
	}
}

// TestFormatFailureListColors 钉住配色：✗ 红、→ 暗黄、框线与标题灰。
func TestFormatFailureListColors(t *testing.T) {
	lines := formatFailureList([]batchFailure{{Target: "t", ErrText: "e", Pages: []workflow.PageFailure{{Index: 1, Stage: "解析", Reason: "r"}}, TotalPages: 2}}, 2, 80, true)
	if !strings.HasPrefix(lines[0], util.AnsiDarkGray) || !strings.Contains(lines[0], "─") {
		t.Errorf("框线应为灰色：%q", lines[0])
	}
	if !strings.HasPrefix(lines[1], util.AnsiDarkGray+"收尾失败清单") {
		t.Errorf("标题应为灰色：%q", lines[1])
	}
	if !strings.HasPrefix(lines[2], util.AnsiRed+"✗") {
		t.Errorf("✗ 应为红色：%q", lines[2])
	}
	hint := lines[len(lines)-1]
	if !strings.HasPrefix(hint, util.AnsiDarkYellow+"→") {
		t.Errorf("→ 应为暗黄色：%q", hint)
	}
}

// TestFailureListGate 钉住门控：非交互终端与四种机器输出模式一律不打清单
// （stdout/stderr 与改动前逐字一致）。
func TestFailureListGate(t *testing.T) {
	orig := progressStdoutIsTerminal
	t.Cleanup(func() { progressStdoutIsTerminal = orig })

	progressStdoutIsTerminal = func() bool { return false }
	if failureListAllowed(config.DefaultMyOption(), false) {
		t.Fatal("非交互终端不应打收尾失败清单")
	}
	progressStdoutIsTerminal = func() bool { return true }

	cfgInfo := config.DefaultMyOption()
	cfgInfo.InfoJSON = true
	cfgURLs := config.DefaultMyOption()
	cfgURLs.PrintURLs = true
	cfgOnly := config.DefaultMyOption()
	cfgOnly.OnlyShowInfo = true
	for _, c := range []struct {
		name string
		cfg  config.MyOption
		json bool
	}{
		{"info-json", cfgInfo, false},
		{"print-urls", cfgURLs, false},
		{"only-show-info", cfgOnly, false},
		{"progress-json", config.DefaultMyOption(), true},
	} {
		if failureListAllowed(c.cfg, c.json) {
			t.Errorf("%s 模式不应打收尾失败清单", c.name)
		}
	}
	if !failureListAllowed(config.DefaultMyOption(), false) {
		t.Fatal("交互终端应打收尾失败清单")
	}
}

// TestDownloadTargetsPrintsFailureShapes 用真实 downloadTargets 钉住接线：
// 单目标失败只留一行 resume 提示；两个目标失败打框 + 两条 ✗ + 「2 个任务」提示。
func TestDownloadTargetsPrintsFailureShapes(t *testing.T) {
	installInterruptSpy(t)
	orig := progressStdoutIsTerminal
	t.Cleanup(func() { progressStdoutIsTerminal = orig })
	progressStdoutIsTerminal = func() bool { return true }

	client := util.NewHTTPClient(func() bool { return false }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.WorkDir = t.TempDir()

	var runErr error
	console := captureStdout(t, func() {
		runErr = downloadTargets(context.Background(), &cobra.Command{}, cfg, client, []string{"这不是一个视频地址"})
	})
	if runErr == nil {
		t.Fatal("无法识别的目标应当失败")
	}
	if !strings.Contains(console, "该任务已登记待处理，运行 bbdown resume 重试") {
		t.Fatalf("单目标失败应留一行 resume 提示，实际输出：%q", console)
	}
	if strings.Contains(console, "✗") || strings.Contains(console, "收尾失败清单") {
		t.Fatalf("单目标单P 失败不应打框，实际输出：%q", console)
	}

	console = captureStdout(t, func() {
		runErr = downloadTargets(context.Background(), &cobra.Command{}, cfg, client, []string{"这不是一个视频地址", "这也不是"})
	})
	if runErr == nil {
		t.Fatal("两个无效目标应当失败")
	}
	if !strings.Contains(console, "收尾失败清单") {
		t.Fatalf("多目标失败应打清单框，实际输出：%q", console)
	}
	if strings.Count(console, "✗") != 2 {
		t.Fatalf("多目标失败应逐目标打 ✗ 行，实际输出：%q", console)
	}
	if !strings.Contains(console, "2 个任务已登记待处理") {
		t.Fatalf("多目标提示应报失败任务数，实际输出：%q", console)
	}
}

// TestDownloadTargetsSilentFailureListWhenNonInteractive 钉住非交互终端：
// 失败清单整段不出现（只保留原有的汇总与逐目标错误行）。
func TestDownloadTargetsSilentFailureListWhenNonInteractive(t *testing.T) {
	installInterruptSpy(t)
	orig := progressStdoutIsTerminal
	t.Cleanup(func() { progressStdoutIsTerminal = orig })
	progressStdoutIsTerminal = func() bool { return false }

	client := util.NewHTTPClient(func() bool { return false }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.WorkDir = t.TempDir()
	var runErr error
	console := captureStdout(t, func() {
		runErr = downloadTargets(context.Background(), &cobra.Command{}, cfg, client, []string{"这不是一个视频地址"})
	})
	if runErr == nil {
		t.Fatal("无法识别的目标应当失败")
	}
	if strings.Contains(console, "收尾失败清单") || strings.Contains(console, "bbdown resume") {
		t.Fatalf("非交互终端不应打失败清单，实际输出：%q", console)
	}
	if !strings.Contains(console, "下载完成：") {
		t.Fatalf("非交互下原有收尾汇总必须保持，实际输出：%q", console)
	}
}
