package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/substore"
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

// TestSubCheckPerSubDirAbortsOnCorruptDirectoryMap 钉住 --per-sub-dir 的映射错误
// 必须一路传回命令（qa task-48 F3）：PlanSubDirs 硬失败后若被吞掉，
// 后续会把所有订阅按空计划平铺到 work-dir，产物目录与历史全部错位。
//
// 变异验证：让 PlanSubDirs 在映射损坏时退回空映射（吞掉 loadDirectoryMap 错误），
// 本用例拿到 nil 错误并把订阅下到平铺目录，变红。
func TestSubCheckPerSubDirAbortsOnCorruptDirectoryMap(t *testing.T) {
	root := t.TempDir()
	setSubStoreRoot(t, root)
	if err := substore.Add("mid:1", "UP", ""); err != nil {
		t.Fatalf("substore.Add: %v", err)
	}
	// 手改成 Windows 非法目录名：派生与校验都必须拦下（不是每轮重算，而是隔离 + 硬失败）。
	mapPath := filepath.Join(root, "BBDownSubscriptions.directories.json")
	if err := os.WriteFile(mapPath, []byte("{\"mid:1\": \"mid:1\"}"), 0o644); err != nil {
		t.Fatalf("写目录映射: %v", err)
	}

	rootCmd.SetArgs([]string{"sub", "check", "--per-sub-dir"})
	defer rootCmd.SetArgs(nil)

	var runErr error
	out := captureStdout(t, func() {
		_, runErr = rootCmd.ExecuteC()
	})

	if runErr == nil {
		t.Fatalf("--per-sub-dir 遇到损坏映射必须硬失败，实际返回 nil")
	}
	if !strings.Contains(runErr.Error(), "订阅目录映射损坏") {
		t.Errorf("错误文案应说明目录映射损坏，实际 %q", runErr.Error())
	}
	if strings.Contains(out, "当前没有订阅") {
		t.Errorf("不能把映射损坏当成空清单，实际输出 %q", out)
	}
	// 损坏映射必须被隔离（移走），而不是留在原位继续被读。
	if _, statErr := os.Stat(mapPath); !os.IsNotExist(statErr) {
		t.Errorf("损坏映射应当被隔离移走，实际仍存在（stat err=%v）", statErr)
	}
	if copies, _ := filepath.Glob(mapPath + ".corrupt-*"); len(copies) != 1 {
		t.Errorf("应当恰好留下 1 个映射隔离副本，实际 %v", copies)
	}
}
