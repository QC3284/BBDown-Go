package workflow

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/download"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/parser"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// workspaceLockHarness 是 C7（上游 4317c6b）工作区锁的离线回放基座：假 playurl + 测试
// 自带的假 CDN（可在下载请求上放闸门，用来观察两个分P 是否真的并发）。页面全部 audio-only，
// 因此工作区产物只有 "<aid>/<aid>.P<n>.<cid>.m4a"，最终挪到各自 savePath。
type workspaceLockHarness struct {
	cfg      config.MyOption
	pcfg     config.AppSettings
	client   *util.HTTPClient
	vInfo    *entity.VInfo
	pageOne  entity.Page // aid "1" 的分P1
	pageTwo  entity.Page // aid "1" 的分P2（不同 cid、不同产物）
	otherAid entity.Page // aid "2" 的分P1（不同工作区）
}

func newWorkspaceLockHarness(t *testing.T, cdnHandler http.HandlerFunc) *workspaceLockHarness {
	t.Helper()
	t.Chdir(t.TempDir()) // 页面把 "<aid>/" 建在进程工作目录下

	cdn := httptest.NewServer(cdnHandler)
	t.Cleanup(cdn.Close)

	playTmpl := "{'code':0,'data':{'dash':{'duration':100,'audio':[{'id':30280,'codecid':0,'codecs':'mp4a.40.2','bandwidth':64000,'base_url':'%s/a.m4s'}]}}}"
	playURL := strings.ReplaceAll(fmt.Sprintf(playTmpl, cdn.URL), "'", string('"'))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(playURL))
	}))
	t.Cleanup(srv.Close)

	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	cfg := config.DefaultMyOption()
	cfg.AudioOnly = true
	cfg.SkipCover = true
	cfg.SkipSubtitle = true
	cfg.SkipMux = true
	cfg.ForceReplaceHost = false
	cfg.AllowPcdn = true
	cfg.RetryDelay = 1

	pcfg := config.DefaultAppSettings()
	pcfg.Host = strings.TrimPrefix(srv.URL, "https://")
	pcfg.TvHost = pcfg.Host
	pcfg.EpHost = pcfg.Host
	pcfg.Wbi = "test_wbi_key"

	pageOne := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t1", Dur: 100}
	pageTwo := entity.Page{Index: 2, Aid: "1", Cid: "3", Title: "t2", Dur: 100}
	otherAid := entity.Page{Index: 1, Aid: "2", Cid: "4", Title: "t3", Dur: 100}
	pages := []entity.Page{pageOne, pageTwo, otherAid}

	return &workspaceLockHarness{
		cfg:      cfg,
		pcfg:     pcfg,
		client:   client,
		vInfo:    &entity.VInfo{Title: "t", PagesInfo: pages},
		pageOne:  pageOne,
		pageTwo:  pageTwo,
		otherAid: otherAid,
	}
}

// newRunner 给每个并发任务一套独立的 Workflow/Parser（Workflow 持有的页面状态不能共享）。
func (h *workspaceLockHarness) newRunner() (*Workflow, *parser.Parser) {
	return New(h.cfg, h.client), parser.NewParser(h.client, h.pcfg)
}

func (h *workspaceLockHarness) runPage(ctx context.Context, wf *Workflow, p *parser.Parser, page entity.Page, format string) bool {
	dlCfg := download.DownloadConfig{Client: h.client, RetryCount: 1, RetryDelayMs: 1}
	return wf.downloadOnePage(ctx, p, page, h.vInfo, h.vInfo.PagesInfo, "av1", format, "web",
		map[string]int{}, map[string]int{}, "", "", dlCfg, false, nil)
}

func workspaceTestBody() []byte {
	body := make([]byte, 32<<10)
	for i := range body {
		body[i] = byte(i % 241)
	}
	return body
}

func workspaceTestServer(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}
}

func workspaceTestCwd(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取当前工作目录失败: %v", err)
	}
	return cwd
}

// workspaceLockRefs 返回某个锁键当前的持有者+等待者引用数（测试同步用：等待第二页登记
// 为等待者，而不是用固定 sleep 猜它有没有被挡住）。
func workspaceLockRefs(key pathLockKey) int {
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	if l, ok := pathLocks[key]; ok {
		return l.refs
	}
	return 0
}

// waitWorkspaceWaiter 轮询锁注册表，直到 key 的引用数达到 want；若第二页在锁释放前
// 就结束（锁缺失/未生效），立即失败。轮询有上限，不使用固定 sleep。
func waitWorkspaceWaiter(t *testing.T, key pathLockKey, want int, secondDone <-chan bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case ok := <-secondDone:
			t.Fatalf("同一 aid 的第二个分P 在锁释放前就结束了（ok=%v）：workspace 锁没有生效", ok)
		case <-ticker.C:
		}
		if got := workspaceLockRefs(key); got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 内没有等到 workspace 等待者（key=%v refs=%d，want >= %d）：锁没有生效或键不一致",
				timeout, key, workspaceLockRefs(key), want)
		}
	}
}

