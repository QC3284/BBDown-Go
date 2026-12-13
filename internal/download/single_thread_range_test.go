package download

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// 3.2.0 B（upstream v1.7.12 Q2/Q3）：单线程首请求用闭区间 Range、闭区间缺总长时降级为开放
// 区间、206 起始偏移必须与请求偏移一致。
//
// 背景：海外源 upos-hz-mirrorakam.akamaized.net 只接受闭区间 Range（bytes=N-M），开放区间
// bytes=N- 直接 403；HEAD 的 Content-Length 又可能来自 CDN 缓存/占位，只有 206 的
// Content-Range 尾段是权威总长。两者的共同前提是：收到 206 时必须核对 Content-Range 的起始
// 偏移——旧实现静默把偏移归零继续写，服务器若按错位语义返回恰好等长的响应体，产物会被假成功。

// TestSingleThreadFirstRequestUsesClosedRange：总长已知时首请求必须是 bytes=0-(total-1)。
// 服务器只接受闭区间（其他形态一律 403，模拟 akamaized.net）。
//
// 变异验证：把闭区间换回开放区间/不发 Range（3.2.0 之前的形态），本用例变红（403 → 下载失败）。
func TestSingleThreadFirstRequestUsesClosedRange(t *testing.T) {
	const total = 1000
	body := make([]byte, total)
	wantRange := fmt.Sprintf("bytes=0-%d", total-1)

	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(total))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if rng != wantRange {
			// 只接受完整闭区间（akamaized.net 行为）：开放区间 / 无 Range 一律 403。
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", total-1, total))
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "v.m4s")
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/v.m4s", dest, cfg); err != nil {
		t.Fatalf("闭区间首请求应当成功: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || len(got) != total {
		t.Fatalf("产物大小 = %d (err=%v)，期望 %d", len(got), err, total)
	}
	mu.Lock()
	got := append([]string(nil), ranges...)
	mu.Unlock()
	if len(got) == 0 || got[0] != wantRange {
		t.Errorf("首请求 Range = %v，期望闭区间 %q", got, wantRange)
	}
}

// TestSingleThreadMissingRangeTotalFallsBackToOpenRangeOnce：闭区间 206 只给 bytes 0-999/*
// （没有总长）时无法确认资源边界，必须改用开放区间 bytes=0- 重来一次，且不消耗 --retry-count。
//
// 变异验证：去掉 errMissingClosedRangeTotal 的降级（继续发闭区间），本用例变红（416 → 失败）。
func TestSingleThreadMissingRangeTotalFallsBackToOpenRangeOnce(t *testing.T) {
	const total = 1000
	body := make([]byte, total)

	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(total))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		n := len(ranges)
		mu.Unlock()
		if n == 1 {
			// 第一段：闭区间响应不声明总长。
			if rng != fmt.Sprintf("bytes=0-%d", total-1) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", total-1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
			return
		}
		// 第二段：必须降级为开放区间。
		if rng != "bytes=0-" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", total-1, total))
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "v.m4s")
	// RetryCount 1：降级不消耗 --retry-count，才可能在同一轮里完成两次请求。
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/v.m4s", dest, cfg); err != nil {
		t.Fatalf("闭区间缺总长后降级开放区间应当成功（降级不消耗 --retry-count）: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), ranges...)
	mu.Unlock()
	want := []string{fmt.Sprintf("bytes=0-%d", total-1), "bytes=0-"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Range 序列 = %v，期望 %v（闭区间 → 缺总长降级开放区间）", got, want)
	}
}

// TestSingleThreadRejectsMisalignedContentRangeStart：206 的 Content-Range 起始偏移不是我们请求
// 的偏移（这里请求 0、服务器回 bytes 400-999/1000 且响应体恰好 1000 字节）时，必须丢弃本地内容
// 并按可重试错误处理。旧实现只在 offset>0 时核对：offset=0 时照单全收，1000 字节恰好等于
// 探测总长，长度检查通过 → 错位内容被假成功交付。
//
// 变异验证：去掉 rangeStart(contentRange) != offset 的校验（恢复旧静默接受），本用例变红
// （下载判成功、错位内容落盘）。
func TestSingleThreadRejectsMisalignedContentRangeStart(t *testing.T) {
	const total = 1000

	var gets int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(total))
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		gets++
		mu.Unlock()
		// 无论请求什么偏移，都回 bytes 400-999/1000，且响应体恰好 1000 字节：
		// 旧行为会把它写到偏移 0，长度检查恰好通过。
		w.Header().Set("Content-Range", "bytes 400-999/1000")
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, total))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 2, RetryDelayMs: 1}
	dlErr := DownloadFile(context.Background(), srv.URL+"/v.m4s", dest, cfg)
	if dlErr == nil {
		t.Fatal("Content-Range 起始偏移与请求不符时必须报错，不能把错位内容当成完整产物交付")
	}
	if !strings.Contains(dlErr.Error(), "Content-Range 起始偏移") {
		t.Errorf("错误信息应指出起始偏移不符，实际 %q", dlErr.Error())
	}
	mu.Lock()
	n := gets
	mu.Unlock()
	if n < 2 {
		t.Errorf("偏移错位应作为可重试错误重试（请求次数 = %d，期望至少 2）", n)
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Error("偏移错位的下载不得落成最终产物")
	}
	if size := fileSizeOrZero(dest + ".tmp"); size != 0 {
		t.Errorf("错位响应之后本地前缀必须被丢弃，.tmp 实际 %d 字节", size)
	}
}
