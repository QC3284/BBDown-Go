package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// 本文件覆盖任务 D（3.2.0：合并原子性 + 分片尺寸重切分，上游 v1.7.12 Q8）的回归网：
//
//   - finalizeMultiThread：合并先写 .merging、按权威总长核对长度、rename 原子替换；失败删 .merging
//     并保留分片；成功后只清本次分片列表（不扫目录）。
//   - 尺寸重切分：分片 206 的 Content-Range 尾段声明了与 HEAD 探测不同的权威总长时，按权威总长
//     重新规划一次；第二次仍不一致必须报错，不能无限重下。
//
// 变异验证（提交说明里逐条记录）：去掉 finalizeMultiThread 的长度核对 → 短合并用例变红；
// 把清理改成扫描目录 → 无关分片用例变红；去掉重切分（把尺寸错位当致命错）→ 修复用例变红。

// TestFinalizeMultiThreadMergesAtomically：合并成功必须原子替换既有产物、清掉本次分片与轨道清单，
// 且不得误删同目录下无关任务的同名兄弟分片。
//
// 变异验证：把清理从「本次 clipPaths 列表」改成「扫描目录删所有 .vclip」→ 无关分片被误删，本用例变红。
func TestFinalizeMultiThreadMergesAtomically(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "video.mp4")
	clip0 := filepath.Join(dir, "00000_video.vclip")
	clip1 := filepath.Join(dir, "00001_video.vclip")
	part0 := bytes.Repeat([]byte{0x01}, 1024)
	part1 := bytes.Repeat([]byte{0x02}, 1024)
	if err := os.WriteFile(clip0, part0, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip1, part1, 0o644); err != nil {
		t.Fatal(err)
	}
	// 既有产物与轨道清单都要被替换/回收；同目录下其它任务的残留必须原样保留。
	if err := os.WriteFile(dest, []byte("OLD-PRODUCT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trackManifestPath(dest), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(dir, "00000_other.vclip")
	if err := os.WriteFile(unrelated, []byte("other-task"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := finalizeMultiThread(context.Background(), dest, []string{clip0, clip1}, 2048); err != nil {
		t.Fatalf("合并应成功: %v", err)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("产物应存在: %v", err)
	}
	want := append(append([]byte{}, part0...), part1...)
	if !bytes.Equal(got, want) {
		t.Fatalf("产物内容应为两片拼接，实际 %d 字节", len(got))
	}
	for _, p := range []string{clip0, clip1, dest + ".merging", trackManifestPath(dest)} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Errorf("合并成功后应清掉临时件/分片：%s（err=%v）", filepath.Base(p), statErr)
		}
	}
	if _, statErr := os.Stat(unrelated); statErr != nil {
		t.Errorf("无关任务的分片不能被清理（只清本次分片列表）：%v", statErr)
	}
}

// TestFinalizeMultiThreadRejectsShortMerge：合并产物长度与权威总长不符（分片被截断/写坏）时，
// 必须删掉 .merging、保留分片（下次可续传），且**不得**覆盖既有产物。
//
// 变异验证：去掉 finalizeMultiThread 的 expectedSize 长度核对 → 1024 字节短产物会被直接 rename，
// 本用例的报错与「既有产物保持 OLD-PRODUCT」两条断言同时变红。
func TestFinalizeMultiThreadRejectsShortMerge(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "video.mp4")
	clip0 := filepath.Join(dir, "00000_video.vclip")
	clip1 := filepath.Join(dir, "00001_video.vclip")
	if err := os.WriteFile(clip0, bytes.Repeat([]byte{0x01}, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip1, bytes.Repeat([]byte{0x02}, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("OLD-PRODUCT"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := finalizeMultiThread(context.Background(), dest, []string{clip0, clip1}, 2048)
	if err == nil {
		t.Fatal("合并产物比权威总长短时必须报错，不能把截断产物当成品交付")
	}
	if !strings.Contains(err.Error(), "分片合并产物长度") || !strings.Contains(err.Error(), "2048") {
		t.Fatalf("错误信息应指出合并长度与权威总长不符，实际 %q", err.Error())
	}
	if _, statErr := os.Stat(dest + ".merging"); !os.IsNotExist(statErr) {
		t.Errorf("合并失败必须删除 .merging（err=%v）", statErr)
	}
	if got, readErr := os.ReadFile(dest); readErr != nil || string(got) != "OLD-PRODUCT" {
		t.Errorf("合并失败不得覆盖既有产物：content=%q err=%v", got, readErr)
	}
	for _, p := range []string{clip0, clip1} {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Errorf("合并失败应保留分片供下次续传：%s（%v）", filepath.Base(p), statErr)
		}
	}
}

// TestIsSizeArtifactFailure：只有「尺寸错位的次生失败」（416 越界 / 5xx / 网络传输）才允许按权威
// 总长重切分；取消、Range 不支持、资源已换、412/403 等确定性错误必须原样抛出。
func TestIsSizeArtifactFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"416 越界", newHTTPStatusError(http.StatusRequestedRangeNotSatisfiable, "range"), true},
		{"500 服务端故障", newHTTPStatusError(http.StatusInternalServerError, "range"), true},
		{"403 确定性拒绝", newHTTPStatusError(http.StatusForbidden, "range"), false},
		{"412 风控", newHTTPStatusError(http.StatusPreconditionFailed, "range"), false},
		{"网络传输错误", &url.Error{Op: "Get", URL: "https://example.com/x", Err: errors.New("connection reset by peer")}, true},
		{"意外 EOF", io.ErrUnexpectedEOF, true},
		{"用户取消", context.Canceled, false},
		{"Range 不支持（回退单线程）", ErrRangeNotSupported, false},
		{"远端资源已换", errRemoteResourceChanged, false},
		{"本地 IO 错误", os.ErrNotExist, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isSizeArtifactFailure(c.err); got != c.want {
				t.Fatalf("isSizeArtifactFailure(%v) = %v，期望 %v", c.err, got, c.want)
			}
		})
	}
}