func workspaceResultWithin(t *testing.T, ch <-chan bool, timeout time.Duration) (bool, bool) {
	t.Helper()
	select {
	case v := <-ch:
		return v, true
	case <-time.After(timeout):
		return false, false
	}
}

func workspaceTestProduct(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("产物 %s 不存在: %v", path, err)
	}
	if info.Size() == 0 {
		t.Fatalf("产物 %s 为空", path)
	}
}

// TestWorkspaceLockSerialisesSameAidPages 是 C7 的核心回归：同一 aid 的两个分P（不同 savePath）
// 并发下载时必须串行，第二个分P 在第一个分P 整页收尾前不得进入工作区/发下载请求。
// 变异验证：撤掉 downloadOnePage 入口的 workspace 锁获取，本用例必须变红。
func TestWorkspaceLockSerialisesSameAidPages(t *testing.T) {
	var hits int32
	var released int32
	var overlapped int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	// 失败路径（例如锁被撤掉、用例在闸门打开前就 Fatal）也必须放行 CDN 处理器：
	// httptest.Server.Close 会等待挂起的请求，否则整个测试二进制卡在收尾。
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	body := workspaceTestBody()
	cdnHandler := func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		if n == 1 {
			close(firstEntered)
			<-releaseFirst
		} else if atomic.LoadInt32(&released) == 0 {
			atomic.StoreInt32(&overlapped, 1)
		}
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}
	h := newWorkspaceLockHarness(t, cdnHandler)
	// 注册在基座之后：LIFO 清理时先放行闸门，再关闭 httptest 服务器（否则 Close 会等挂起请求）。
	t.Cleanup(releaseGate)
	wfA, pA := h.newRunner()
	wfB, pB := h.newRunner()

	doneA := make(chan bool, 1)
	go func() { doneA <- h.runPage(context.Background(), wfA, pA, h.pageOne, "out1") }()
	select {
	case <-firstEntered:
	case <-time.After(15 * time.Second):
		t.Fatal("第一个分P 15s 内没有发出 CDN 请求")
	}

	doneB := make(chan bool, 1)
	go func() { doneB <- h.runPage(context.Background(), wfB, pB, h.pageTwo, "out2") }()

	// 第二个分P 必须在引用计数里表现为等待者；它若在释放前就结束，说明锁没生效。
	waitWorkspaceWaiter(t, workspaceLockKey(workspaceTestCwd(t), "1"), 2, doneB, 5*time.Second)

	atomic.StoreInt32(&released, 1)
	releaseGate()

	okA, gotA := workspaceResultWithin(t, doneA, 15*time.Second)
	if !gotA {
		t.Fatal("第一个分P 释放锁后仍未收尾")
	}
	okB, gotB := workspaceResultWithin(t, doneB, 15*time.Second)
	if !gotB {
		t.Fatal("第二个分P 在锁释放后仍未收尾")
	}
	if !okA || !okB {
		t.Fatalf("两个分P 都应成功: okA=%v okB=%v", okA, okB)
	}
	if atomic.LoadInt32(&overlapped) != 0 {
		t.Fatal("同一 aid 的两个分P 同时在下载：workspace 锁没有串行化页面执行")
	}
	if atomic.LoadInt32(&hits) == 0 {
		t.Fatal("假 CDN 一次请求都没收到，用例没有真正下载")
	}
	workspaceTestProduct(t, "out1.m4a")
	workspaceTestProduct(t, "out2.m4a")
}

// TestWorkspaceLockDoesNotBlockDifferentAids 是负向控制：不同 aid 各有各的工作区，
// 第一个分P 卡在下载时第二个 aid 必须能跑完（锁键不能退化成一把全局锁）。
func TestWorkspaceLockDoesNotBlockDifferentAids(t *testing.T) {
	var firstHits int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	body := workspaceTestBody()
	cdnHandler := func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&firstHits, 1) == 1 {
			close(firstEntered)
			<-releaseFirst
		}
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}
	h := newWorkspaceLockHarness(t, cdnHandler)
	t.Cleanup(releaseGate)
	wfA, pA := h.newRunner()
	wfB, pB := h.newRunner()

	doneA := make(chan bool, 1)
	go func() { doneA <- h.runPage(context.Background(), wfA, pA, h.pageOne, "out1") }()
	select {
	case <-firstEntered:
	case <-time.After(15 * time.Second):
		t.Fatal("第一个分P 15s 内没有发出 CDN 请求")
	}

	doneB := make(chan bool, 1)
	go func() { doneB <- h.runPage(context.Background(), wfB, pB, h.otherAid, "out2") }()
	okB, gotB := workspaceResultWithin(t, doneB, 10*time.Second)
	if !gotB || !okB {
		t.Fatalf("另一个 aid 被 workspace 锁挡住了（gotB=%v okB=%v）：锁键必须按 aid 隔离", gotB, okB)
	}

	releaseGate()
	okA, gotA := workspaceResultWithin(t, doneA, 15*time.Second)
	if !gotA || !okA {
		t.Fatalf("第一个分P 应在释放后成功（gotA=%v okA=%v）", gotA, okA)
	}
	workspaceTestProduct(t, "out1.m4a")
	workspaceTestProduct(t, "out2.m4a")
}

