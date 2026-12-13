package workflow

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/QC3284/BBDown-Go/internal/entity"
)

// 本文件复刻上游 v1.7.12 的 DashTrackSelection（commit ffc0905/c1a02a0/5faab20/3596c05）：
// 交互选流之后，页面重试会重新解析 playurl，轨道顺序、码率乃至 CDN 地址都可能变。
// 只记一个下标会在重试后静默选错轨道（甚至越界退回 0）；记「身份」再按身份绑定回来，
// 手选的那一条消失时必须显式失败，而不是随便挑一条或退回默认档。

// videoTrackIdentity 是手动选择的视频流身份（上游 VideoIdentity）。
type videoTrackIdentity struct {
	ID     string
	Codecs string
	Res    string
	FPS    string
}

// audioTrackIdentity 是手动选择的音频流身份（上游 AudioIdentity）。
type audioTrackIdentity struct {
	ID     string
	Codecs string
}

// dashTrackChoice 记录一次手动选择（上游 TrackChoice）：身份之外还记住当时码率、媒体资源身份，
// 以及同身份下是否存在别的轨道——重试时这些信息决定能否安全绑定回同一条流。
type dashTrackChoice[TI comparable] struct {
	identity                   TI
	bandwidth                  int64
	mediaIdentity              string
	hasAlternatives            bool
	hasSameBitrateAlternatives bool
}

// dashTrackSelection 是一次交互选流的记录；video/audio 为 nil 表示该维度没有手选过。
type dashTrackSelection struct {
	video *dashTrackChoice[videoTrackIdentity]
	audio *dashTrackChoice[audioTrackIdentity]
	// dubbingAudioIndex 是菜单里选中的音频下标原值，只有配音轨（RoleAudioList）用它索引：
	// 页重试按身份重新绑定后 aIndex 可能指向新列表里的不同位置，但配音轨的独立列表并不随之重排
	// （上游 DubbingAudioIndex 同此语义）。背景音轨不经过这里——本仓下载全部背景音轨，
	// 上游按 extraAudioIndex 只选一条（既有差异，见 §4.83）。
	dubbingAudioIndex int
}

// newDashTrackSelection 在用户完成一次交互选择后记录轨道身份（上游构造 DashTrackSelection）。
func newDashTrackSelection(result *entity.ParsedResult, videoIndex, audioIndex int) *dashTrackSelection {
	return &dashTrackSelection{
		video: captureDashTrackChoice(result.VideoTracks, videoIndex,
			func(v entity.Video) videoTrackIdentity {
				return videoTrackIdentity{ID: v.ID, Codecs: v.Codecs, Res: v.Res, FPS: v.FPS}
			},
			func(v entity.Video) int64 { return v.Bandwidth },
			func(v entity.Video) string { return v.BaseURL }),
		audio: captureDashTrackChoice(result.AudioTracks, audioIndex,
			func(a entity.Audio) audioTrackIdentity { return audioTrackIdentity{ID: a.ID, Codecs: a.Codecs} },
			func(a entity.Audio) int64 { return a.Bandwidth },
			func(a entity.Audio) string { return a.BaseURL }),
		dubbingAudioIndex: audioIndex,
	}
}

// resolve 在重试重新解析后把记录的身份绑定回新轨道列表；找不到手选的那条时返回错误。
func (s *dashTrackSelection) resolve(result *entity.ParsedResult) (int, int, error) {
	videoIndex := 0
	if s.video != nil {
		videoIndex = findDashTrackIndex(result.VideoTracks, *s.video,
			func(v entity.Video) videoTrackIdentity {
				return videoTrackIdentity{ID: v.ID, Codecs: v.Codecs, Res: v.Res, FPS: v.FPS}
			},
			func(v entity.Video) int64 { return v.Bandwidth },
			func(v entity.Video) string { return v.BaseURL })
		if videoIndex < 0 {
			return 0, 0, fmt.Errorf("重试时未找到之前选择的视频流")
		}
	}
	audioIndex := 0
	if s.audio != nil {
		audioIndex = findDashTrackIndex(result.AudioTracks, *s.audio,
			func(a entity.Audio) audioTrackIdentity { return audioTrackIdentity{ID: a.ID, Codecs: a.Codecs} },
			func(a entity.Audio) int64 { return a.Bandwidth },
			func(a entity.Audio) string { return a.BaseURL })
		if audioIndex < 0 {
			return 0, 0, fmt.Errorf("重试时未找到之前选择的音频流")
		}
	}
	return videoIndex, audioIndex, nil
}

