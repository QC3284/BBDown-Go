package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// 3.2.0 J（上游 v1.7.11 c202c83）：章节与字幕共用**一次**播放器元数据请求。
//
// C8 之前：downloadOnePage 每轮先抓一次 /x/player/wbi/v2 拿 view_points，随后显示/下载
// 字幕又走 util.GetSubtitles（登录态下同样是 player/wbi/v2，还叠加新版 protobuf 接口）——
// 同一个响应里的两半数据被拆成两次请求。上游 DownloadPageAssets 把两者合成一次，并按
// 「产物到底用不用得到」决定要不要抓：
//
//	includeChapters  = !SkipMux && !SubOnly && !DanmakuOnly && !CoverOnly
//	includeSubtitles = !SkipSubtitle && !DanmakuOnly && !CoverOnly
//
// web 字幕只对「非 INTL 且带 cookie」的登录态尝试（includeWebSubtitles）；响应里的
// data.subtitle 一旦是对象就视为权威答案（哪怕空列表），否则字幕才回退老接口。
//
// 本仓保留的自有行为：INTL 走原 intl API1/API2；未登录/无权威字幕时仍回退
// util.GetSubtitles（其中新版 protobuf 接口是本仓优于上游的路径）；请求本身保持既有的
// **不带 WBI 签名**形态（C8 只合并请求数量，不改变鉴权方式）。

// playerMetadataAPI 是播放器元数据端点。硬编码 api.bilibili.com（与上游一致）会让离线
// 用例无法计数「章节+字幕到底发了几次请求」，故做成变量接缝（同 util.subtitleWebEndpoint）。
var playerMetadataAPI = "https://api.bilibili.com/x/player/wbi/v2"

// playerMetadataFunc 是给用例留的接缝：替换它即可在不联网的前提下断言门槛/调用次数。
var playerMetadataFunc = fetchPlayerMetadata

// playerMetadata 是一次播放器元数据请求的结果。
type playerMetadata struct {
	Points    []entity.ViewPoint
	Subtitles []entity.Subtitle
	// SubtitlesAnswered 表示响应里的 data.subtitle 是一个对象：字幕清单是权威答案
	// （可能为空），调用方不得再回退老接口（上游 c202c83 同义）。data.subtitle 缺失或
	// 不是对象时保持 false，字幕走既有回退链。
	SubtitlesAnswered bool
}

// fetchPlayerMetadata 只发一个请求，按需要解析章节与 web 字幕两半。
// needChapters/needSubtitles 为 false 的那一半不解析，也不为它记日志。
func fetchPlayerMetadata(ctx context.Context, client *util.HTTPClient, cid, aid string, needChapters, needSubtitles bool) playerMetadata {
	var meta playerMetadata
	if !needChapters && !needSubtitles {
		return meta
	}
	api := fmt.Sprintf("%s?cid=%s&aid=%s", playerMetadataAPI, cid, aid)
	resp, err := client.GetWebSource(ctx, api)
	if err != nil {
		// 上游 c202c83：章节获取失败打 warn（用户期待章节标记），字幕失败只记 debug。
		if needChapters {
			util.LogWarn("获取章节信息失败 (cid=%s, aid=%s): %v", cid, aid, err)
		} else {
			util.LogDebug("获取播放器元数据失败（字幕回退老接口）: %v", err)
		}
		return meta
	}
	var root map[string]interface{}
	if err := json.Unmarshal([]byte(resp), &root); err != nil {
		if needChapters {
			util.LogWarn("获取章节信息失败 (cid=%s, aid=%s): %v", cid, aid, err)
		} else {
			util.LogDebug("播放器元数据无法解析（字幕回退老接口）: %v", err)
		}
		return meta
	}
	data, ok := root["data"].(map[string]interface{})
	if !ok {
		return meta
	}
	if needChapters {
		if viewPoints, ok := data["view_points"].([]interface{}); ok {
			for _, vp := range viewPoints {
				vm, ok := vp.(map[string]interface{})
				if !ok {
					continue
				}
				meta.Points = append(meta.Points, entity.ViewPoint{
					Title: getStr(vm, "content"),
					Start: getInt(vm, "from"),
					End:   getInt(vm, "to"),
				})
			}
		}
	}
	if needSubtitles {
		if subtitle, ok := data["subtitle"].(map[string]interface{}); ok {
			meta.SubtitlesAnswered = true
			items, _ := subtitle["subtitles"].([]interface{})
			for _, it := range items {
				im, ok := it.(map[string]interface{})
				if !ok {
					continue
				}
				lan, subURL := getStr(im, "lan"), getStr(im, "subtitle_url")
				if lan == "" || subURL == "" {
					continue
				}
				if strings.HasPrefix(subURL, "//") {
					subURL = "https:" + subURL
				}
				meta.Subtitles = append(meta.Subtitles, entity.Subtitle{
					Lan:  lan,
					URL:  subURL,
					Path: fmt.Sprintf("%s/%s.%s.%s.srt", aid, aid, cid, util.SanitizePathSegment(lan)),
				})
			}
		}
	}
	return meta
}