// TestWorkspaceLockCancelledWaiterLeavesNoResidue：等待锁期间被取消的页面不执行任何
// 工作（上游 4317c6b CancelledWorkspaceWait_DoesNotRunPageOrLeaveLockRegistered），
// 不在锁注册表里留条目；取消之后同一 aid 的重跑必须成功。
func TestWorkspaceLockCancelledWaiterLeavesNoResidue(t *testing.T) {
	var hits int32
	body := workspaceTestBody()
	h := newWorkspaceLockHarness(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	})

	// 先直接用生产锁持有 aid "1" 的工作区，模拟另一个任务正在处理同一 aid。
	wfHold, _ := h.newRunner()
	release, err := wfHold.lockWorkspace(context.Background(), "1")
	if err != nil {
		t.Fatalf("持有 workspace 锁失败: %v", err)
	}
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(release) }
	defer releaseHolder()

	key := workspaceLockKey(workspaceTestCwd(t), "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wfB, pB := h.newRunner()
	doneB := make(chan bool, 1)
	go func() { doneB <- h.runPage(ctx, wfB, pB, h.pageOne, "out-cancelled") }()

	waitWorkspaceWaiter(t, key, 2, doneB, 5*time.Second)
	cancel()
	okB, gotB := workspaceResultWithin(t, doneB, 5*time.Second)
	if !gotB {
		t.Fatal("等待工作区锁的页面在取消后没有及时返回：等待必须响应 ctx 取消")
	}
	if okB {
		t.Fatal("被取消的等待者不应开始下载并返回成功")
	}
	if got := workspaceLockRefs(key); got != 1 {
		t.Fatalf("取消后锁注册表应只剩持有者的 1 个引用，实际 %d（等待者泄漏了条目）", got)
	}

	releaseHolder()
	pathLocksMu.Lock()
	left := len(pathLocks)
	pathLocksMu.Unlock()
	if left != 0 {
		t.Fatalf("锁释放后注册表仍有 %d 个条目", left)
	}

	// 取消没有留下死锁/残留条目：同一 aid 的重跑必须正常完成并真的下载。
	wfC, pC := h.newRunner()
	doneC := make(chan bool, 1)
	go func() { doneC <- h.runPage(context.Background(), wfC, pC, h.pageOne, "out-after-cancel") }()
	okC, gotC := workspaceResultWithin(t, doneC, 15*time.Second)
	if !gotC || !okC {
		t.Fatalf("取消后的重跑应成功（gotC=%v okC=%v）", gotC, okC)
	}
	if atomic.LoadInt32(&hits) == 0 {
		t.Fatal("取消后的重跑没有发出任何 CDN 请求，用例没有真正下载")
	}
	workspaceTestProduct(t, "out-after-cancel.m4a")
	pathLocksMu.Lock()
	left = len(pathLocks)
	pathLocksMu.Unlock()
	if left != 0 {
		t.Fatalf("重跑结束后锁注册表仍有 %d 个条目", left)
	}
}

// TestWorkspaceLockKeyNormalisation 钉住键归一化：同一工作区的 "./1" 与 "1" 是一个键，
// 文件作用域与工作区作用域即使路径相同也互不相干，空 aid 有稳定的占位键。
func TestWorkspaceLockKeyNormalisation(t *testing.T) {
	root := t.TempDir()
	if a, b := workspaceLockKey(root, "./1"), workspaceLockKey(root, "1"); a != b {
		t.Fatalf("workspaceLockKey 未归一化同一路径: %v vs %v", a, b)
	}
	wsKey := workspaceLockKey(root, "1")
	if wsKey.scope != lockScopeWorkspace {
		t.Fatalf("workspace 键的作用域 = %v, want %v", wsKey.scope, lockScopeWorkspace)
	}
	if fileKey := productLockKey(wsKey.path); fileKey == wsKey {
		t.Fatal("文件作用域与工作区作用域的键不应相等（两层锁互不相干）")
	}
	if empty := workspaceLockKey(root, "   "); empty.path != "<empty>" {
		t.Fatalf("空 aid 的锁键 = %q, want %q", empty.path, "<empty>")
	}
}
