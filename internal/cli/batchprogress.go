package cli

import (
	"fmt"
	"math"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/util"
	"github.com/QC3284/BBDown-Go/internal/workflow"
)

// progressStdoutIsTerminal reports whether stdout is an interactive terminal.
// The multi-P aggregate line is a human-facing progress line, not machine output:
// when stdout is a pipe/file (serve child process, `bbdown ... | tee`, CI logs) the
// line must not appear at all. A package var so tests can substitute a pipe.
var progressStdoutIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// pageProgressAllowed decides whether the aggregate line may be installed for a
// task: interactive stdout and no machine-readable mode. Machine modes keep their
// byte-identical contract (-I / --print-urls / --info-json / --progress-json).
func pageProgressAllowed(cfg config.MyOption, progressJSON bool) bool {
	if !progressStdoutIsTerminal() {
		return false
	}
	if progressJSON || cfg.InfoJSON || cfg.PrintURLs || cfg.OnlyShowInfo {
		return false
	}
	return true
}

// pageProgressSnapshot carries the facts of the latest completed page. Everything
// is passed in so the formatter is pure and testable without a terminal.
type pageProgressSnapshot struct {
	// Completed is how many pages have succeeded so far (archived/failed pages
	// never reach this counter).
	Completed int
	// Index is the real page number of the page that just completed.
	Index int
	// PageCount is how many pages this run has to download (archived excluded).
	PageCount int
	// Bytes is the summed size of the completed pages' main products.
	Bytes int64
	// Elapsed is the time since this task started (same caliber as the batch
	// summary's average speed).
	Elapsed time.Duration
	// CompletedDurSec / RemainingDurSec are the declared durations (seconds) of
	// the completed pages and of the pages still to download.
	CompletedDurSec int
	RemainingDurSec int
}

// formatPageProgress renders the multi-P aggregate line:
//
//	[2/8] P2 完成 · 累计 1.24 GB · 平均 6.1 MB/s · 预计共 4.96 GB · 预计剩余 03:12
//
// Estimates are duration-weighted projections (user decision 2026-12-13):
// 预计共 = 累计字节 × (总 Dur / 已完成 Dur); 预计剩余 = 已耗时 × (剩余 Dur / 已完成 Dur)
// — the average page size times the remaining-page count, expressed through the
// same duration ratio. They are omitted (line degrades to the facts) when the
// bytes are unknown/zero, 已完成 Dur = 0, 总 Dur = 0, or the average speed is
// unavailable (elapsed <= 0). A single-page task and a zero-completed snapshot
// render nothing at all.
func formatPageProgress(p pageProgressSnapshot, width int) string {
	if p.PageCount <= 1 || p.Completed <= 0 {
		return ""
	}
	line := fmt.Sprintf("[%d/%d] P%d 完成 · 累计 %s",
		p.Completed, p.PageCount, p.Index, util.FormatFileSize(float64(p.Bytes)))
	speed := formatAverageSpeed(p.Bytes, p.Elapsed)
	if speed == "" && p.Elapsed > 0 {
		// 产物 stat 全失败时累计字节是 0，公式给出的平均速率就是 0 B/s：事实行仍带
		// 「平均」（acceptance 第 1/6 条）。formatAverageSpeed 对 bytes<=0 返回空串是
		// 批次汇总行的省略口径，这里不沿用。
		speed = "0 B/s"
	}
	if speed != "" {
		line += " · 平均 " + speed
		if p.Bytes > 0 && p.CompletedDurSec > 0 {
			totalDur := p.CompletedDurSec + p.RemainingDurSec
			if totalDur > 0 {
				estTotal := float64(p.Bytes) * float64(totalDur) / float64(p.CompletedDurSec)
				line += " · 预计共 " + util.FormatFileSize(estTotal)
				eta := p.Elapsed.Seconds() * float64(p.RemainingDurSec) / float64(p.CompletedDurSec)
				line += " · 预计剩余 " + formatPageETA(eta)
			}
		}
	}
	if width > 0 && util.DisplayWidth(line) > width {
		line = util.TruncateDisplay(line, width)
	}
	return line
}

// formatPageETA renders an ETA in the mock's mm:ss form (h:mm:ss past an hour).
func formatPageETA(secs float64) string {
	if secs < 0 || math.IsNaN(secs) || math.IsInf(secs, 0) {
		return "00:00"
	}
	total := int(math.Round(secs))
	h, rem := total/3600, total%3600
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, rem/60, rem%60)
	}
	return fmt.Sprintf("%02d:%02d", rem/60, rem%60)
}

// pageProgressState accumulates this task's completed pages. The workflow calls
// it from the single page loop goroutine, so no locking is needed.
type pageProgressState struct {
	started         time.Time
	completed       int
	bytes           int64
	completedDurSec int
}

// onPageDone adds one successful page and prints the aggregate line. ProductPath
// stat failures are not counted (宁可少报也不虚报, same rule as byteAccumulator).
func (s *pageProgressState) onPageDone(e workflow.PageDoneEvent) {
	s.completed++
	if e.ProductPath != "" {
		if info, err := os.Stat(e.ProductPath); err == nil && info.Mode().IsRegular() {
			s.bytes += info.Size()
		}
	}
	s.completedDurSec += e.DurSec
	line := formatPageProgress(pageProgressSnapshot{
		Completed:       s.completed,
		Index:           e.Index,
		PageCount:       e.PageCount,
		Bytes:           s.bytes,
		Elapsed:         time.Since(s.started),
		CompletedDurSec: s.completedDurSec,
		RemainingDurSec: e.RemainingDurSec,
	}, util.TerminalWidth())
	if line != "" {
		util.Log("%s", line)
	}
}

// installPageProgress wires the multi-P aggregate line onto wf when the task runs
// in an interactive terminal. It returns false (hook left nil) otherwise, so
// machine-output paths stay byte-identical. started is the task's start time.
func installPageProgress(wf *workflow.Workflow, cfg config.MyOption, progressJSON bool, started time.Time) bool {
	if !pageProgressAllowed(cfg, progressJSON) {
		return false
	}
	state := &pageProgressState{started: started}
	wf.OnPageDone = state.onPageDone
	return true
}
