package download

import (
	"bytes"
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
	"time"
)

// F4 多候选顺序回退：主地址之后的候选（替换前的原地址、playurl 的 backup_url）按序尝试，
// 首个 404、连接失败或 5xx 就换下一个（5xx 见上游 v1.7.12 Q4：镜像临时故障换回原地址可恢复）；
// 换地址消耗的是同一条轨道级重试阶梯，不额外叠加请求。

// recordedServer 起一个假 CDN：记录 GET 顺序，按需回 404 或正常内容。
func recordedServer(t *testing.T, name string, notFound bool, body []byte, order *[]string, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// 探测（t35 起三段回退：HEAD → Range GET → 普通 GET）必须在 HEAD 一步成功，
			// 否则探测自己的 GET 会混进顺序断言（实测变成 [primary primary primary …]）。
			// 探测回退本身由 probe_three_step_test.go 钉住，本文件只钉候选链顺序。
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			*order = append(*order, name)
			mu.Unlock()
		}
		if notFound {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func getOrder(order *[]string, mu *sync.Mutex) []string {
	mu.Lock()
	defer mu.Unlock()
	out := make([]string, len(*order))
	copy(out, *order)
	return out
}

// TestDownloadWalksCandidateChainOn404 三个候选依次 404，最后一个可用：必须按序走完整条链。
//
// 变异验证：把 FallbackURLs 只留第一个（退回「单次回退」语义），本用例变红（下载失败）。
func TestDownloadWalksCandidateChainOn404(t *testing.T) {
	body := []byte("0123456789abcdef")
	var order []string
	var mu sync.Mutex
	primary := recordedServer(t, "primary", true, body, &order, &mu)
	mirror2 := recordedServer(t, "mirror2", true, body, &order, &mu)
	origin := recordedServer(t, "origin", false, body, &order, &mu)

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{
		Client: newTestClient(), RetryCount: 3, RetryDelayMs: 1,
		FallbackURLs: []string{mirror2.URL + "/a.m4s", origin.URL + "/a.m4s"},
	}
	if err := DownloadFile(context.Background(), primary.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("候选链上第三个地址可用时必须成功: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("产物不符（err=%v, %d 字节）", err, len(got))
	}
	if got := getOrder(&order, &mu); len(got) != 3 || got[0] != "primary" || got[1] != "mirror2" || got[2] != "origin" {
		t.Errorf("GET 顺序 = %v，期望按候选链顺序 [primary mirror2 origin]", got)
	}
}

// TestCandidateChainLongerThanRetryCountStillTriesEachCandidate：候选数超过 --retry-count 时
// 尝试次数取 max(retry-count, 候选数)，保证每个候选至少出场一次（默认梯度的"不多试"语义
// 只在没有候选时成立）。
//
// 变异验证：尝试次数退回 cfg.retryCount()，本用例变红（第三个候选永远到不了）。
func TestCandidateChainLongerThanRetryCountStillTriesEachCandidate(t *testing.T) {
	body := []byte("candidate-chain")
	var order []string
	var mu sync.Mutex
	primary := recordedServer(t, "primary", true, body, &order, &mu)
	mirror2 := recordedServer(t, "mirror2", true, body, &order, &mu)
	origin := recordedServer(t, "origin", false, body, &order, &mu)

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{
		Client: newTestClient(), RetryCount: 2, RetryDelayMs: 1,
		FallbackURLs: []string{mirror2.URL + "/a.m4s", origin.URL + "/a.m4s"},
	}
	if err := DownloadFile(context.Background(), primary.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("retryCount=2 但候选有 3 个时仍应把每个候选试一遍: %v", err)
	}
	if got := getOrder(&order, &mu); len(got) != 3 || got[2] != "origin" {
		t.Errorf("GET 顺序 = %v，期望第三个候选也出场", got)
	}
}

// TestDownloadAdvancesCandidateOnConnectionFailure：主地址连接被拒（不是 404）同样要换下一个
// 候选——镜像整体不可达时，在原地重试 retryCount 次没有任何意义。
//
// 变异验证：candidateAdvanceable 只认 404，本用例变红（连接失败后不再换地址）。
func TestDownloadAdvancesCandidateOnConnectionFailure(t *testing.T) {
	body := []byte("reached-origin")
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL + "/a.m4s"
	dead.Close() // 端口随即无人监听：连接被拒

	var order []string
	var mu sync.Mutex
	origin := recordedServer(t, "origin", false, body, &order, &mu)

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{
		Client: newTestClient(), RetryCount: 2, RetryDelayMs: 1,
		FallbackURLs: []string{origin.URL + "/a.m4s"},
	}
	if err := DownloadFile(context.Background(), deadURL, dest, cfg); err != nil {
		t.Fatalf("主地址连接失败时应换到可用候选: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("产物不符（err=%v, %d 字节）", err, len(got))
	}
}

// TestDownloadAdvancesCandidateOnServerError：主地址探测正常（HEAD 200），但下载 GET 回 500——
// 镜像临时故障/567 不代表资源不存在，必须像 404 一样换候选（上游 v1.7.12 Q4 实测：镜像 567
// 换回原地址可恢复）。没有候选时仍原地阶梯退避（见 retry_policy_test 的「5xx 无候选」行）。
//
// 变异验证：planTrackRetry 的 5xx 分支去掉 candidates>1 换候选条件 → 本用例变红（主地址重试
// 耗尽后失败，备用候选从未被访问）。
func TestDownloadAdvancesCandidateOnServerError(t *testing.T) {
	body := []byte("reached-spare")
	var order []string
	var mu sync.Mutex
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			// 探测必须在 HEAD 一步成功，否则探测自己的 GET 会先失败、走不到候选链。
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		order = append(order, "primary")
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()
	spare := recordedServer(t, "spare", false, body, &order, &mu)

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{
		Client: newTestClient(), RetryCount: 2, RetryDelayMs: 1,
		FallbackURLs: []string{spare.URL + "/a.m4s"},
	}
	var err error
	out := captureStdout(t, func() {
		err = DownloadFile(context.Background(), primary.URL+"/a.m4s", dest, cfg)
	})
	if err != nil {
		t.Fatalf("主地址 5xx 时应换到可用候选: %v", err)
	}
	got, readErr := os.ReadFile(dest)
	if readErr != nil || !bytes.Equal(got, body) {
		t.Fatalf("产物不符（err=%v, %d 字节）", readErr, len(got))
	}
	if gotOrder := getOrder(&order, &mu); len(gotOrder) != 2 || gotOrder[0] != "primary" || gotOrder[1] != "spare" {
		t.Errorf("GET 顺序 = %v，期望 [primary spare]", gotOrder)
	}
	// qa t47 F2-1：换候选日志必须命名服务器错误，而不是笼统的「连接失败」。
	if !strings.Contains(out, "目标返回 500（服务器错误") {
		t.Errorf("5xx 换候选日志没有命名服务器错误，实际输出:\n%s", out)
	}
	if strings.Contains(out, "连接失败（download failed: HTTP 500") {
		t.Errorf("5xx 换候选日志仍打成连接失败，实际输出:\n%s", out)
	}
}

// TestCandidateSwitchReasonText 钉住换候选的三类用户可见原因：404 文案不变、5xx 命名服务器
// 错误、其余（网络/传输）仍是连接失败。
//
// 变异验证：去掉 candidateSwitchReason 的 5xx 分支，5xx 两行变红（回落到「连接失败」）。
func TestCandidateSwitchReasonText(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
		not  string
	}{
		{
			name: "404 文案不变",
			err:  &httpStatusError{code: http.StatusNotFound, msg: "download failed: HTTP 404"},
			want: "目标返回 404（镜像可能未覆盖该对象）",
		},
		{
			name: "500 命名服务器错误",
			err:  &httpStatusError{code: http.StatusInternalServerError, msg: "download failed: HTTP 500"},
			want: "目标返回 500（服务器错误，镜像/源站临时故障）",
			not:  "连接失败",
		},
		{
			name: "503 命名服务器错误",
			err:  &httpStatusError{code: http.StatusServiceUnavailable, msg: "download failed: HTTP 503"},
			want: "目标返回 503（服务器错误，镜像/源站临时故障）",
			not:  "连接失败",
		},
		{
			name: "网络错误仍报连接失败",
			err:  fmt.Errorf("dial tcp 127.0.0.1:1: connect: connection refused"),
			want: "连接失败（dial tcp 127.0.0.1:1: connect: connection refused）",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := candidateSwitchReason(c.err)
			if got != c.want {
				t.Fatalf("candidateSwitchReason = %q，期望 %q", got, c.want)
			}
			if c.not != "" && strings.Contains(got, c.not) {
				t.Errorf("换候选原因不该出现 %q：%q", c.not, got)
			}
		})
	}
}

// TestMultiThreadWalksCandidateChainPerClip：多线程路径的每个分片独立走候选链（镜像 HEAD 正常
// 所以走了多线程，但 Range 请求恒 404）。
//
// 变异验证：去掉 downloadRange 里的 advanceCandidate 分支，本用例变红。
func TestMultiThreadWalksCandidateChainPerClip(t *testing.T) {
	body := fallbackBody()

	mirror1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mirror1.Close()

	mirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mirror2.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(body))
	}))
	defer origin.Close()

	dest := filepath.Join(t.TempDir(), "out.bin")
	cfg := DownloadConfig{
		Client: newTestClient(), MultiThread: true, SegmentSizeMB: 1, RetryCount: 3, RetryDelayMs: 1,
		FallbackURLs: []string{mirror2.URL + "/a.m4s", origin.URL + "/a.m4s"},
	}
	if err := DownloadFile(context.Background(), mirror1.URL+"/a.m4s", dest, cfg); err != nil {
		t.Fatalf("分片应沿候选链回退到可用地址: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("产物不符（err=%v, %d 字节，期望 %d）", err, len(got), len(body))
	}
}
