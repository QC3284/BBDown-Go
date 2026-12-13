package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/muxer"
)

// muxAV 是混流执行的接缝：生产恒为 muxer.MuxAV；用例注入它以复刻「混流出候选后、提交前
// 取消」的时序（上游 v1.7.11 b67c7e8/e21b406 的 DownloadFinalizer 测试同样注入 mux）。
var muxAV = muxer.MuxAV

// cleanupMuxInputs 删除已被混流消费的输入（原始轨道与附加音轨）。
//
// 上游 e21b406 明确「失败也清理」：内置下载器按长度判定轨道已完成，保留未验证的旧轨道会让
// 每次重跑都复用同一批坏数据、从而逐次失败（b67c7e8 曾改成失败保留，e21b406 又反转为清理）。
// 空路径跳过；删除失败按尽力而为处理（与既有清理一致，下一次重跑会重新下载）。
func cleanupMuxInputs(videoPath, audioPath string, materials []entity.AudioMaterial) {
	if videoPath != "" {
		os.Remove(videoPath)
	}
	if audioPath != "" {
		os.Remove(audioPath)
	}
	for _, m := range materials {
		if m.Path != "" {
			os.Remove(m.Path)
		}
	}
}

// muxPageProduct 把已下载的轨道混流成最终产物并原子提交（3.2.0 I / C6，上游 v1.7.11
// b67c7e8/e21b406 的 DownloadFinalizer）：
//   - 混流前与提交前各查一次 ctx：已取消则不再启动 ffmpeg / 丢弃已产出的候选；
//   - 混流失败、取消、提交失败都会清理输入（不再保留未验证轨道供重试复用）；
//   - 先写 <savePath>.muxing-<nanos><ext>，产物存在且非空才 os.Rename 原子提交；
//     提交（rename）之后的取消不再改变成功结论（上游 CancellationAfterCommit 用例）。
//
// 返回 false 表示本页未产出：失败已记入 pageFailure（由 runPageLoop 汇总），取消只返回 false，
// 由上层映射成 ctx 错误——所以取消路径绝不调用 failPage。
func (w *Workflow) muxPageProduct(ctx context.Context, page entity.Page, savePath, videoPath, audioPath, desc, title, episodeTitle, coverPath, lang string, subs []entity.Subtitle, backgroundMaterial []entity.AudioMaterial, pubTime int64, isHevc bool) bool {
	// 临时文件与最终产物同扩展名：-f 由扩展名决定容器，.flac 产物若用 .mp4 临时名会带着
	// MP4 容器（2026-10-17 原生格式输出：FLAC → .flac 需要 muxPath 也以 .flac 结尾）。
	muxExt := filepath.Ext(savePath)
	muxPath := fmt.Sprintf("%s.muxing-%d%s", strings.TrimSuffix(savePath, muxExt), time.Now().UnixNano(), muxExt)

	// 取消检查放在启动混流之前：已取消的任务不该再花一次 ffmpeg 的时间（上游 e21b406）。
	if ctx.Err() != nil {
		cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
		return false
	}

	muxErr := muxAV(ctx, w.Cfg.UseMP4box, page.Bvid(), videoPath, audioPath, muxPath,
		desc, title, page.OwnerName, episodeTitle, coverPath, lang,
		subs, w.Cfg.AudioOnly, w.Cfg.VideoOnly, w.Cfg.SimplyMux,
		page.Points, pubTime, isHevc, backgroundMaterial, w.Cfg.MuxerTimeout)
	if muxErr != nil {
		os.Remove(muxPath)
		cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
		if ctx.Err() != nil {
			return false
		}
		return w.failPage(pageStageMux, "合并失败: %v", muxErr)
	}

	// 上游 hasValidOutput：ffmpeg 退出码 0 还不够，产物必须存在且非空，否则不得提交。
	info, statErr := os.Stat(muxPath)
	validOutput := statErr == nil && info.Size() > 0

	// 混流成功但尚未提交时取消：候选必须丢弃（原子发布），输入同样清理；
	// 若在 rename 之后才取消，则产物已提交，按成功处理（上游 CancellationAfterCommit）。
	if ctx.Err() != nil {
		os.Remove(muxPath)
		cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
		return false
	}
	if !validOutput {
		os.Remove(muxPath)
		cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
		return w.failPage(pageStageMux, "合并失败: 混流未产出有效文件")
	}
	if err := os.Rename(muxPath, savePath); err != nil {
		os.Remove(muxPath)
		cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
		return w.failPage(pageStageMux, "合并产物落盘失败: %v", err)
	}
	cleanupMuxInputs(videoPath, audioPath, backgroundMaterial)
	return true
}