// subtitlesEnabled 与 subtitlesFor 的启用条件同源（显示阶段与下载阶段都按它判断）。
func (w *Workflow) subtitlesEnabled() bool {
	return !w.Cfg.SkipSubtitle && !w.Cfg.DanmakuOnly && !w.Cfg.CoverOnly && !w.Cfg.OnlyShowInfo
}

// cachedSubtitles 报告本页字幕是否已有清单（包括「确实没有字幕」的 nil 结果）。
func (w *Workflow) cachedSubtitles(cid string) bool {
	_, ok := w.subsCache[cid]
	return ok
}

// fetchPagePlayerMetadata 取本页的章节 +（登录态）web 字幕，等价上游 c202c83 的
// GetPlayerMetadataAsync 单次调用。字幕拿到权威答案时直接写进 subsCache：显示阶段
// （「字幕: …」行）与下载阶段都复用同一份，不再发第二次字幕请求。
//
// 顺序：每轮分P重试都调用它（章节与上游一致地按轮重取）；字幕若已有缓存（上一轮
// 权威答案或回退结果）则本次请求只为章节发。
func (w *Workflow) fetchPagePlayerMetadata(ctx context.Context, page *entity.Page) {
	needChapters := !w.Cfg.OnlyShowInfo && !w.Cfg.SkipMux && !w.Cfg.SubOnly && !w.Cfg.DanmakuOnly && !w.Cfg.CoverOnly
	needSubtitles := w.subtitlesEnabled() && !w.Cfg.UseIntlAPI && strings.TrimSpace(w.Cfg.Cookie) != ""
	if needSubtitles && w.cachedSubtitles(page.Cid) {
		needSubtitles = false
	}
	if !needChapters && !needSubtitles {
		return
	}
	meta := playerMetadataFunc(ctx, w.HTTPClient, page.Cid, page.Aid, needChapters, needSubtitles)
	if needChapters {
		// C13（BBDownT v2.2.1 5e8197d）：章节没覆盖到片尾时补一段「正片」。
		// page.Dur 是秒（3.1.6 C2 起番剧 season duration 已从毫秒换算）；空章节列表不补
		// （有意偏离，见 appendTailViewPoint 注释）。
		page.Points = appendTailViewPoint(meta.Points, page.Dur)
	}
	if needSubtitles && meta.SubtitlesAnswered {
		// 合并路径绕过了 util.GetSubtitles，t78 的语言/AI 策略筛选必须在这里补上
		// （否则登录态用户会绕过 --subtitle-language / --ai-subtitle-policy）。
		if w.subsCache == nil {
			w.subsCache = make(map[string][]entity.Subtitle)
		}
		w.subsCache[page.Cid] = util.ApplySubtitleSelection(meta.Subtitles)
	}
}
