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
	"strconv"
	"strings"
	"sync"
	"testing"
)

// ---- 3.2.0 C：分片续传 + 轨道清单 + If-Range（上游 v1.7.12 Q5/Q6，D-8 命名） ----
//
// 判据全部落在可观测的事实上：请求的 Range/If-Range 头（服务端记录）、磁盘上的分片/清单/
// 产物字节。计时没有固定 sleep；服务端即时响应。

const (
	clipResumeTotal     = int64(2) << 20 // 2MiB：配 SegmentSizeMB=1 → 2 个分片（同时越过 1MiB 多线程门槛）
	clipResumeSegmentMB = 1
)

func clipResumePayload() []byte {
	p := make([]byte, clipResumeTotal)
	for i := range p {
		p[i] = byte(i % 251)
	}
	return p
}

func clipResumeSegmentBytes() int64 { return int64(clipResumeSegmentMB) << 20 }

func clipResumeConfig() DownloadConfig {
	return DownloadConfig{Client: newTestClient(), MultiThread: true, SegmentSizeMB: clipResumeSegmentMB, RetryCount: 1, RetryDelayMs: 1}
}

func clipResumeManifest(url string, total, segmentSize int64, etag string) resumeManifest {
	return resumeManifest{Identity: stableResourceIdentity(url), URL: url, Size: total, ETag: etag, SegmentSize: segmentSize}
}

func writeClipResumeManifest(t *testing.T, dest string, m resumeManifest) {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trackManifestPath(dest), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// clipResumeServer 是分片续传用例的假 CDN：HEAD 提供总长/Accept-Ranges/强 ETag，GET 按闭区间
// Range 回 206，并记录每个请求的 Range 与 If-Range 供断言。respond 可让用例改写单个响应
// （模拟对象变化、忽略续传等），返回 true 表示已自行写完响应。
type clipResumeServer struct {
	t       *testing.T
	payload []byte
	etag    string

	mu       sync.Mutex
	ranges   []string
	ifRanges []string

	respond func(w http.ResponseWriter, r *http.Request, start, end int64) bool
}

func newClipResumeServer(t *testing.T, payload []byte) (*clipResumeServer, *httptest.Server) {
	t.Helper()
	s := &clipResumeServer{t: t, payload: payload, etag: `"v1"`}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *clipResumeServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(s.payload)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", s.etag)
		w.WriteHeader(http.StatusOK)
		return
	}
	rng := r.Header.Get("Range")
	s.mu.Lock()
	s.ranges = append(s.ranges, rng)
	s.ifRanges = append(s.ifRanges, r.Header.Get("If-Range"))
	s.mu.Unlock()
	start, end, ok := parseClipResumeRange(rng)
	if !ok {
		s.t.Errorf("分片请求必须带闭区间 Range，实际 %q", rng)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.respond != nil && s.respond(w, r, start, end) {
		return
	}
	s.writePartial(w, start, end)
}

func (s *clipResumeServer) writePartial(w http.ResponseWriter, start, end int64) {
	if start < 0 || end < start || end >= int64(len(s.payload)) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.payload)))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.Header().Set("ETag", s.etag)
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(s.payload[start : end+1])
}

func (s *clipResumeServer) snapshot() (ranges, ifRanges []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ranges...), append([]string(nil), s.ifRanges...)
}

