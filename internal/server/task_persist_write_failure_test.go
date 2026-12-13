package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPersistFinishedTasksRemovesTemporaryFileOnWriteFailure 钉住 upstream f26089f 的
// 清理语义：落盘失败（磁盘满 / 权限不足）时，已经写了一半的 <taskFile>.tmp-<jobid>
// 必须删掉，不能每失败一次就在任务清单旁边多留一个新名字的残片。
//
// 断言用有界轮询而不是固定 Sleep：清理本身是同步的，轮询只是不让「实现改成异步清理」
// 这类合理改动被误判为失败；上限到了还没消失才算红。
//
// 变异验证：删掉 persistFinishedTasks 写失败分支里的 os.Remove(tmp) → 本用例红。
func TestPersistFinishedTasksRemovesTemporaryFileOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	s := &APIServer{taskFile: filepath.Join(dir, "bbdown-tasks.json")}
	// 先放一份已有清单：失败路径不得动它（rename 没有发生）。
	if err := os.WriteFile(s.taskFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	origWrite := writeTaskSnapshot
	t.Cleanup(func() { writeTaskSnapshot = origWrite })
	writeTaskSnapshot = func(path string, data []byte, mode os.FileMode) error {
		// 先真的落半份，再报错——模拟写到一半时磁盘满/权限被改。
		if err := os.WriteFile(path, data[:len(data)/2], mode); err != nil {
			t.Fatalf("造半截临时文件失败: %v", err)
		}
		return errors.New("disk full")
	}

	s.persistFinishedTasks()

	deadline := time.Now().Add(2 * time.Second)
	for {
		residues := taskTmpResidues(t, s.taskFile)
		if len(residues) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("落盘失败后残留了临时文件: %v", residues)
		}
		time.Sleep(10 * time.Millisecond)
	}

	data, err := os.ReadFile(s.taskFile)
	if err != nil {
		t.Fatalf("已有清单不该被失败路径破坏: %v", err)
	}
	if string(data) != "old" {
		t.Fatalf("已有清单内容被改写: %q", data)
	}
}

// taskTmpResidues 列出 <taskFile>.tmp-<jobid> 残片。用目录枚举而不是 filepath.Glob：
// t.TempDir() 的路径可能含 glob 元字符，前缀匹配才是这里真正要表达的语义。
func taskTmpResidues(t *testing.T, taskFile string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(taskFile))
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	prefix := filepath.Base(taskFile) + ".tmp-"
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}
