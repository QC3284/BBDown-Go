package workflow

import (
	"context"
	"testing"

	"github.com/QC3284/BBDown-Go/internal/config"
	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 3.2.0 K（BBDownT v2.2.1 5e8197d）：章节尾部「正片」合成。
//
// 上游用例（BBDownT.Tests/PlayResponseMapperTests.cs）的三种形态在这里各有一条对应
// （章节只覆盖片头 / 片头片尾都有 / 片尾恰好到 duration），另加空章节、时长不可信、
// 无序多章节等边界。差异：章节之间的空隙不补（本任务只做尾部），上游的 [正片 90-1320]
// 这类中段补齐不属于本任务范围。
func TestAppendTailViewPoint(t *testing.T) {
	open := entity.ViewPoint{Title: "开场", Start: 10, End: 20}
	cases := []struct {
		name   string
		points []entity.ViewPoint
		dur    int
		want   []entity.ViewPoint
	}{
		{
			"章节恰好覆盖到片尾不补",
			[]entity.ViewPoint{open},
			20,
			[]entity.ViewPoint{open},
		},
		{
			"只差 1 秒不补（取整误差）",
			[]entity.ViewPoint{open},
			21,
			[]entity.ViewPoint{open},
		},
		{
			"差 2 秒补「正片」",
			[]entity.ViewPoint{open},
			22,
			[]entity.ViewPoint{open, {Title: "正片", Start: 20, End: 22}},
		},
		{
			"章节越过片尾不补",
			[]entity.ViewPoint{open},
			15,
			[]entity.ViewPoint{open},
		},
		{
			"上游用例：片头只覆盖开头 → 补到下集时长",
			[]entity.ViewPoint{{Title: "片头", Start: 54, End: 151}},
			1440,
			[]entity.ViewPoint{{Title: "片头", Start: 54, End: 151}, {Title: "正片", Start: 151, End: 1440}},
		},
		{
			"上游用例：片头片尾都有 → 只补结尾（中段空隙不补）",
			[]entity.ViewPoint{{Title: "片头", Start: 0, End: 90}, {Title: "片尾", Start: 1320, End: 1410}},
			1440,
			[]entity.ViewPoint{{Title: "片头", Start: 0, End: 90}, {Title: "片尾", Start: 1320, End: 1410}, {Title: "正片", Start: 1410, End: 1440}},
		},
		{
			"上游用例：片尾恰好到 duration 不补",
			[]entity.ViewPoint{{Title: "片尾", Start: 1350, End: 1440}},
			1440,
			[]entity.ViewPoint{{Title: "片尾", Start: 1350, End: 1440}},
		},
		{
			"多章节无序时按最大 End 计算",
			[]entity.ViewPoint{{Title: "片头", Start: 0, End: 90}, {Title: "看点", Start: 500, End: 600}, {Title: "片尾", Start: 1320, End: 1410}},
			1440,
			[]entity.ViewPoint{{Title: "片头", Start: 0, End: 90}, {Title: "看点", Start: 500, End: 600}, {Title: "片尾", Start: 1320, End: 1410}, {Title: "正片", Start: 1410, End: 1440}},
		},
		{
			"末元素不是最大 End 时仍按最大 End 补",
			[]entity.ViewPoint{{Title: "片尾", Start: 1320, End: 1410}, {Title: "片头", Start: 0, End: 90}},
			1440,
			[]entity.ViewPoint{{Title: "片尾", Start: 1320, End: 1410}, {Title: "片头", Start: 0, End: 90}, {Title: "正片", Start: 1410, End: 1440}},
		},
		{
			"时长 0 不补",
			[]entity.ViewPoint{open},
			0,
			[]entity.ViewPoint{open},
		},
		{
			"时长为负不补",
			[]entity.ViewPoint{open},
			-5,
			[]entity.ViewPoint{open},
		},
		{
			"空章节不合成（2026-12-13 队长定，有意偏离）",
			nil,
			100,
			nil,
		},
		{
			"空非 nil 切片同样不合成",
			[]entity.ViewPoint{},
			100,
			[]entity.ViewPoint{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := appendTailViewPoint(c.points, c.dur)
			if len(got) != len(c.want) {
				t.Fatalf("章节数 = %d，期望 %d（%+v）", len(got), len(c.want), got)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Fatalf("第 %d 章 = %+v，期望 %+v", i, got[i], c.want[i])
				}
			}
		})
	}
}

// TestFetchPagePlayerMetadataAppendsTailChapter 钉住接线：fetchPagePlayerMetadata 取回
// view_points 后必须经过 appendTailViewPoint（撤掉接线 → 本用例红）。
func TestFetchPagePlayerMetadataAppendsTailChapter(t *testing.T) {
	t.Chdir(t.TempDir())
	playerMetadataServer(t, `{"code":0,"data":{"view_points":[{"content":"开场","from":10,"to":60}]}}`)
	cfg := config.DefaultMyOption()
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	wf := New(cfg, client)

	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	wf.fetchPagePlayerMetadata(context.Background(), &page)
	want := []entity.ViewPoint{{Title: "开场", Start: 10, End: 60}, {Title: "正片", Start: 60, End: 100}}
	if len(page.Points) != len(want) {
		t.Fatalf("章节 = %+v，期望补出尾部「正片」%+v", page.Points, want)
	}
	for i := range want {
		if page.Points[i] != want[i] {
			t.Fatalf("第 %d 章 = %+v，期望 %+v", i, page.Points[i], want[i])
		}
	}

	// 只差 1 秒：不补（边界值走同一条接线）。
	pageBoundary := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 61}
	wf.fetchPagePlayerMetadata(context.Background(), &pageBoundary)
	if len(pageBoundary.Points) != 1 {
		t.Fatalf("片尾只差 1 秒不该补章节，实际 %+v", pageBoundary.Points)
	}
}

// TestFetchPagePlayerMetadataLeavesChapterlessVideosAlone 钉住空章节守卫：
// 普通视频（view_points 为空）不得凭空多出一条全长「正片」。
func TestFetchPagePlayerMetadataLeavesChapterlessVideosAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	playerMetadataServer(t, `{"code":0,"data":{"view_points":[]}}`)
	cfg := config.DefaultMyOption()
	client := util.NewHTTPClient(func() bool { return true }, func() string { return "" }, nil)
	wf := New(cfg, client)
	page := entity.Page{Index: 1, Aid: "1", Cid: "2", Title: "t", Dur: 100}
	wf.fetchPagePlayerMetadata(context.Background(), &page)
	if len(page.Points) != 0 {
		t.Fatalf("无章节的视频不该合成章节，实际 %+v", page.Points)
	}
}
