package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSubCheckFailsHardWhenSubscriptionDataMissingButIsolatedCopyExists 钉住
// 25 文档 2d/2g 的 Gap(i)：清单文件缺失但存在 <name>.corrupt-* 隔离副本时，
// sub check 必须以硬失败中止，不能把「数据被隔离」当成「空清单」——后者的
// 「当前没有订阅」提示会让用户以为从没订阅过，而实际是上次损坏后数据被移走了。
//
// 变异验证：删掉 substore.Load 里缺失文件分支的 isolatedCopyOf 检查（退回
// 「缺失 = 空清单」），本用例拿到 nil 错误并且输出出现「当前没有订阅」，变红。
func TestSubCheckFailsHardWhenSubscriptionDataMissingButIsolatedCopyExists(t *testing.T) {
	root := t.TempDir()
	setSubStoreRoot(t, root)
	// 只留隔离副本，没有清单本体（模拟上次读取失败后已被隔离）。
	isolated := filepath.Join(root, "BBDownSubscriptions.json.corrupt-20260101120000.000-1")
	if err := os.WriteFile(isolated, []byte("[]"), 0o644); err != nil {
		t.Fatalf("写隔离副本: %v", err)
	}

	rootCmd.SetArgs([]string{"sub", "check"})
	defer rootCmd.SetArgs(nil)

	var runErr error
	out := captureStdout(t, func() {
		_, runErr = rootCmd.ExecuteC()
	})

	if runErr == nil {
		t.Fatalf("清单缺失但有隔离副本时 sub check 必须硬失败，实际返回 nil")
	}
	if !strings.Contains(runErr.Error(), "隔离副本") || !strings.Contains(runErr.Error(), "缺失") {
		t.Errorf("错误文案应说明清单缺失且发现隔离副本，实际 %q", runErr.Error())
	}
	if strings.Contains(out, "当前没有订阅") {
		t.Errorf("不能把隔离副本当成空清单而误报「当前没有订阅」，实际输出 %q", out)
	}
}