// captureDashTrackChoice 复刻上游 DashTrackSelection 构造里的替代项判定：
// 同身份同码率且指向同一媒体资源（签名/主机可不同）的重复条目不算替代项；其余同身份轨道都算，
// 若其中存在同码率的，则重试时没有媒体身份就无法安全绑定（见 findDashTrackIndex）。
func captureDashTrackChoice[TT any, TI comparable](tracks []TT, selectedIndex int, identityOf func(TT) TI, bandwidthOf func(TT) int64, urlOf func(TT) string) *dashTrackChoice[TI] {
	if selectedIndex < 0 || selectedIndex >= len(tracks) {
		return nil
	}
	selected := tracks[selectedIndex]
	choice := &dashTrackChoice[TI]{
		identity:      identityOf(selected),
		bandwidth:     bandwidthOf(selected),
		mediaIdentity: dashMediaIdentity(urlOf(selected)),
	}
	for index, track := range tracks {
		if index == selectedIndex || identityOf(track) != choice.identity {
			continue
		}
		sameBitrate := bandwidthOf(track) == choice.bandwidth
		if sameBitrate && choice.mediaIdentity != "" && dashMediaIdentity(urlOf(track)) == choice.mediaIdentity {
			continue
		}
		choice.hasAlternatives = true
		choice.hasSameBitrateAlternatives = choice.hasSameBitrateAlternatives || sameBitrate
	}
	return choice
}

// findDashTrackIndex 复刻上游 FindIndex：优先绑定同一媒体资源（同路径同参数，忽略签名与主机），
// 其次才在「没有等码率歧义」时接受码率刷新；两者都不成立时返回 -1，让上层显式失败。
func findDashTrackIndex[TT any, TI comparable](tracks []TT, selected dashTrackChoice[TI], identityOf func(TT) TI, bandwidthOf func(TT) int64, urlOf func(TT) string) int {
	matchingIndex := -1
	bitrateIndex := -1
	mediaIndex := -1
	var matchingBandwidth int64
	matchingMedia := ""
	bitrateMedia := ""
	hasAlternatives := selected.hasAlternatives
	needsMediaIdentity := selected.hasSameBitrateAlternatives
	for index, track := range tracks {
		if identityOf(track) != selected.identity {
			continue
		}
		bandwidth := bandwidthOf(track)
		mediaIdentity := dashMediaIdentity(urlOf(track))
		if mediaIdentity != "" && mediaIdentity == selected.mediaIdentity {
			if bandwidth == selected.bandwidth {
				return index
			}
			if mediaIndex < 0 {
				mediaIndex = index
			}
		}
		if matchingIndex < 0 {
			matchingIndex = index
			matchingBandwidth = bandwidth
			matchingMedia = mediaIdentity
		} else if bandwidth != matchingBandwidth || mediaIdentity == "" || mediaIdentity != matchingMedia {
			hasAlternatives = true
		}
		if bandwidth != selected.bandwidth {
			continue
		}
		if bitrateIndex < 0 {
			bitrateIndex = index
			bitrateMedia = mediaIdentity
		} else if mediaIdentity == "" || mediaIdentity != bitrateMedia {
			needsMediaIdentity = true
		}
	}
	if mediaIndex >= 0 {
		return mediaIndex
	}
	if bitrateIndex >= 0 {
		if needsMediaIdentity {
			return -1
		}
		return bitrateIndex
	}
	if hasAlternatives {
		return -1
	}
	return matchingIndex
}

// dashSignatureQueryKeys 是每次请求都会刷新的 query 参数（与 internal/download 的
// signatureQueryKeys 同源，均来自上游 SignatureQueryKeys）。包内各有一份是因为下载器的
// 身份计算包含 host，而这里的媒体身份只取 Path+Query，两者用途不同、不能直接复用。
var dashSignatureQueryKeys = map[string]bool{
	"deadline": true, "sign": true, "w_rid": true, "wts": true, "ts": true,
	"expires": true, "auth_key": true, "ok": true, "ok_av": true, "oid": true,
	"trid": true, "platform": true, "fnval": true, "fnver": true, "fourk": true,
	"type": true, "uparams": true, "t": true,
}

// dashMediaIdentity 返回 URL 的稳定媒体身份（上游 GetMediaIdentity）：只取 Path+Query，
// 剥离签名参数，也不看协议与主机——CDN 域名轮换、签名过期都不应改变资源身份。
// 解析不出 http/https 绝对地址、或身份退化成空（如 "/"）时返回 ""，表示没有可用身份。
func dashMediaIdentity(rawURL string) string {
	if strings.HasPrefix(rawURL, "//") {
		rawURL = "https:" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	identity := dashStableResourceIdentity(u.Path + "?" + u.RawQuery)
	if len(identity) <= 1 {
		return ""
	}
	return identity
}

// dashStableResourceIdentity 返回剥离签名参数后的路径+非签名参数（按键名排序，上游 StableResourceIdentity）。
func dashStableResourceIdentity(pathAndQuery string) string {
	i := strings.Index(pathAndQuery, "?")
	if i < 0 {
		return pathAndQuery
	}
	path, query := pathAndQuery[:i], pathAndQuery[i+1:]
	kept := make([]string, 0, 8)
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		key := pair
		if eq := strings.Index(pair, "="); eq > 0 {
			key = pair[:eq]
		}
		if dashSignatureQueryKeys[strings.ToLower(key)] {
			continue
		}
		kept = append(kept, pair)
	}
	sort.Strings(kept)
	if len(kept) == 0 {
		return path
	}
	return path + "?" + strings.Join(kept, "&")
}
