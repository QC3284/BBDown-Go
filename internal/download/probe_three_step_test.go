package download

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// 上游 v1.7.12 Q1：体积探测从「仅 HEAD、非 2xx 即败」改为三步回退
// HEAD → GET Range: bytes=0-0 → 不带 Range 的 GET（海外源只接受闭区间 Range，
// HEAD 与无 Range 的 GET 直接 403）。本文件按三形态的「被拒/缺长/成功」组合钉住：
// 探测顺序、总长读取规则（206 只认 Content-Range 尾段，不能拿分片的 Content-Length）
// 与校验器透传；另外钉住跳过前的权威复核（上游 v1.7.12 Q7 / D-7）。

type probeForm string

const (
	formHead   probeForm = "HEAD"
	formRanged probeForm = "GET Range: bytes=0-0"
	formPlain  probeForm = "GET"
)

func probeFormOf(r *http.Request) probeForm {
	if r.Method == http.MethodHead {
		return formHead
	}
	if r.Header.Get("Range") == "bytes=0-0" {
		return formRanged
	}
	return formPlain
}

// recordProbeServer 起一个按形态分派的假源，并记录实际请求形态的顺序。
// 未登记的形态一律 403（模拟「该形态被源拒绝」）。
func recordProbeServer(t *testing.T, handlers map[probeForm]http.HandlerFunc) (*httptest.Server, func() []probeForm) {
	t.Helper()
	var mu sync.Mutex
	var seq []probeForm
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		form := probeFormOf(r)
		mu.Lock()
		seq = append(seq, form)
		mu.Unlock()
		if h := handlers[form]; h != nil {
			h(w, r)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []probeForm {
		mu.Lock()
		defer mu.Unlock()
		out := make([]probeForm, len(seq))
		copy(out, seq)
		return out
	}
}

func probeReject(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }

// probeHeadNoLength 模拟「HEAD 可用但不声明长度」的 CDN：探测必须换下一种形态，
// 不能把 0 当成资源总长提前收工。
func probeHeadNoLength(w http.ResponseWriter, _ *http.Request) {
	w.Header()["Content-Length"] = nil
	w.WriteHeader(http.StatusOK)
}

func probeHeadSize(size int64, etag, lastModified string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if lastModified != "" {
			w.Header().Set("Last-Modified", lastModified)
		}
		w.WriteHeader(http.StatusOK)
	}
}

func probeRangedSize(total int64, contentRange, etag string) http.HandlerFunc {
	_ = total
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", contentRange)
		// bytes=0-0 的分片体只有 1 字节：Content-Length 恒为 1，绝不能当资源总长。
		w.Header().Set("Content-Length", "1")
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.WriteHeader(http.StatusPartialContent)
	}
}

func probePlainSize(size int64) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
	}
}

func formsEqual(got, want []probeForm) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestProbeFileThreeStepOrder 钉住三形态回退顺序与「哪种响应的哪个字段算总长」。
//
// 变异验证：把 loop 收成 i < 1（退回仅 HEAD）时，HEAD 被拒/缺长的四行变红。
func TestProbeFileThreeStepOrder(t *testing.T) {
	cases := []struct {
		name        string
		handlers    map[probeForm]http.HandlerFunc
		wantSize    int64
		wantRanges  bool
		wantETag    string
		wantLastMod string
		wantSeq     []probeForm
		wantErr     bool
	}{
		{
			name: "HEAD 一步成功（带校验器）",
			handlers: map[probeForm]http.HandlerFunc{
				formHead: probeHeadSize(100, "abc", "Mon, 01 Jan 2024 00:00:00 GMT"),
			},
			wantSize: 100, wantRanges: false, wantETag: "abc",
			wantLastMod: "Mon, 01 Jan 2024 00:00:00 GMT",
			wantSeq:     []probeForm{formHead},
		},
		{
			name: "HEAD 被拒 → 闭区间 206 成功（总长取 Content-Range 尾段）",
			handlers: map[probeForm]http.HandlerFunc{
				formRanged: probeRangedSize(12345, "bytes 0-0/12345", "W/abc"),
			},
			wantSize: 12345, wantRanges: true, wantETag: "W/abc",
			wantSeq: []probeForm{formHead, formRanged},
		},
		{
			name: "HEAD 缺长 → 闭区间 206 成功",
			handlers: map[probeForm]http.HandlerFunc{
				formHead:   probeHeadNoLength,
				formRanged: probeRangedSize(777, "bytes 0-0/777", ""),
			},
			wantSize: 777, wantRanges: true,
			wantSeq: []probeForm{formHead, formRanged},
		},
		{
			name: "HEAD/闭区间都被拒 → 普通 GET 成功",
			handlers: map[probeForm]http.HandlerFunc{
				formPlain: probePlainSize(888),
			},
			wantSize: 888, wantRanges: false,
			wantSeq: []probeForm{formHead, formRanged, formPlain},
		},
		{
			name: "闭区间 206 但尾段未知 → 普通 GET 成功",
			handlers: map[probeForm]http.HandlerFunc{
				formRanged: probeRangedSize(0, "bytes 0-0/*", ""),
				formPlain:  probePlainSize(999),
			},
			wantSize: 999, wantRanges: false,
			wantSeq: []probeForm{formHead, formRanged, formPlain},
		},
		{
			name:     "三形态全被拒 → 探测失败",
			handlers: map[probeForm]http.HandlerFunc{},
			wantErr:  true,
			wantSeq:  []probeForm{formHead, formRanged, formPlain},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, seqOf := recordProbeServer(t, c.handlers)
			pr, err := probeFile(context.Background(), srv.URL+"/v.m4s", DownloadConfig{Client: newTestClient()})
			if c.wantErr {
				if err == nil {
					t.Fatalf("三形态全败时探测必须报错，实际 size=%d", pr.size)
				}
			} else if err != nil {
				t.Fatalf("探测应成功: %v", err)
			}
			if pr.size != c.wantSize {
				t.Errorf("探测总长 = %d，期望 %d", pr.size, c.wantSize)
			}
			if pr.ranges != c.wantRanges {
				t.Errorf("Range 能力 = %v，期望 %v", pr.ranges, c.wantRanges)
			}
			if pr.etag != c.wantETag {
				t.Errorf("ETag = %q，期望 %q", pr.etag, c.wantETag)
			}
			if pr.lastModified != c.wantLastMod {
				t.Errorf("Last-Modified = %q，期望 %q", pr.lastModified, c.wantLastMod)
			}
			if seq := seqOf(); !formsEqual(seq, c.wantSeq) {
				t.Errorf("探测形态顺序 = %v，期望 %v", seq, c.wantSeq)
			}
		})
	}
}

