package download

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// F3 产物校验：落盘字节数必须与「接口声明」一致。可靠来源只有 HTTP 声明（Content-Length /
// Content-Range 的权威总长）与实际写入的字节数：playurl 的 dash 轨道在现行 web 响应里根本没有
// size 字段（真实响应实测），bandwidth × 时长只是估算（实测偏差 0.03%~1.4%），不能拿来做判定。

// TestDownloadDiscardsStaleTmpWhenDeclaredSizeUnknown：HEAD 与带 Range 的探测都被拒绝时声明
// 长度未知，磁盘上上一次中断留下的 .tmp 无从校验。旧代码只在 2xx 分支删 .tmp，206 分支
// （offset 为 0 时同样从 0 写入）不删也不截断：产物 = 本次内容 + 旧尾部，比本次实际写入的
// 字节还长，末尾是上一份资源的残留（--skip-mux 保留原始轨道时它就是交付物）。声明长度未知时
// 本地前缀一律不可信是无条件的，不该依赖"哪个状态码分支顺手删了它"。
//
// 3.2.0 适配：offset 为 0 的请求收到 206 却不带 Content-Range 现在是协议错误（upstream
// v1.7.12 Q3），所以"服务器乱回 206"不再是合法的未知长度场景；改用「三形态全被拒 + 下载请
// 求回 206 且起始偏移正确」构造，206 仍然不带可信总长，仍走原来那条会留旧尾部的分支。
//
// 变异验证：去掉 singleDownload 里 pr.size <= 0 的丢弃分支，本用例变红（产物 4096 字节）。
func TestDownloadDiscardsStaleTmpWhenDeclaredSizeUnknown(t *testing.T) {
	body := []byte("0123456789")
	var plainGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed) // 服务器不支持 HEAD
			return
		}
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusMethodNotAllowed) // 也不支持 Range：三形态全被拒
			return
		}
		if plainGets.Add(1) == 1 {
			w.WriteHeader(http.StatusMethodNotAllowed) // 探测的第三种形态同样被拒
			return
		}
		// 下载请求：长度依旧未知（代码本来就单独处理 206 分支）；不截断就会留旧尾部。
		w.Header().Set("Content-Range", "bytes 0-9/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.bin")
	stale := bytes.Repeat([]byte("X"), 4096)
	if err := os.WriteFile(dest+".tmp", stale, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), srv.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("产物应恰好是本次写入的 %d 字节，实际 %d 字节（陈旧 .tmp 的尾部被留在了产物里）", len(body), len(got))
	}
}

// TestSingleThreadCorrectsConflictingContentRangeTotal：HEAD 声明 1000 字节，续传请求
// bytes=400-999 的 206 却声明权威总长 2000 字节——HEAD 拿到的是缓存/占位长度。3.2.0 起按
// 权威总长修正一次、丢弃本地前缀、从 0 重新闭区间下载，而不是拿错误的长度空转重试
// （upstream v1.7.12 Q2/Q3）。RetryCount 只有 1：修正不消耗 --retry-count 才可能成功。
//
// 变异验证：去掉 206 分支的 RemoteSizeMismatch 修正（退回直接报错），本用例变红。
func TestSingleThreadCorrectsConflictingContentRangeTotal(t *testing.T) {
	const probed = 1000
	const served = 2000
	const offset = 400

	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(probed))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		n := len(ranges)
		mu.Unlock()
		if n == 1 {
			// 第一段：按请求的续传偏移给内容，但声明的权威总长与 HEAD 探测值不同。
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, probed-1, served))
			w.Header().Set("Content-Length", strconv.Itoa(probed-offset))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, probed-offset))
			return
		}
		// 修正后必须从 0 重新闭区间到权威总长-1。
		if rng != fmt.Sprintf("bytes=0-%d", served-1) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", served-1, served))
		w.Header().Set("Content-Length", strconv.Itoa(served))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, served))
	}))
	defer srv.Close()

	url := srv.URL + "/v.m4s?deadline=1&sign=old"
	dest := filepath.Join(t.TempDir(), "out.bin")
	if err := os.WriteFile(dest+".tmp", make([]byte, offset), 0o644); err != nil {
		t.Fatal(err)
	}
	// 续传清单：身份用稳定身份（剥离会刷新的签名参数），长度与探测一致 → .tmp 被信任并续传。
	manifest, err := json.Marshal(resumeManifest{Identity: stableResourceIdentity(url), URL: url, Size: probed})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".tmp.meta", manifest, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1}
	if err := DownloadFile(context.Background(), url, dest, cfg); err != nil {
		t.Fatalf("按权威总长修正一次后应当成功（修正不消耗 --retry-count）: %v", err)
	}
	if info, statErr := os.Stat(dest); statErr != nil || info.Size() != served {
		t.Errorf("产物大小 = %v (err=%v)，期望按权威总长重下的 %d 字节", info, statErr, served)
	}

	mu.Lock()
	got := append([]string(nil), ranges...)
	mu.Unlock()
	want := []string{
		fmt.Sprintf("bytes=%d-%d", offset, probed-1),
		fmt.Sprintf("bytes=0-%d", served-1),
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Range 序列 = %v，期望 %v（先续传，再按权威总长从 0 重下）", got, want)
	}
}

