package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 本文件钉住 task-15（UI Gap1-B）的 workflow 侧契约：OnPageDone 只在**成功**页触发
// （归档跳过与失败页不发事件），PageCount/RemainingDurSec 用本次实际下载页的集合与时长，
// ProductPath 指向该页主产物（跳检命中历史补零命名时记录实际命中的那份）。

// runWithPageDone 复用 archiveRunHarness 的离线回放基座（Run 全程无真网络），
// 但自己建 Workflow 以便安装 OnPageDone 钩子。
func runWithPageDone(t *testing.T, pageCount int) ([]PageDoneEvent, error) {
	t.Helper()
	h := newArchiveRunHarness(t, pageCount)
	wf := New(h.cfg, util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil))
	var events []PageDoneEvent
	wf.OnPageDone = func(e PageDoneEvent) { events = append(events, e) }
	var runErr error
	captureStdout(t, func() { runErr = wf.Run(context.Background()) })
	return events, runErr
}

// TestRunEmitsPageDoneForEachSuccessfulPage 是 Run 级接线回归：多P全部成功时逐页发事件，
// 事件自带真实页号、本次下载页数、本页时长、剩余时长与主产物路径。
func TestRunEmitsPageDoneForEachSuccessfulPage(t *testing.T) {
	events, err := runWithPageDone(t, 2)
	if err != nil {
		t.Fatalf("Run 应成功: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("两页成功应发 2 个事件，实际 %d: %+v", len(events), events)
	}
	wantIndexes := []int{1, 2}
	wantRemaining := []int{100, 0}
	for i, e := range events {
		if e.Index != wantIndexes[i] {
			t.Errorf("事件 %d 页号 = %d，want %d", i, e.Index, wantIndexes[i])
		}
		if e.PageCount != 2 {
			t.Errorf("事件 %d PageCount = %d，want 2（归档跳过与失败的不计）", i, e.PageCount)
		}
		if e.DurSec != 100 {
			t.Errorf("事件 %d DurSec = %d，want 100", i, e.DurSec)
		}
		if e.RemainingDurSec != wantRemaining[i] {
			t.Errorf("事件 %d RemainingDurSec = %d，want %d", i, e.RemainingDurSec, wantRemaining[i])
		}
		if e.ProductPath == "" {
			t.Errorf("事件 %d 应带主产物路径", i)
			continue
		}
		// 产物路径必须能在磁盘上 stat 到（F2-1 修复后 --skip-mux 的 AudioOnly 产物会
		// 落盘到 savePath；落盘断言见 page_product_test.go 的 Run 级用例）。
	}
}

// TestRunEmitsSinglePageDoneWithCountOne 钉住 N=1 也发事件：是否打印由 CLI 侧按
// PageCount<=1 抑制，workflow 不替它猜「要不要打」。
func TestRunEmitsSinglePageDoneWithCountOne(t *testing.T) {
	events, err := runWithPageDone(t, 1)
	if err != nil {
		t.Fatalf("Run 应成功: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("单P成功应发 1 个事件（打印由 CLI 抑制），实际 %d", len(events))
	}
	if events[0].PageCount != 1 || events[0].RemainingDurSec != 0 {
		t.Errorf("单P事件 = %+v，want PageCount=1 RemainingDurSec=0", events[0])
	}
}

// TestRunPageLoopEmitsPageDoneOnlyForSuccessfulPages 钉住「只有成功页发事件」：中间一页失败，
// 前后成功页照常发事件，失败页既不计数也不发事件。
func TestRunPageLoopEmitsPageDoneOnlyForSuccessfulPages(t *testing.T) {
	wf := New(config.DefaultMyOption(), nil)
	wf.pageDownloadFn = func(_ context.Context, page entity.Page) bool {
		if page.Index == 2 {
			return false
		}
		wf.pageProduct = fmt.Sprintf("P%d.m4a", page.Index)
		return true
	}
	var events []PageDoneEvent
	wf.OnPageDone = func(e PageDoneEvent) { events = append(events, e) }
	pages := []entity.Page{
		{Index: 1, Aid: "1", Cid: "11", Title: "p1", Dur: 100},
		{Index: 2, Aid: "1", Cid: "12", Title: "p2", Dur: 120},
		{Index: 3, Aid: "1", Cid: "13", Title: "p3", Dur: 80},
	}
	var failed []int
	var loopErr error
	captureStdout(t, func() {
		failed, loopErr = wf.runPageLoop(context.Background(), pageLoopArgs{
			pagesInfo:  pages,
			vInfo:      &entity.VInfo{PagesInfo: pages},
			totalPages: 3,
			totalDur:   300,
		})
	})
	if loopErr != nil {
		t.Fatalf("runPageLoop 不应返回错误: %v", loopErr)
	}
	if len(failed) != 1 || failed[0] != 2 {
		t.Fatalf("failedPages = %v，want [2]", failed)
	}
	want := []PageDoneEvent{
		{Index: 1, PageCount: 3, DurSec: 100, RemainingDurSec: 200, ProductPath: "P1.m4a"},
		// 失败页的计划时长仍留在「总 Dur」里：预计按总 Dur 投影，不因一页失败就把
		// 它的时长从分母/剩余里抹掉（否则后续页的预计会偏低）。
		{Index: 3, PageCount: 3, DurSec: 80, RemainingDurSec: 120, ProductPath: "P3.m4a"},
	}
	if len(events) != len(want) {
		t.Fatalf("失败页不应发事件，实际 %d 个: %+v", len(events), events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Errorf("事件 %d = %+v，want %+v", i, events[i], want[i])
		}
	}
}

// TestRunPageLoopSkipsArchivedPagesWithoutEvent 钉住归档跳过页：不发事件、不计剩余时长，
// 后续未归档页照常发事件（PageCount 已把归档页排除）。
func TestRunPageLoopSkipsArchivedPagesWithoutEvent(t *testing.T) {
	dir := t.TempDir()
	orig := appDirFunc
	appDirFunc = func() string { return dir }
	t.Cleanup(func() { appDirFunc = orig })
	if err := os.WriteFile(filepath.Join(dir, "BBDown.archives"), []byte("1|"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultMyOption()
	cfg.SaveArchivesToFile = true
	wf := New(cfg, nil)
	wf.pageDownloadFn = func(_ context.Context, page entity.Page) bool {
		wf.pageProduct = fmt.Sprintf("P%d.m4a", page.Index)
		return true
	}
	var events []PageDoneEvent
	wf.OnPageDone = func(e PageDoneEvent) { events = append(events, e) }
	pages := []entity.Page{
		{Index: 1, Aid: "1", Cid: "11", Title: "p1", Dur: 100},
		{Index: 2, Aid: "2", Cid: "12", Title: "p2", Dur: 50},
	}
	out := captureStdout(t, func() {
		if _, err := wf.runPageLoop(context.Background(), pageLoopArgs{
			pagesInfo:  pages,
			vInfo:      &entity.VInfo{PagesInfo: pages},
			totalPages: 1,
			totalDur:   50,
		}); err != nil {
			t.Fatalf("runPageLoop 不应返回错误: %v", err)
		}
	})
	if !strings.Contains(out, "已下载过") {
		t.Fatalf("应命中归档跳过分支，输出: %s", out)
	}
	if len(events) != 1 {
		t.Fatalf("归档跳过页不应发事件，实际 %d 个: %+v", len(events), events)
	}
	if events[0].Index != 2 || events[0].PageCount != 1 || events[0].RemainingDurSec != 0 {
		t.Errorf("非归档页事件 = %+v，want Index=2 PageCount=1 Remaining=0", events[0])
	}
}

// TestDownloadOnePageSetsPageProductPath 钉住主产物路径的来源：正常下载记录新建产物；
// 跳检命中历史补零命名时记录实际命中（而不是新命名），保证累计字节统计到真实文件。
func TestDownloadOnePageSetsPageProductPath(t *testing.T) {
	t.Run("正常下载记录新产物", func(t *testing.T) {
		h := newLegacySkipHarness(t, 1)
		ok, out := h.run(t, "out")
		if !ok {
			t.Fatalf("应下载成功，输出: %s", out)
		}
		if h.wf.pageProduct != "out.m4a" {
			t.Fatalf("pageProduct = %q，want out.m4a", h.wf.pageProduct)
		}
		if _, err := os.Stat(h.wf.pageProduct); err != nil {
			t.Errorf("pageProduct 指向的产物应存在: %v", err)
		}
	})

	t.Run("跳检命中历史补零命名", func(t *testing.T) {
		h := newLegacySkipHarness(t, 12)
		if err := os.WriteFile("[P001]t.m4a", []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, out := h.run(t, "[P<pageNumberWithZero>]t")
		if !ok || !strings.Contains(out, "已存在, 跳过下载") {
			t.Fatalf("应命中跳检，ok=%v 输出: %s", ok, out)
		}
		if h.wf.pageProduct != "[P001]t.m4a" {
			t.Fatalf("pageProduct = %q，want 命中的 [P001]t.m4a", h.wf.pageProduct)
		}
	})
}
