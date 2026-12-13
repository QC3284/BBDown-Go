package fetcher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// BangumiInfoFetcher fetches bangumi/anime info (upstream: section fallback,
// 预告 skip, long_title concatenation, publish.pub_time parsing).
type BangumiInfoFetcher struct {
	client *util.HTTPClient
	epHost string
}

func (f *BangumiInfoFetcher) Fetch(ctx context.Context, id string) (*entity.VInfo, error) {
	epID := strings.TrimPrefix(id, "ep:")
	epHost := f.epHost
	if epHost == "" {
		epHost = "api.bilibili.com"
	}
	api := fmt.Sprintf("https://%s/pgc/view/web/season?ep_id=%s", epHost, epID)
	resp, err := f.client.GetWebSource(ctx, api)
	if err != nil {
		return nil, err
	}

	var root map[string]interface{}
	if err := util.UnmarshalJSON(resp, &root); err != nil {
		return nil, fmt.Errorf("parse bangumi response: %w", err)
	}
	result, ok := root["result"].(map[string]interface{})
	if !ok {
		code := gi(root, "code")
		return nil, fmt.Errorf("获取番剧信息失败 (code=%d): %s", code, gs(root, "message"))
	}

	cover := gs(result, "cover")
	title := gs(result, "title")
	desc := gs(result, "evaluate")
	pubTime := parsePubTime(result)

	var pages []interface{}
	if eps, ok := result["episodes"].([]interface{}); ok {
		pages = eps
	}

	// Episodes empty or not containing the target ep (番外/花絮): search sections.
	foundEp := false
	for _, ep := range pages {
		if em, ok := ep.(map[string]interface{}); ok && gs(em, "id") == epID {
			foundEp = true
			break
		}
	}
	if !foundEp {
		if sections, ok := result["section"].([]interface{}); ok {
			for _, sec := range sections {
				sm, _ := sec.(map[string]interface{})
				if sm == nil {
					continue
				}
				inSection := false
				for _, ep := range ga(sm, "episodes") {
					if em, ok := ep.(map[string]interface{}); ok && gs(em, "id") == epID {
						inSection = true
						break
					}
				}
				if inSection {
					if secTitle := gs(sm, "title"); secTitle != "" {
						title += "[" + secTitle + "]"
					}
					pages = ga(sm, "episodes")
					break
				}
			}
		}
	}

	pagesInfo, index, err := buildBangumiPages(pages, epID)
	if err != nil {
		return nil, err
	}

	return &entity.VInfo{
		Title:     strings.TrimSpace(title),
		Desc:      strings.TrimSpace(desc),
		Pic:       cover,
		PubTime:   pubTime,
		IsBangumi: true,
		Index:     index,
		PagesInfo: pagesInfo,
	}, nil
}

// buildBangumiPages maps raw episode objects to pages and locates the requested
// episode. The domestic and the international fetcher built byte-identical page
// lists, so the mapping lives here once. Two contracts matter:
//
//   - previews (预告) are never offered as downloadable pages;
//   - when a specific episode was requested and no page carries its id, that is
//     an error. Previously the caller got an empty Index, the workflow fell back
//     to ALL pages, and asking for one episode silently downloaded the whole
//     season (upstream raises a clear error here).
func buildBangumiPages(pages []interface{}, epID string) ([]entity.Page, string, error) {
	var pagesInfo []entity.Page
	index := ""
	i := 1
	for _, ep := range pages {
		em, ok := ep.(map[string]interface{})
		if !ok {
			continue
		}
		// Skip trailers (预告) — unless the caller explicitly asked for this very
		// episode. A requested episode must never be dropped, or the request fails
		// with "未找到指定的剧集" even though it exists (upstream keeps it).
		if gs(em, "badge") == "预告" && gs(em, "id") != epID {
			continue
		}
		res := dimensionRes(em)
		titleText := gs(em, "title")
		if lt, ok := em["long_title"].(string); ok && lt != "" {
			titleText += " " + lt
		}
		titleText = strings.TrimSpace(titleText)
		p := entity.Page{
			Index:   i,
			Aid:     gs(em, "aid"),
			Cid:     gs(em, "cid"),
			Epid:    gs(em, "id"),
			Title:   titleText,
			Dur:     bangumiPageDurationSec(em),
			Res:     res,
			PubTime: gi64(em, "pub_time"),
		}
		i++
		if p.Epid == epID {
			index = fmt.Sprintf("%d", p.Index)
		}
		pagesInfo = append(pagesInfo, p)
	}

	if epID != "" && index == "" {
		return nil, "", fmt.Errorf("未找到指定的剧集 ep%s：该季可能不含此集，或接口返回结构已变化（拒绝回退为整季下载）", epID)
	}
	return pagesInfo, index, nil
}

// bangumiPageDurationSec 把 season 接口的 episodes[].duration 换算成 Page.Dur 的秒语义。
//
// 上游 v1.7.10 8f8394a（承接 a6d78ae）：国内番剧 season 返回**毫秒**（实测 ep32374 =
// 304458ms = 5 分 4 秒），而 Page.Dur 在普通稿件 view、课程等接口里都是秒；直接写入会让
// 分P清单显示成 1000 倍时长，并让充电试看的时长交叉校验把正常番剧误判为试看片段。
// 缺失/脏数据由 gi 落 0；负值按上游 Math.Max(0, …) 的同一口径归 0，除法截断与上游整数除法一致。
//
// 本仓国内版与国际版 season 共用这份映射（两边 episodes[].duration 同为毫秒口径），
// 因此国际版分P时长也按秒显示；上游 8f8394a 只信任国内实测、把国际版置 0，此处是有意偏离。
func bangumiPageDurationSec(em map[string]interface{}) int {
	sec := gi(em, "duration") / 1000
	if sec < 0 {
		return 0
	}
	return sec
}

// parsePubTime reads publish.pub_time (string "yyyy-MM-dd HH:mm:ss") with a
// numeric publish_time fallback.
func parsePubTime(m map[string]interface{}) int64 {
	if pub, ok := m["publish"].(map[string]interface{}); ok {
		if s := gs(pub, "pub_time"); s != "" {
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local); err == nil {
				return t.Unix()
			}
		}
	}
	return gi64(m, "publish_time")
}

// dimensionRes formats dimension.width x dimension.height.
func dimensionRes(m map[string]interface{}) string {
	dim, ok := m["dimension"].(map[string]interface{})
	if !ok {
		return ""
	}
	w := gi(dim, "width")
	h := gi(dim, "height")
	if w > 0 && h > 0 {
		return fmt.Sprintf("%dx%d", w, h)
	}
	return ""
}
