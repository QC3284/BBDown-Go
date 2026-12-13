package fetcher

import "testing"

func TestBuildBangumiPagesSkipsPreviewsAndLocatesEpisode(t *testing.T) {
	raw := []interface{}{
		map[string]interface{}{"badge": "预告", "id": "1", "title": "PV"},
		// duration 用 float64：真实路径上 episodes 由 encoding/json 解码，JSON number 是 float64。
		map[string]interface{}{"id": "100", "title": "第一话", "duration": 100000.0},
		map[string]interface{}{"id": "200", "title": "第二话", "long_title": "副标题", "duration": 200000.0},
	}

	// Previews never become downloadable pages, and indices stay dense (1..n).
	pages, index, err := buildBangumiPages(raw, "")
	if err != nil {
		t.Fatalf("requesting the whole season must not error: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("pages = %d, want 2 (the 预告 preview must be dropped)", len(pages))
	}
	if pages[0].Index != 1 || pages[1].Index != 2 {
		t.Errorf("indices = %d,%d, want 1,2", pages[0].Index, pages[1].Index)
	}
	if pages[1].Title != "第二话 副标题" {
		t.Errorf("title = %q, want long_title appended", pages[1].Title)
	}
	// 上游 v1.7.10 a6d78ae/8f8394a：season 接口的 episodes[].duration 是毫秒，
	// Page.Dur 的语义是秒（下游分P清单/体积估算都按秒用）。100000ms/200000ms 必须落成 100s/200s。
	if pages[0].Dur != 100 || pages[1].Dur != 200 {
		t.Errorf("durations = %d,%d; want 100,200（毫秒→秒换算）", pages[0].Dur, pages[1].Dur)
	}
	if index != "" {
		t.Errorf("index = %q, want empty when no episode was requested", index)
	}

	// Locating a requested episode yields its 1-based position.
	if _, index, err := buildBangumiPages(raw, "200"); err != nil || index != "2" {
		t.Errorf("index = %q, err = %v; want \"2\" and no error", index, err)
	}

	// The regression: an unmatched request used to return an empty Index, which
	// made the workflow fall back to ALL pages — an entire season, silently.
	if _, _, err := buildBangumiPages(raw, "999"); err == nil {
		t.Error("an unmatched requested episode must error instead of silently downloading the season")
	}
}

// TestBuildBangumiPagesKeepsExplicitlyRequestedTrailer: asking for a 预告 by its
// episode id must return it — dropping it made the request fail as "not found"
// even though the episode exists.
func TestBuildBangumiPagesKeepsExplicitlyRequestedTrailer(t *testing.T) {
	raw := []interface{}{
		map[string]interface{}{"badge": "预告", "id": "1", "title": "PV"},
		map[string]interface{}{"id": "100", "title": "第一话"},
	}
	pages, index, err := buildBangumiPages(raw, "1")
	if err != nil {
		t.Fatalf("an explicitly requested 预告 must resolve: %v", err)
	}
	if len(pages) != 2 || index != "1" {
		t.Errorf("pages = %d, index = %q; want the trailer kept at index 1", len(pages), index)
	}

	// Without an explicit request the trailer is still filtered out.
	pages, _, err = buildBangumiPages(raw, "")
	if err != nil {
		t.Fatalf("whole-season request: %v", err)
	}
	if len(pages) != 1 {
		t.Errorf("pages = %d, want the 预告 filtered out", len(pages))
	}
}

// TestBuildBangumiPagesConvertsSeasonDurationMilliseconds 迁移上游 a6d78ae 的时长断言口径：
// season 接口 episodes[].duration 是毫秒（实测 ep32374 = 304458ms），Page.Dur 是秒；
// 字段缺失、脏数据、负值都落 0（上游 Math.Max(0, GetInt32Safe/1000) 的同一口径）。
func TestBuildBangumiPagesConvertsSeasonDurationMilliseconds(t *testing.T) {
	raw := []interface{}{
		// 上游 a6d78ae 的实测样本：304458ms = 5 分 4 秒。
		map[string]interface{}{"id": "1", "title": "第一话", "duration": 304458.0},
		map[string]interface{}{"id": "2", "title": "第二话"}, // 字段缺失
		map[string]interface{}{"id": "3", "title": "第三话", "duration": -1000.0},
		map[string]interface{}{"id": "4", "title": "第四话", "duration": "unknown"},
		// 上游 8f8394a 的花絮断言：49000ms/62000ms -> 49s/62s。
		map[string]interface{}{"id": "5", "title": "花絮一", "duration": 49000.0},
		map[string]interface{}{"id": "6", "title": "花絮二", "duration": "62000"},
		// 不足一秒的余数按上游整数除法截断。
		map[string]interface{}{"id": "7", "title": "不足一秒", "duration": 999.0},
	}

	pages, _, err := buildBangumiPages(raw, "")
	if err != nil {
		t.Fatalf("buildBangumiPages: %v", err)
	}
	want := []int{304, 0, 0, 0, 49, 62, 0}
	if len(pages) != len(want) {
		t.Fatalf("pages = %d, want %d", len(pages), len(want))
	}
	for i, w := range want {
		if pages[i].Dur != w {
			t.Errorf("pages[%d].Dur = %d, want %d", i, pages[i].Dur, w)
		}
	}
}
