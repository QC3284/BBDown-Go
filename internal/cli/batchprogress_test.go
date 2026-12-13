package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/util"
	"github.com/QC3284/BBDown-Go/internal/workflow"
)

// TestFormatPageProgress 钉住聚合行的观感（用户 2026-12-13 拍板的 mock 同款）。
// 预计共/预计剩余的口径：累计字节 × (总 Dur / 已完成 Dur)、已耗时 × (剩余 Dur / 已完成 Dur)。
func TestFormatPageProgress(t *testing.T) {
	cases := []struct {
		name  string
		snap  pageProgressSnapshot
		width int
		want  string
	}{
		{
			name: "完整行：速度与两项预计",
			snap: pageProgressSnapshot{Completed: 1, Index: 1, PageCount: 4, Bytes: 1 << 30,
				Elapsed: 160 * time.Second, CompletedDurSec: 100, RemainingDurSec: 300},
			width: 120,
			want:  "[1/4] P1 完成 · 累计 1.00 GB · 平均 6.4 MB/s · 预计共 4.00 GB · 预计剩余 08:00",
		},
		{
			name: "已完成 Dur 为 0：退化为事实行",
			snap: pageProgressSnapshot{Completed: 2, Index: 2, PageCount: 3, Bytes: 2 << 20,
				Elapsed: 2 * time.Second},
			width: 120,
			want:  "[2/3] P2 完成 · 累计 2.00 MB · 平均 1.0 MB/s",
		},
		{
			name:  "耗时为 0：连平均速率也不报（只留事实）",
			snap:  pageProgressSnapshot{Completed: 1, Index: 1, PageCount: 2, Bytes: 512 << 10},
			width: 120,
			want:  "[1/2] P1 完成 · 累计 512.00 KB",
		},
		{
			name: "累计字节为 0：平均为 0 B/s，预计省略",
			snap: pageProgressSnapshot{Completed: 1, Index: 1, PageCount: 2,
				Elapsed: time.Second, CompletedDurSec: 100, RemainingDurSec: 100},
			width: 120,
			want:  "[1/2] P1 完成 · 累计 0 bytes · 平均 0 B/s",
		},
		{
			name:  "单P不打印",
			snap:  pageProgressSnapshot{Completed: 1, Index: 1, PageCount: 1, Bytes: 100, Elapsed: time.Second},
			width: 120,
			want:  "",
		},
		{
			name:  "尚无完成页不打印",
			snap:  pageProgressSnapshot{PageCount: 3},
			width: 120,
			want:  "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := formatPageProgress(c.snap, c.width); got != c.want {
				t.Fatalf("formatPageProgress() = %q，want %q", got, c.want)
			}
		})
	}
}

// TestFormatPageETA 钉住剩余时间的 mm:ss / h:mm:ss 形态（mock 为 03:12）。
func TestFormatPageETA(t *testing.T) {
	cases := []struct {
		secs float64
		want string
	}{
		{0, "00:00"},
		{192, "03:12"},
		{3599, "59:59"},
		{3600, "1:00:00"},
		{3725, "1:02:05"},
	}
	for _, c := range cases {
		if got := formatPageETA(c.secs); got != c.want {
			t.Errorf("formatPageETA(%v) = %q，want %q", c.secs, got, c.want)
		}
	}
}

// TestFormatPageProgressFitsTerminalWidth 钉住宽度预算：80 列必须截断（以 … 结尾），
// 100/120 列不得溢出。
func TestFormatPageProgressFitsTerminalWidth(t *testing.T) {
	snap := pageProgressSnapshot{Completed: 2, Index: 2, PageCount: 8, Bytes: 1023 << 30,
		Elapsed: 3 * time.Minute, CompletedDurSec: 200, RemainingDurSec: 600}
	for _, width := range []int{80, 100, 120} {
		line := formatPageProgress(snap, width)
		if line == "" {
			t.Fatalf("width %d: 不应为空", width)
		}
		if got := util.DisplayWidth(line); got > width {
			t.Errorf("width %d: 行显示宽度 %d 溢出", width, got)
		}
		if width == 80 && !strings.HasSuffix(line, "…") {
			t.Errorf("width 80: 超预算应截断并以 … 结尾，实际 %q", line)
		}
		if width == 120 && strings.HasSuffix(line, "…") {
			t.Errorf("width 120: 预算充足不应截断，实际 %q", line)
		}
	}
}

// TestPageProgressStateAccumulates 钉住累计口径：完成页计数 + 主产物字节（stat 失败不计）
// + 已完成 Dur 累加，并逐行打印。
func TestPageProgressStateAccumulates(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "P1.m4a")
	p2 := filepath.Join(dir, "P2.m4a")
	if err := os.WriteFile(p1, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &pageProgressState{started: time.Now()}
	out := captureStdout(t, func() {
		st.onPageDone(workflow.PageDoneEvent{Index: 1, PageCount: 3, DurSec: 60, RemainingDurSec: 120, ProductPath: p1})
		st.onPageDone(workflow.PageDoneEvent{Index: 2, PageCount: 3, DurSec: 60, RemainingDurSec: 60, ProductPath: p2})
		st.onPageDone(workflow.PageDoneEvent{Index: 3, PageCount: 3, DurSec: 60, RemainingDurSec: 0, ProductPath: filepath.Join(dir, "missing.m4a")})
	})
	if !strings.Contains(out, "[1/3]") || !strings.Contains(out, "[2/3]") || !strings.Contains(out, "[3/3]") {
		t.Fatalf("应逐页打印 [i/N]，实际输出: %s", out)
	}
	if !strings.Contains(out, "累计 2.93 KB") {
		t.Errorf("前两页合计 3000 字节应显示为 2.93 KB，实际输出: %s", out)
	}
	if strings.Contains(out, "累计 0 bytes") {
		t.Errorf("累计字节不应归零（stat 失败只跳过该页，不清零累计），实际输出: %s", out)
	}
}

// TestInstallPageProgressGate 钉住门控：非交互 stdout、--progress-json、-I、
// --print-urls、--info-json 一律不安装钩子（机器契约逐字不变）。
func TestInstallPageProgressGate(t *testing.T) {
	orig := progressStdoutIsTerminal
	t.Cleanup(func() { progressStdoutIsTerminal = orig })

	t.Run("非交互终端不安装", func(t *testing.T) {
		progressStdoutIsTerminal = func() bool { return false }
		wf := workflow.New(config.DefaultMyOption(), nil)
		if installPageProgress(wf, config.DefaultMyOption(), false, time.Now()) {
			t.Fatal("非交互 stdout 不应安装聚合行")
		}
		if wf.OnPageDone != nil {
			t.Fatal("非交互 stdout 不应设置 OnPageDone")
		}
	})

	t.Run("机器输出模式不安装", func(t *testing.T) {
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
			wf := workflow.New(c.cfg, nil)
			if installPageProgress(wf, c.cfg, c.json, time.Now()) || wf.OnPageDone != nil {
				t.Errorf("%s 模式不应安装聚合行", c.name)
			}
		}
	})

	t.Run("交互终端安装", func(t *testing.T) {
		progressStdoutIsTerminal = func() bool { return true }
		wf := workflow.New(config.DefaultMyOption(), nil)
		if !installPageProgress(wf, config.DefaultMyOption(), false, time.Now()) {
			t.Fatal("交互终端应安装聚合行")
		}
		if wf.OnPageDone == nil {
			t.Fatal("交互终端应设置 OnPageDone")
		}
	})
}
