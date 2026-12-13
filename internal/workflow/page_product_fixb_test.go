package workflow

import (
	"os"
	"testing"
)

// 本文件钉住 qa task-17 F2-1 的第二部分（Fix-B，独立提交）：
// AudioOnly + --skip-mux 把音频轨 Rename 到目标路径前必须先建父目录，否则多P 模板
// （<videoTitle>/ 子目录）下 Rename 静默失败、产物滞留分P工作目录，pageProduct/OnSaved
// 仍指向从未创建的 savePath——页间聚合行 stat 失败、累计恒为 0。

// TestRunSkipMuxPageProductsPointAtRealFiles 是 Run 级回归：多P + AudioOnly + --skip-mux 时
// 每一页的 PageDoneEvent.ProductPath 都必须能 stat 到非空文件，聚合累计才不为 0。
// 变异验证：删掉 Rename 前的 MkdirAll → 产物落不到 savePath，本用例红。
func TestRunSkipMuxPageProductsPointAtRealFiles(t *testing.T) {
	events, err := runWithPageDone(t, 2)
	if err != nil {
		t.Fatalf("Run 应成功: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("两页成功应发 2 个事件，实际 %d: %+v", len(events), events)
	}
	var totalBytes int64
	for i, e := range events {
		if e.ProductPath == "" {
			t.Errorf("事件 %d 应带主产物路径", i)
			continue
		}
		info, statErr := os.Stat(e.ProductPath)
		if statErr != nil {
			t.Errorf("事件 %d 的产物 %q 不存在（聚合行会统计为 0）: %v", i, e.ProductPath, statErr)
			continue
		}
		if info.Size() <= 0 {
			t.Errorf("事件 %d 的产物 %q 为空文件", i, e.ProductPath)
			continue
		}
		totalBytes += info.Size()
	}
	if totalBytes <= 0 {
		t.Fatalf("聚合累计应大于 0（否则聚合行显示累计 0 bytes），实际 %d", totalBytes)
	}
}

// TestAudioOnlySkipMuxCreatesProductParentDirectory 钉住 Fix-B：AudioOnly + --skip-mux 直落
// 目标路径前必须 MkdirAll 父目录。模板带子目录（"sub/out"）时旧实现 Rename 静默失败，
// 产物留在分P工作目录，pageProduct 指向不存在的 "sub/out.m4a"。
func TestAudioOnlySkipMuxCreatesProductParentDirectory(t *testing.T) {
	h := newLegacySkipHarness(t, 1)
	ok, out := h.run(t, "sub/out")
	if !ok {
		t.Fatalf("应下载成功（Rename 前需建父目录），输出: %s", out)
	}
	if h.wf.pageProduct != "sub/out.m4a" {
		t.Fatalf("pageProduct = %q，want sub/out.m4a", h.wf.pageProduct)
	}
	info, err := os.Stat("sub/out.m4a")
	if err != nil {
		t.Fatalf("产物应落在目标路径 sub/out.m4a: %v", err)
	}
	if info.Size() <= 0 {
		t.Fatalf("产物应为非空文件，实际 %d 字节", info.Size())
	}
}