// TestSingleThreadFailsWhenTotalKeepsChanging：修正一次之后权威总长又变——远端声明本身不稳定，
// 必须直接报错，不能无限修正（整轨只修正一次）。
func TestSingleThreadFailsWhenTotalKeepsChanging(t *testing.T) {
	const probed = 1000
	const first = 2000
	const second = 3000

	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(probed))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		n := len(ranges)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", probed-1, first))
			w.Header().Set("Content-Length", strconv.Itoa(probed))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, probed))
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", first-1, second))
		w.Header().Set("Content-Length", strconv.Itoa(first))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, first))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.bin")
	// RetryCount 3：修正之后仍有重试机会，但权威总长继续变化时应当直接失败、不再空转。
	cfg := DownloadConfig{Client: newTestClient(), RetryCount: 3, RetryDelayMs: 1}
	dlErr := DownloadFile(context.Background(), srv.URL+"/v.m4s", dest, cfg)
	if dlErr == nil {
		t.Fatal("权威总长反复变化时必须报错，不能继续修正或把内容当成完整产物交付")
	}
	if !strings.Contains(dlErr.Error(), "两次声明的长度不一致") {
		t.Errorf("错误信息应指出两次声明不一致，实际 %q", dlErr.Error())
	}
	mu.Lock()
	n := len(ranges)
	mu.Unlock()
	if n != 2 {
		t.Errorf("修正只允许一次：期望 2 次请求（探测后的首次 + 修正后一次），实际 %d 次", n)
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Error("总长反复变化的下载不得落成最终产物")
	}
}

// TestMultiThreadFailsWhenAuthoritativeTotalKeepsChanging：分片 206 的 Content-Range 尾段两次
// 声明的权威总长互不相同（先 8MB 再 12MB）——按权威总长重切分只允许一次；第二次仍不一致时
// 必须报错退出，不能无限重下或把另一份资源的前缀拼成产物。
//
// 契约变更（3.2.0 D）：旧实现把「分片总长与探测不一致」直接当致命错（错误文本
// 「分片总长与探测不一致」）；现在先按权威总长重切分一次，第二次仍不一致由整轨层报
// 「两次声明的长度不一致」（与单线程 B 的修正语义对齐，upstream v1.7.12 Q8）。
//
// 变异验证：去掉 multiThreadDownload 的尺寸重切分（把 remoteSizeMismatchError 当致命错）→
// 本用例在「首次 4 片就失败、仅 4 次请求」与「错误文本」两条断言上都会变红。
func TestMultiThreadFailsWhenAuthoritativeTotalKeepsChanging(t *testing.T) {
	const claimed = int64(4) << 20
	var gets int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.FormatInt(claimed, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		n := atomic.AddInt32(&gets, 1)
		parts := strings.SplitN(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-", 2)
		from, _ := strconv.ParseInt(parts[0], 10, 64)
		to, _ := strconv.ParseInt(parts[1], 10, 64)
		authoritative := int64(8) << 20
		if n > 4 {
			// 第一次重切分（按 8MB 切成 8 片）之后，服务端仍把权威总长继续往上改。
			authoritative = int64(12) << 20
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, authoritative))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, to-from+1))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{Client: newTestClient(), MultiThread: true, SegmentSizeMB: 1, RetryCount: 3, RetryDelayMs: 1}
	err := DownloadFile(context.Background(), srv.URL+"/v.mp4", dest, cfg)
	if err == nil {
		t.Fatal("权威总长反复变化时必须报错，不能继续修正或把内容当成完整产物交付")
	}
	if !strings.Contains(err.Error(), "两次声明的长度不一致") {
		t.Errorf("错误信息应指出两次声明不一致，实际 %q", err.Error())
	}
	if got := atomic.LoadInt32(&gets); got != 12 {
		t.Errorf("重切分只允许一次：期望 4+8=12 次分片请求，实际 %d 次", got)
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Error("总长反复变化的下载不得落成最终产物")
	}
}

// TestAria2cVerifiesDeclaredSize：aria2c 只给退出码、自己不核对长度。假 aria2c 写出截断产物
// （或恰好写满）时，下载器必须按服务器声明的长度复核。
//
// 变异验证：去掉 downloadWithAria2c 末尾的长度复核，截断那一半变红（nil）。
func TestAria2cVerifiesDeclaredSize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake aria2c is a POSIX shell script")
	}
	const declared = 8192

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(declared))
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(make([]byte, declared))
	}))
	defer cdn.Close()

	cases := []struct {
		name    string
		script  string
		wantErr bool
	}{
		{"截断的产物", "printf 'truncated' > \"%s\"\n", true},
		{"长度正确的产物", "dd if=/dev/zero of=\"%s\" bs=1024 count=8 2>/dev/null\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "out.bin")
			script := filepath.Join(dir, "aria2c")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+fmt.Sprintf(c.script, dest)), 0o755); err != nil {
				t.Fatal(err)
			}

			cfg := DownloadConfig{Client: newTestClient(), UseAria2c: true, Aria2cPath: script}
			err := DownloadFile(context.Background(), cdn.URL+"/a.m4s", dest, cfg)
			if c.wantErr {
				if err == nil {
					t.Fatal("aria2c 产物长度与服务器声明不符时必须报错")
				}
				if !strings.Contains(err.Error(), "aria2 产物长度") {
					t.Errorf("错误信息应指出产物长度不符，实际 %q", err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("长度一致的产物不该报错: %v", err)
			}
			if info, statErr := os.Stat(dest); statErr != nil || info.Size() != declared {
				t.Errorf("产物大小 = %v (err=%v)，期望 %d", info, statErr, declared)
			}
		})
	}
}