// TestMultiThreadRepairsSizeMismatchViaAuthoritativeTotal：HEAD 探测偏小（声明 2MiB）而分片
// Content-Range 尾段声明权威总长 3MiB 时，必须按 3MiB 重新切分一次并下满整条轨道（上游 v1.7.12
// Q8 的同款场景）。第一次的 2 个分片只用来发现权威总长，第二次按 3 个分片下满，产物字节必须与
// 服务端载荷逐字节一致。
//
// 变异验证：去掉 multiThreadDownload 的重切分分支（把 remoteSizeMismatchError 当致命错）→ 本用例
// 变红（下载失败、无产物）。
func TestMultiThreadRepairsSizeMismatchViaAuthoritativeTotal(t *testing.T) {
	payload := make([]byte, 3<<20)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	real := int64(len(payload))
	claimed := int64(2) << 20

	var rangesMu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// 偏小的探测值：真实资源 3MiB，HEAD 只说 2MiB（CDN 占位/缓存长度）。
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.FormatInt(claimed, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		rangesMu.Lock()
		ranges = append(ranges, rng)
		rangesMu.Unlock()
		from, to := parseClosedRange(t, rng)
		if from >= real {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end := to
		if end >= real {
			end = real - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, end, real))
		w.Header().Set("Content-Length", strconv.FormatInt(end-from+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[from : end+1])
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.mp4")
	cfg := DownloadConfig{Client: newTestClient(), MultiThread: true, SegmentSizeMB: 1, RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/v.mp4", dest, cfg); err != nil {
		t.Fatalf("按权威总长重切分后应下载成功: %v", err)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("产物应存在: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("产物必须与服务端载荷逐字节一致（期望 %d 字节，实际 %d 字节）", len(payload), len(got))
	}

	rangesMu.Lock()
	defer rangesMu.Unlock()
	if len(ranges) != 5 {
		t.Fatalf("应为「首次 2 片 + 重切分后 3 片」共 5 次分片请求，实际 %d：%v", len(ranges), ranges)
	}
	first := append([]string{}, ranges[:2]...)
	sort.Strings(first)
	if want := []string{"bytes=0-1048575", "bytes=1048576-2097151"}; !equalStrings(first, want) {
		t.Fatalf("首次请求应按 HEAD 的偏小总长切成 2 片，实际 %v", first)
	}
	second := append([]string{}, ranges[2:]...)
	sort.Strings(second)
	if want := []string{"bytes=0-1048575", "bytes=1048576-2097151", "bytes=2097152-3145727"}; !equalStrings(second, want) {
		t.Fatalf("重切分后应按权威总长 3MiB 切成 3 片，实际 %v", second)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// parseClosedRange 解析分片请求头 bytes=from-to（闭区间）。
func parseClosedRange(t *testing.T, h string) (int64, int64) {
	t.Helper()
	parts := strings.SplitN(strings.TrimPrefix(h, "bytes="), "-", 2)
	if len(parts) != 2 {
		t.Fatalf("无法解析分片 Range 头: %q", h)
	}
	from, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		t.Fatalf("无法解析 Range 起点 %q: %v", h, err)
	}
	to, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		t.Fatalf("无法解析 Range 终点 %q: %v", h, err)
	}
	return from, to
}