// parseClipResumeRange 解析闭区间 Range（"bytes=N-M"）；分片路径只会发闭区间。
func parseClipResumeRange(rng string) (start, end int64, ok bool) {
	body := strings.TrimPrefix(rng, "bytes=")
	parts := strings.SplitN(body, "-", 2)
	if len(parts) != 2 || parts[1] == "" {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	end, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return start, end, true
}

func rangeStarts(ranges []string) []int64 {
	starts := make([]int64, 0, len(ranges))
	for _, rng := range ranges {
		if start, _, ok := parseClipResumeRange(rng); ok {
			starts = append(starts, start)
		}
	}
	return starts
}

func containsInt64(values []int64, want int64) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// TestMultiThreadWritesTrackManifestBeforeRequest 钉住「清单在下第一片之前写入」与「每个分片
// 请求都带 If-Range」：服务端在每个分片请求到达时读清单文件，必须能读到本次的身份/总长/
// 分片布局/校验器；请求全成功时产物必须等于原内容。
//
// 变异验证：把 writeTrackManifest 调用删掉（或挪到下载之后）→ 本用例红（服务端读不到清单）；
// 去掉 request 上的 If-Range 设置 → ifRanges 断言红。
func TestMultiThreadWritesTrackManifestBeforeRequest(t *testing.T) {
	payload := clipResumePayload()
	s, srv := newClipResumeServer(t, payload)
	dest := filepath.Join(t.TempDir(), "v.mp4")
	url := srv.URL + "/v.mp4"

	var mu sync.Mutex
	var seen []resumeManifest
	s.respond = func(w http.ResponseWriter, r *http.Request, start, end int64) bool {
		if m, ok := readTrackManifest(trackManifestPath(dest)); ok {
			mu.Lock()
			seen = append(seen, m)
			mu.Unlock()
		} else {
			s.t.Errorf("分片请求到达时轨道清单尚未写入：%s", trackManifestPath(dest))
		}
		return false // 继续按 206 分片响应
	}

	if err := DownloadFile(context.Background(), url, dest, clipResumeConfig()); err != nil {
		t.Fatalf("多线程下载应当成功: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("产物不存在: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Error("产物内容与远端不一致（分片续传/合并破坏了内容）")
	}

	mu.Lock()
	manifests := append([]resumeManifest(nil), seen...)
	mu.Unlock()
	ranges, ifRanges := s.snapshot()
	if len(manifests) != len(ranges) || len(ranges) != 2 {
		t.Fatalf("每个分片请求都应读到清单：请求 %d 次、读到清单 %d 次", len(ranges), len(manifests))
	}
	for i, m := range manifests {
		if m.Identity != stableResourceIdentity(url) || m.Size != clipResumeTotal ||
			m.SegmentSize != clipResumeSegmentBytes() || m.ETag != s.etag {
			t.Errorf("第 %d 个请求读到的轨道清单不对: %+v", i, m)
		}
	}
	for i, got := range ifRanges {
		if got != s.etag {
			t.Errorf("第 %d 个分片请求的 If-Range = %q, want %q", i, got, s.etag)
		}
	}
}

// TestMultiThreadSkipsCompleteShard 钉住「已完整分片跳过并计入进度」：预置第二片已完整且
// 轨道清单与本次规划一致，则服务端不该再收到该片的 Range 请求；产物仍必须完整。
//
// 变异验证：去掉 downloadRange 里的「长度 == rangeLen → 直接返回」短路 → 本用例红（多一次请求）。
func TestMultiThreadSkipsCompleteShard(t *testing.T) {
	payload := clipResumePayload()
	s, srv := newClipResumeServer(t, payload)
	dest := filepath.Join(t.TempDir(), "v.mp4")
	url := srv.URL + "/v.mp4"
	seg := clipResumeSegmentBytes()

	if err := os.WriteFile(clipPath(dest, 1), payload[seg:], 0o644); err != nil {
		t.Fatal(err)
	}
	writeClipResumeManifest(t, dest, clipResumeManifest(url, clipResumeTotal, seg, s.etag))

	if err := DownloadFile(context.Background(), url, dest, clipResumeConfig()); err != nil {
		t.Fatalf("已完整的分片应被复用、其余分片照常下载: %v", err)
	}
	ranges, _ := s.snapshot()
	starts := rangeStarts(ranges)
	if containsInt64(starts, seg) {
		t.Errorf("第二片已完整，不该再发请求：ranges = %v", ranges)
	}
	if !containsInt64(starts, 0) {
		t.Errorf("第一片缺失时必须下载：ranges = %v", ranges)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Errorf("产物内容不对（err=%v）", err)
	}
}

// TestMultiThreadDiscardsShardsOnTrackMismatch 钉住轨道清单校验：身份或分片布局任一不符，
// 既有分片一律不可信——整轨清空后按本次规划重下。预置分片长度都"对"但内容是垃圾字节，
// 若被复用，产物就会等于垃圾（而不是远端内容）。
//
// 变异验证：从 trackManifestMatches 里删掉 segmentSize 比较 → 「布局不一致」子用例红
// （垃圾分片被当成完整分片合并进产物）；删掉 manifestMatchesProbe 调用 → 「身份不一致」子用例红。
func TestMultiThreadDiscardsShardsOnTrackMismatch(t *testing.T) {
	payload := clipResumePayload()
	seg := clipResumeSegmentBytes()
	junk := bytes.Repeat([]byte("Z"), int(seg))

	cases := []struct {
		name     string
		manifest func(url string, etag string) resumeManifest
	}{
		{
			"布局不一致",
			func(url, etag string) resumeManifest {
				m := clipResumeManifest(url, clipResumeTotal, seg, etag)
				m.SegmentSize = 512 << 10 // 旧 --thread-segment-size 的布局
				return m
			},
		},
		{
			"资源身份不一致",
			func(url, etag string) resumeManifest {
				m := clipResumeManifest(url, clipResumeTotal, seg, etag)
				m.Identity = "https://upos.example.invalid/another-track.mp4"
				return m
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, srv := newClipResumeServer(t, payload)
			dest := filepath.Join(t.TempDir(), "v.mp4")
			url := srv.URL + "/v.mp4"
			for i := 0; i < 2; i++ {
				if err := os.WriteFile(clipPath(dest, i), junk, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeClipResumeManifest(t, dest, c.manifest(url, s.etag))

			if err := DownloadFile(context.Background(), url, dest, clipResumeConfig()); err != nil {
				t.Fatalf("清单不符时应清空分片后完整重下: %v", err)
			}
			ranges, _ := s.snapshot()
			if !containsInt64(rangeStarts(ranges), 0) || !containsInt64(rangeStarts(ranges), seg) {
				t.Errorf("清单不可信时必须重下全部分片：ranges = %v", ranges)
			}
			got, err := os.ReadFile(dest)
			if err != nil || !bytes.Equal(got, payload) {
				t.Error("产物内容不对：不可信分片被复用进了产物")
			}
		})
	}
}

// TestMultiThreadTruncatesOversizedShard 钉住「超长分片清空重下」：旧切分/写坏留下的超长
// 分片若被直接复用，合并出的产物会带上多余尾部。
//
// 变异验证：把 downloadRange 里的「info.Size() > rangeLen → Truncate(0)」删掉 → 本用例红。
func TestMultiThreadTruncatesOversizedShard(t *testing.T) {
	payload := clipResumePayload()
	s, srv := newClipResumeServer(t, payload)
	dest := filepath.Join(t.TempDir(), "v.mp4")
	url := srv.URL + "/v.mp4"
	seg := clipResumeSegmentBytes()

	oversized := bytes.Repeat([]byte("Q"), int(seg)+100)
	if err := os.WriteFile(clipPath(dest, 0), oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	writeClipResumeManifest(t, dest, clipResumeManifest(url, clipResumeTotal, seg, s.etag))

	if err := DownloadFile(context.Background(), url, dest, clipResumeConfig()); err != nil {
		t.Fatalf("超长分片应被清空重下: %v", err)
	}
	if !containsInt64(rangeStarts(mustRanges(t, s)), 0) {
		t.Error("超长分片必须被清空并重下（应收到从 0 开始的分片请求）")
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Errorf("产物内容不对（err=%v）", err)
	}
}

// TestMultiThreadResumesPartialShard 钉住「部分分片从已落盘长度之后续传」：服务端必须收到
// 起点 = clip.from + 本地已有字节数 的闭区间请求（否则会 403），产物仍完整。
//
// 变异验证：把 downloadRange 的续传起点改回 clip.from（忽略本地长度）→ 本用例红（服务端 403）。
func TestMultiThreadResumesPartialShard(t *testing.T) {
	payload := clipResumePayload()
	s, srv := newClipResumeServer(t, payload)
	dest := filepath.Join(t.TempDir(), "v.mp4")
	url := srv.URL + "/v.mp4"
	seg := clipResumeSegmentBytes()
	half := seg / 2

	if err := os.WriteFile(clipPath(dest, 1), payload[seg:seg+half], 0o644); err != nil {
		t.Fatal(err)
	}
	writeClipResumeManifest(t, dest, clipResumeManifest(url, clipResumeTotal, seg, s.etag))

	s.respond = func(w http.ResponseWriter, r *http.Request, start, end int64) bool {
		if start == seg {
			// 分片 1 已有前半段：续传必须从 seg+half 起，不能从头再要一遍。
			s.t.Errorf("部分分片应续传：收到从头开始的请求 %q", r.Header.Get("Range"))
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}

	if err := DownloadFile(context.Background(), url, dest, clipResumeConfig()); err != nil {
		t.Fatalf("部分分片应续传而不是重下: %v", err)
	}
	if !containsInt64(rangeStarts(mustRanges(t, s)), seg+half) {
		t.Errorf("续传请求应从 %d 开始：ranges = %v", seg+half, mustRanges(t, s))
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Errorf("续传产物内容不对（err=%v）", err)
	}
}

// TestMultiThreadResourceChangedOnIfRange 钉住 Q5：分片请求带 If-Range 却收到 200 —— 远端
// 对象已变化，分片模式不能把完整响应当单片；整轨分片与轨道清单一律清空，按可重试错返回。
//
// 变异验证：去掉分片请求上的 If-Range 头 → ifRanges 断言红；把 200 分支改回 ErrRangeNotSupported
// → 分片/清单残留断言红。
func TestMultiThreadResourceChangedOnIfRange(t *testing.T) {
	payload := clipResumePayload()
	s, srv := newClipResumeServer(t, payload)
	dest := filepath.Join(t.TempDir(), "v.mp4")
	url := srv.URL + "/v.mp4"

	s.respond = func(w http.ResponseWriter, r *http.Request, start, end int64) bool {
		if r.Header.Get("If-Range") == "" {
			s.t.Errorf("分片请求必须带 If-Range: range=%q", r.Header.Get("Range"))
		}
		// 模拟对象已变化：带 If-Range 的请求返回完整 200。
		w.Header().Set("Content-Length", strconv.Itoa(len(s.payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.payload)
		return true
	}

	err := DownloadFile(context.Background(), url, dest, clipResumeConfig())
	if err == nil {
		t.Fatal("If-Range 未命中（200）时必须报错，不能把完整响应当单片合并")
	}
	if !strings.Contains(err.Error(), "If-Range") {
		t.Errorf("错误应说明资源变化/If-Range 未命中，实际 %q", err.Error())
	}
	if _, statErr := os.Stat(trackManifestPath(dest)); !os.IsNotExist(statErr) {
		t.Error("资源变化后轨道清单必须清空（旧分片不再可信）")
	}
	entries, _ := os.ReadDir(filepath.Dir(dest))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".vclip") || strings.HasSuffix(e.Name(), ".manifest.json") {
			t.Errorf("资源变化后不该留下分片/清单：%s", e.Name())
		}
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Error("资源变化时不得落成最终产物")
	}
}

func mustRanges(t *testing.T, s *clipResumeServer) []string {
	t.Helper()
	ranges, _ := s.snapshot()
	return ranges
}
