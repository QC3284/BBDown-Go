package workflow

import (
	"os"
	"path/filepath"
	"testing"
)

// 产物存在性判定：默认（上游语义）存在且非空就跳过；--overwrite 由调用方短路（永不跳过）。
// 3.1.6 起判定接收「当前命名 + 历史命名」候选列表（C14，BBDownT 1f39177），此处只钉住
// 候选遍历与 --overwrite 短路本身；历史补零的端到端用例在 legacy_page_skip_test.go。
//
// 变异验证：把 existingProductPath 的 `overwrite` 短路删掉 → 「--overwrite 必须重下」变红；
// 把它改成只看 candidates[0] → 「默认按候选顺序命中文档」变红。
func TestSkipExistingProduct(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "done.mp4")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.mp4")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.mp4")

	// 上游语义
	if !skipExistingProduct(existing) {
		t.Error("已存在且非空的产物应当被跳过")
	}
	if skipExistingProduct(empty) {
		t.Error("空产物不该被当成已完成")
	}
	if skipExistingProduct(missing) {
		t.Error("不存在的产物不该被跳过")
	}

	// --overwrite：调用生产代码里的同一条判定（不是用例里复制的副本）
	if _, ok := existingProductPath(true, []string{existing}); ok {
		t.Error("--overwrite 时必须重下（不跳过）")
	}
	// 默认：按候选顺序返回命中的那一个（missing 在 existing 之前，证明确实遍历了候选）；
	// 同一函数也服务历史补零候选。
	if got, ok := existingProductPath(false, []string{missing, existing}); !ok || got != existing {
		t.Errorf("默认必须在候选里命中已存在的产物，got %q ok=%v", got, ok)
	}
	if _, ok := existingProductPath(false, []string{missing}); ok {
		t.Error("候选都不存在时不应判跳过")
	}
}
