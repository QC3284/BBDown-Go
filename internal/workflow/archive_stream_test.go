package workflow

import (
	"io"
	"strings"
	"testing"
)

// countingReader 统计 Read 调用次数：提前停止的用例要证明「命中之后不再读」。
type countingReader struct {
	r     io.Reader
	reads int
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

// TestContainsArchiveAidMatchesWholeEntries 移植上游 5be87f3 的 ArchiveLookupTests 矩阵。
// 归档格式是「每条以 | 结尾」，文件开头没有 |：查找串两侧要各补一个虚拟 |，
// 否则第一条与最后一条都匹配不到。
//
// 变异验证：删掉 containsArchiveAid 结尾补的那个虚拟 | → 「末条命中」「空文件查空 aid」红；
// 删掉开头补的 | → 「首条命中」红。
func TestContainsArchiveAidMatchesWholeEntries(t *testing.T) {
	cases := []struct {
		name    string
		content string
		aid     string
		want    bool
	}{
		{"中间条目命中", "12|123|7", "7", true},
		{"条目前缀不算命中", "12|123|7", "23", false},
		{"首条命中", "12|123|7|", "12", true},
		{"首条前缀不算命中", "12|123|7|", "1", false},
		{"aid 含分隔符不匹配", "12|123", "12|123", false},
		{"空文件查非空 aid", "", "7", false},
		{"空文件查空 aid", "", "", true},
		{"末条命中", "1|2|", "2", true},
		{"末条缺少结尾分隔符也命中（尾部补虚拟 |）", "1|2", "2", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := containsArchiveAid(strings.NewReader(c.content), c.aid); got != c.want {
				t.Errorf("containsArchiveAid(%q, %q) = %v, want %v", c.content, c.aid, got, c.want)
			}
		})
	}
}

// TestContainsArchiveAidFindsEntryAcrossReadBoundary 让匹配串正好横跨两块读缓冲：
// 第一块以 "|12" 结束、第二块从 "345|" 开始。只有保留 len(entry)-1 字节到下一块
// 开头才可能命中（上游同款边界用例）。
func TestContainsArchiveAidFindsEntryAcrossReadBoundary(t *testing.T) {
	content := strings.Repeat("9", archiveReadBufferSize-3) + "|12345|17"
	cases := []struct {
		name string
		aid  string
		want bool
	}{
		{"跨块条目命中", "12345", true},
		{"跨块条目前缀不算命中", "1234", false},
		{"跨块条目多一位不算命中", "123457", false},
		{"跨块之后的条目命中", "17", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := containsArchiveAid(strings.NewReader(content), c.aid); got != c.want {
				t.Errorf("跨缓冲查找 %q = %v, want %v", c.aid, got, c.want)
			}
		})
	}
}

// TestContainsArchiveAidStopsReadingAfterMatch 钉住「命中即返回」：
// 旧实现（整文件 ReadFile + Split）没有这个问题，但新实现若忘了提前返回，
// 大归档里命中第一条也要读完整份文件——这就是 5be87f3 要消除的成本。
//
// 变异验证：把命中分支的 return true 改成先读完再返回（或用 io.ReadFull 强行填满缓冲）
// → Read 调用次数 > 1，本用例红。
func TestContainsArchiveAidStopsReadingAfterMatch(t *testing.T) {
	r := &countingReader{r: strings.NewReader("5|12|123")}
	if !containsArchiveAid(r, "12") {
		t.Fatal("应当命中第一条之后的条目 12")
	}
	if r.reads != 1 {
		t.Errorf("命中后不应继续读：Read 调用 %d 次，want 1", r.reads)
	}
}