// TestProbeAuthoritativeSize 钉住跳过前复核的总长规则：206 只认 Content-Range 尾段，
// 200 才用 Content-Length，其余一律「无法确认」（返回 0，调用方不得删文件）。
func TestProbeAuthoritativeSize(t *testing.T) {
	cases := []struct {
		name     string
		handler  http.HandlerFunc
		wantSize int64
	}{
		{"206 有尾段", probeRangedSize(500, "bytes 0-0/500", ""), 500},
		{"206 尾段未知", probeRangedSize(0, "bytes 0-0/*", ""), 0},
		{"200 忽略 Range", probePlainSize(500), 500},
		{"416 被拒", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusRequestedRangeNotSatisfiable) }, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			t.Cleanup(srv.Close)
			got, err := probeAuthoritativeSize(context.Background(), srv.URL+"/v.m4s", DownloadConfig{Client: newTestClient()})
			if err != nil {
				t.Fatalf("复核不应返回错误: %v", err)
			}
			if got != c.wantSize {
				t.Errorf("权威总长 = %d，期望 %d", got, c.wantSize)
			}
		})
	}
}

// TestDownloadFileSkipBranchAuthoritativeRecheck 钉住上游 v1.7.12 Q7（我们的 D-7）：
// 本地文件长度等于探测 size 时，跳过前用 GET bytes=0-0 复核权威总长。
//   - 权威总长一致/未知 → 纯长度跳过，既有文件绝不删除；
//   - 权威总长已知且不符 → 删除陈旧产物与续传清单，按权威总长重下。
//
// 变异验证：authoritativeSizeProbeTimeout 置 0 时，复核总是「无法确认」，
// 「不符 → 重下」这一行变红（会错误地跳过陈旧文件）。
func TestDownloadFileSkipBranchAuthoritativeRecheck(t *testing.T) {
	body := []byte("0123456789ABCDEFGHIJ") // 20 字节
	existing := []byte("legacybyte")       // 10 字节：与 HEAD 探测值相同
	cases := []struct {
		name          string
		authoritative http.HandlerFunc
		existing      []byte
		wantSkip      bool
		wantContent   []byte
	}{
		{
			name:          "权威总长一致 → 纯长度跳过",
			authoritative: probeRangedSize(10, "bytes 0-0/10", ""),
			existing:      existing, wantSkip: true, wantContent: existing,
		},
		{
			name:          "权威总长未知 → 退回纯长度跳过（不删文件）",
			authoritative: probeRangedSize(0, "bytes 0-0/*", ""),
			existing:      existing, wantSkip: true, wantContent: existing,
		},
		{
			name:          "权威总长不符 → 删除陈旧产物后按权威总长重下",
			authoritative: probeRangedSize(int64(len(body)), "bytes 0-0/20", ""),
			existing:      existing, wantSkip: false, wantContent: body,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, seqOf := recordProbeServer(t, map[probeForm]http.HandlerFunc{
				formHead:   probeHeadSize(int64(len(existing)), "", ""),
				formRanged: c.authoritative,
				formPlain: func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
					_, _ = w.Write(body)
				},
			})
			dest := filepath.Join(t.TempDir(), "out.bin")
			if err := os.WriteFile(dest, c.existing, 0o644); err != nil {
				t.Fatal(err)
			}
			var out string
			out = captureStdout(t, func() {
				if err := DownloadFile(context.Background(), srv.URL+"/v.m4s", dest, DownloadConfig{
					Client: newTestClient(), RetryCount: 1, RetryDelayMs: 1,
				}); err != nil {
					t.Fatalf("下载应成功: %v", err)
				}
			})
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatalf("读产物失败: %v", err)
			}
			if !bytes.Equal(got, c.wantContent) {
				t.Errorf("产物 = %q，期望 %q", got, c.wantContent)
			}
			seq := seqOf()
			hasPlain := false
			for _, f := range seq {
				if f == formPlain {
					hasPlain = true
				}
			}
			if c.wantSkip && hasPlain {
				t.Errorf("权威复核判定可跳过时不应发下载 GET，实际形态 = %v", seq)
			}
			if !c.wantSkip && !hasPlain {
				t.Errorf("权威总长不符时必须重下，实际形态 = %v", seq)
			}
			if c.wantSkip && !strings.Contains(out, "已存在") {
				t.Errorf("跳过分支应打「已存在」日志，实际输出 = %q", out)
			}
		})
	}
}
