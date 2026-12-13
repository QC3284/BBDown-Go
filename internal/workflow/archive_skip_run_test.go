package workflow

import (
	"os"
	"strings"
	"testing"
)

// TestRunSkipsArchivedAidWithoutOnlyShowInfo 补钉 C4 的非 -I 归档跳过路径（qa task-27 F3-b）：
// archive_run_test.go 已经覆盖「分P筛选下何时写归档」与「-I 不跳过已归档稿件」，
// 但「tracker 非 nil 且稿件已归档 → 命中『已下载过, 跳过下载』」这条正向分支本身没被钉住。
//
// 变异验证（编辑器改回、不 commit）：删掉 Run 里的 archive skip 分支
// （if tracker != nil && w.checkAidArchived(...) { ... continue }）→ 本用例红
// （不再打出跳过日志，且会真的下载并产出 多P稿件/ 下的文件）；
// 若只删掉 tracker != nil 门控，则 -I 会被误跳过，TestRunOnlyShowInfoNeverWritesArchive 红。
func TestRunSkipsArchivedAidWithoutOnlyShowInfo(t *testing.T) {
	h := newArchiveRunHarness(t, 2)
	if err := os.WriteFile(h.arch, []byte("1|"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()
	if err != nil {
		t.Fatalf("已归档稿件的 Run 失败: %v，输出: %s", err, out)
	}
	if !strings.Contains(out, "已下载过, 跳过下载") {
		t.Fatalf("tracker 非 nil 且稿件已归档时应命中跳过分支，输出: %s", out)
	}

	// 跳过分支在 downloadOnePage 之前 continue：两页都不该产出任何文件。
	// 用 os.Stat 判存在性（跨平台判据），不做路径字符串比较。
	if _, statErr := os.Stat("多P稿件"); !os.IsNotExist(statErr) {
		t.Errorf("归档跳过不应产出下载目录，Stat err=%v", statErr)
	}

	// 跳过不等于重新归档：已有归档内容必须原样保留，不得重复追加。
	if got := h.archiveContent(); got != "1|" {
		t.Errorf("跳过分支不得改写归档，archives=%q", got)
	}
}
