package download

import (
	"path/filepath"
	"testing"
)

func TestForceHTTPIfNeeded(t *testing.T) {
	cases := []struct {
		in    string
		force bool
		want  string
	}{
		{"https://upos.example.com/a.mp4", false, "https://upos.example.com/a.mp4"},
		{"https://upos.example.com/a.mp4", true, "http://upos.example.com/a.mp4"},
		{"https://xy.mcdn.bilivideo.cn:4483/a.mp4", true, "https://xy.mcdn.bilivideo.cn:4483/a.mp4"}, // mcdn never downgraded
		{"http://upos.example.com/a.mp4", true, "http://upos.example.com/a.mp4"},
	}
	for _, c := range cases {
		if got := forceHTTPIfNeeded(c.in, c.force); got != c.want {
			t.Errorf("forceHTTPIfNeeded(%q, %v) = %q, want %q", c.in, c.force, got, c.want)
		}
	}
}

func TestRangeStart(t *testing.T) {
	cases := map[string]int64{
		"bytes 100-199/1000": 100,
		"bytes 0-99/1000":    0,
		"":                   -1,
		"bytes -100":         -1,
	}
	for in, want := range cases {
		if got := rangeStart(in); got != want {
			t.Errorf("rangeStart(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestClipPath 钉住 3.2.0 D-8 命名（上游 v1.7.12）：5 位序号 + "_" + stem + 按目标扩展名
// 区分的 .vclip/.aclip。视频 xxx.mp4 与音频 xxx.m4a 的 stem 相同，必须靠扩展名隔离两条轨的
// 分片，否则清理视频残留会误删音频轨可续传的分片。
//
// 变异验证：把 clipExtForTrack 固定成 ".vclip"（或序号改回收 "%03d" + "."），本用例红。
func TestClipPath(t *testing.T) {
	cases := []struct {
		dest string
		idx  int
		name string
	}{
		{"/tmp/video.mp4", 3, "00003_video.vclip"},
		{"/tmp/video.MP4", 0, "00000_video.vclip"}, // 扩展名大小写不敏感
		{"/tmp/video.m4a", 12, "00012_video.aclip"},
		{"/tmp/a.b/c.m4s", 7, "00007_c.aclip"},
	}
	for _, c := range cases {
		got := clipPath(c.dest, c.idx)
		if filepath.Base(got) != c.name {
			t.Errorf("clipPath(%q, %d) 分片名 = %q, want %q", c.dest, c.idx, filepath.Base(got), c.name)
		}
		if filepath.Dir(got) != filepath.Dir(c.dest) {
			t.Errorf("clipPath(%q, %d) 目录 = %q, want %q", c.dest, c.idx, filepath.Dir(got), filepath.Dir(c.dest))
		}
	}
}

func TestSegmentSizeDefaults(t *testing.T) {
	cfg := DownloadConfig{}
	if cfg.segmentSize() != 20 || cfg.retryCount() != 3 {
		t.Error("default segment/retry config wrong")
	}
	cfg.SegmentSizeMB = 5
	cfg.RetryCount = 7
	if cfg.segmentSize() != 5 || cfg.retryCount() != 7 {
		t.Error("configured segment/retry config wrong")
	}
}
