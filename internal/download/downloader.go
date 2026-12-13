package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QC3284/BBDown-Go/internal/entity"
	"github.com/QC3284/BBDown-Go/internal/util"
)

// DownloadConfig holds download options (mirrors upstream MyOption semantics).
type DownloadConfig struct {
	UseAria2c     bool
	Aria2cArgs    string
	Aria2cPath    string
	ForceHTTP     bool
	MultiThread   bool
	SegmentSizeMB int
	RetryCount    int
	RetryDelayMs  int
	Cookie        string
	// UserAgent 留空时取 HTTPClient 的 UA（显式 --user-agent 或进程级随机默认）。
	UserAgent string
	Client    *util.HTTPClient
	// FallbackURLs 是主地址之后的候选地址链（按序回退）：host 被强制替换
	// （--force-replace-host / --upos-host）之前的原地址，以及 playurl 里同一条轨道的
	// backup_url。首个 404 或连接失败就换下一个候选，而不是对同一个死地址重试满 retryCount
	// 次（本仓有意差异，见 §4.33）。地址来源全部数据驱动，没有新增 CLI 开关。
	FallbackURLs []string
	// ProgressCursor 是进度行行首的分P游标（如 "P1/8"）：编排层知道「第几P/共几P」，
	// 下载层只负责渲染；空串 = 单P任务，行首不显示游标段（默认值，行为与改前一致）。
	ProgressCursor string
}

// httpStatusError 携带 HTTP 状态码：回退原地址只针对 404，字符串匹配既脆又会被脱敏后的
// URL 干扰。Error() 文本由 newHTTPStatusError 生成：非 412 与改前逐字相同（既有日志与用例
// 不受影响），412 追加风控提示。
type httpStatusError struct {
	code int
	msg  string
}

func (e *httpStatusError) Error() string { return e.msg }

// newHTTPStatusError 构造带状态码的下载错误。412（B 站风控）除了裸状态码还要告诉用户
// 「等一会儿 / 换网络出口」——提示语单一来源：util.StatusHint，与 API 层同一份文案
// （此前下载层只报「download failed: HTTP 412」，用户不知道该等还是该换出口）。
// 其余状态码 util.StatusHint 返回空串，消息与改前逐字相同；404 的换候选只看 code，不受影响。
func newHTTPStatusError(code int, prefix string) *httpStatusError {
	return &httpStatusError{
		code: code,
		msg:  fmt.Sprintf("%s: HTTP %d%s", prefix, code, util.StatusHint(code)),
	}
}

// maxTrackAttempts 是单个文件的尝试次数硬上限：候选链再长也不能把失败路径变成请求风暴
// （畸形响应可以塞进任意多个候选地址）。
const maxTrackAttempts = 8

// candidateChain 返回本次下载的候选链：主地址在前，FallbackURLs 依次在后（跳过空项、去掉重复）。
// 链上的地址指向同一个对象的多个镜像，按序尝试；--force-http 对候选与主地址一视同仁，否则
// 回退之后又把 https 带回来了。
func (c DownloadConfig) candidateChain(primary string) []string {
	chain := make([]string, 0, 1+len(c.FallbackURLs))
	add := func(u string) {
		if u == "" {
			return
		}
		u = forceHTTPIfNeeded(u, c.ForceHTTP)
		for _, seen := range chain {
			if seen == u {
				return
			}
		}
		chain = append(chain, u)
	}
	add(primary)
	for _, u := range c.FallbackURLs {
		add(u)
	}
	return chain
}

// candidateAttempts 返回单文件的尝试次数：每个候选至少出场一次，总数不少于 --retry-count。
// 没有候选时与改前完全一致（默认 3 次），9 次重试阶梯（页面级 3 × 轨道级 3）的语义不变——
// 候选只是把失败的那几次换成「下一个地址」，不会在同一个地址上叠加次数。
func candidateAttempts(chain []string, retryCount int) int {
	n := retryCount
	if len(chain) > n {
		n = len(chain)
	}
	if n > maxTrackAttempts {
		n = maxTrackAttempts
	}
	if n < 1 {
		n = 1
	}
	return n
}

// 「要不要换候选、换之前退多久」此前由 candidateAdvanceable/advanceCandidate 各自判断；
// 现在统一由 planTrackRetry（见 retry_policy.go）按错误分类给出，单线程与分片两条循环共用。
//
// candidateSwitchReason 给出换候选的用户可见原因：404（镜像未覆盖）、5xx（服务器错误）
// 与连接失败三种说法必须分开。5xx 的换候选是 3.2.0 E 引入的（上游 v1.7.12 Q4），此前 5xx
// 会落到「连接失败（download failed: HTTP 500）」——状态码明明是服务器错误，文案却像网络不通。
func candidateSwitchReason(err error) string {
	var se *httpStatusError
	if errors.As(err, &se) {
		switch {
		case se.code == http.StatusNotFound:
			return "目标返回 404（镜像可能未覆盖该对象）"
		case se.code >= 500:
			return fmt.Sprintf("目标返回 %d（服务器错误，镜像/源站临时故障）", se.code)
		}
	}
	return fmt.Sprintf("连接失败（%v）", err)
}

// userAgent 返回本次下载使用的 UA。
//
// 上游 HTTPUtil.GetUserAgent(null) 的优先级：显式值 → 进程默认随机 UA。本仓把 --user-agent
// 写在 HTTPClient 上（SetUserAgent），这里直接取它——此前下载路径写死 "Mozilla/5.0"，
// 用户设了 --user-agent 也只影响 API 请求，媒体下载仍带着这个极易被 CDN 识别的裸 UA。
func (c DownloadConfig) userAgent() string {
	if c.UserAgent != "" {
		return c.UserAgent
	}
	if c.Client != nil {
		if ua := c.Client.UserAgent(); ua != "" {
			return ua
		}
	}
	return util.RandomUserAgent()
}

// planSegmentBytes 规划分片大小：显式指定 --thread-segment-size 时按用户值，未指定（0）时按
// 「分片数 ≈ 并发上限」倒推。
//
// 旧行为是固定 20MB：40MB 文件只切 2 片，而并发上限是 8——中等大小文件白白浪费 6 个连接。
// 下界 1MB 避免小文件切出上百片，上界 20MB 与旧默认一致，避免大文件分片过多。
// 多线程的**触发门槛**仍由 segmentSize()（默认 20MB）决定，与分片大小解耦。
func planSegmentBytes(size int64, cfg DownloadConfig) int64 {
	const minSeg = int64(1) << 20
	const maxSeg = int64(20) << 20
	if cfg.SegmentSizeMB > 0 {
		if seg := int64(cfg.SegmentSizeMB) << 20; seg > 0 {
			return seg
		}
	}
	parallel := int64(maxConcurrentClips())
	if parallel < 1 {
		parallel = 1
	}
	seg := size / parallel
	if seg < minSeg {
		seg = minSeg
	}
	if seg > maxSeg {
		seg = maxSeg
	}
	return seg
}

// maxConcurrentClips caps parallel range requests per file (upstream uses
// MaxDegreeOfParallelism = min(8, max(1, CPU count))).
func maxConcurrentClips() int {
	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	return n
}

func (c DownloadConfig) segmentSize() int {
	if c.SegmentSizeMB < 1 {
		return 20
	}
	return c.SegmentSizeMB
}

func (c DownloadConfig) retryCount() int {
	if c.RetryCount < 1 {
		return 3
	}
	return c.RetryCount
}

func (c DownloadConfig) retryDelay() time.Duration {
	if c.RetryDelayMs < 0 {
		return 3 * time.Second
	}
	return time.Duration(c.RetryDelayMs) * time.Millisecond
}

// ErrRangeNotSupported signals that the server ignored a Range request header;
// the caller falls back to single-threaded download (upstream NotSupportedException).
var ErrRangeNotSupported = fmt.Errorf("服务器不支持 Range 请求")

// errRemoteResourceChanged：分片请求带 If-Range 却收到 200——远端对象已变化（上游 v1.7.12 Q5
// 的 RemoteResourceChangedException）。分片模式不能把完整响应当单片，且其它分片可能属于旧版本：
// 整轨分片与清单必须清空，按可重试错返回页面级重试重新探测。
var errRemoteResourceChanged = errors.New("远端资源已变化（If-Range 未命中），已清理分片重新探测")

// probeResult is the outcome of a HEAD probe of a download URL.
type probeResult struct {
	size         int64
	ranges       bool
	etag         string
	lastModified string
}

// resumeManifest 是 .tmp（单线程）或轨道清单（多线程首分片，3.2.0 C）的旁车清单
// （上游 ResumeManifest）：身份存**稳定身份**（剥离会刷新的签名参数），不是完整签名 URL
// ——媒体 URL 的 deadline/sign 每次请求都刷新，用完整 URL 比较会让同一资源永远无法跨进程续传
// （上游 v1.6.20 StableResourceIdentity）。URL 字段兼容旧清单。
//
// SegmentSize 只由多线程轨道清单写入（上游 v1.7.12 Q6 的 SegmentSizeBytes）：后续分片的绝对
// 偏移由分片大小决定，只比 URL/总长会在调整 --thread-segment-size 后把旧分片前缀拼到新偏移。
type resumeManifest struct {
	Identity     string `json:"identity"`
	URL          string `json:"url,omitempty"`
	Size         int64  `json:"size"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	SegmentSize  int64  `json:"segment_size,omitempty"`
}

// signatureQueryKeys 是每次请求都会刷新的 query 参数（上游 SignatureQueryKeys）：
// 它们不构成资源身份，比较续传清单时必须剥离。
var signatureQueryKeys = map[string]bool{
	"deadline": true, "sign": true, "w_rid": true, "wts": true, "ts": true,
	"expires": true, "auth_key": true, "ok": true, "ok_av": true, "oid": true,
	"trid": true, "platform": true, "fnval": true, "fnver": true, "fourk": true,
	"type": true, "uparams": true, "t": true,
}

// stableResourceIdentity 返回剥离签名参数后的稳定资源身份：路径 + 非签名参数（按键名排序）。
func stableResourceIdentity(rawURL string) string {
	i := strings.Index(rawURL, "?")
	if i < 0 {
		return rawURL
	}
	path, query := rawURL[:i], rawURL[i+1:]
	kept := make([]string, 0, 8)
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		key := pair
		if eq := strings.Index(pair, "="); eq > 0 {
			key = pair[:eq]
		}
		if signatureQueryKeys[strings.ToLower(key)] {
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

// manifestIdentity 取清单记录的身份；旧清单只存了完整 URL 时按稳定身份回退计算。
func manifestIdentity(m resumeManifest) string {
	if m.Identity != "" {
		return m.Identity
	}
	if m.URL != "" {
		return stableResourceIdentity(m.URL)
	}
	return ""
}

// manifestMatchesProbe 判断清单是否仍代表当前探测到的资源（上游 79e3a91 起收紧，对应
// BBDownDownloadUtil.CanResumeFromAsync）：稳定身份与总长必须一致；资源校验器（ETag /
// Last-Modified）必须**双方同时存在或同时缺失**，且至少有一种双方都有的类型可比较。
// 旧实现只在双方都有某类校验器时才比较，单边缺失/类型不相交时退化为「身份 + 长度」——
// CDN 换文件但长度相同时，旧 .tmp 会被当作可续传前缀（用户 2026-11-08 批准 D1 收紧）。
func manifestMatchesProbe(m resumeManifest, identity string, size int64, etag, lastModified string) bool {
	if manifestIdentity(m) != identity {
		return false
	}
	if m.Size != size {
		return false
	}
	previousHasValidator := m.ETag != "" || m.LastModified != ""
	currentHasValidator := etag != "" || lastModified != ""
	// 一方有校验器、另一方没有：无法确认资源版本，宁可重下（上游 presence 不一致即拒绝）。
	if previousHasValidator != currentHasValidator {
		return false
	}
	if !previousHasValidator {
		// 双方都没有校验器：退化为身份 + 长度（与 3.1.2 及更早行为一致）。
		return true
	}
	comparableETag := m.ETag != "" && etag != ""
	comparableLastModified := m.LastModified != "" && lastModified != ""
	if !comparableETag && !comparableLastModified {
		// 双方各有一类但类型不相交，没有任何可比较的版本标识。
		return false
	}
	if comparableETag && m.ETag != etag {
		return false
	}
	if comparableLastModified && !strings.EqualFold(m.LastModified, lastModified) {
		return false
	}
	return true
}

// trackManifestMatches 判断多线程轨道清单是否仍代表当前轨道（上游 v1.7.12 Q6 /
// CanResumeFromAsync 的 SegmentSizeBytes 参数）：身份/总长/校验器沿用 .tmp 清单同一套规则，
// 另要求清单记录的分片布局与本次规划的 segmentSize 一致。只中断未改分片大小时才能真正逐片
// 续传；改过 --thread-segment-size（或旧清单没有布局信息）时，分片长度可能"对"，但后续分片的
// 绝对偏移已错位，拼出来就是混合内容——必须整轨清空重下。
func trackManifestMatches(m resumeManifest, identity string, size, segmentSize int64, etag, lastModified string) bool {
	if segmentSize > 0 && m.SegmentSize != segmentSize {
		return false
	}
	return manifestMatchesProbe(m, identity, size, etag, lastModified)
}

// DownloadFile downloads a URL to a local file, with optional multi-threading,
// resume support and retries (mirrors upstream BBDownDownloadUtil).
// aria2cHardTimeout is the outer ceiling for one aria2c invocation.
const aria2cHardTimeout = 6 * time.Hour

// downloadStallTimeout bounds how long a media download may go without
// receiving a single byte. It is a variable so tests can shrink it.
var downloadStallTimeout = 60 * time.Second

// stallGuard aborts a body read that has stopped producing data. Media
// downloads use a client without an overall timeout (a large file legitimately
// takes minutes), so a connection that neither resets nor EOFs — a network
// black hole — blocked io.Copy forever and hung the task. Closing the body is
// what unblocks the pending Read.
type stallGuard struct {
	body  io.ReadCloser
	timer *time.Timer
}

func newStallGuard(body io.ReadCloser, d time.Duration) *stallGuard {
	g := &stallGuard{body: body}
	g.timer = time.AfterFunc(d, func() { body.Close() })
	return g
}

func (g *stallGuard) Read(p []byte) (int, error) {
	n, err := g.body.Read(p)
	if n > 0 {
		g.timer.Reset(downloadStallTimeout)
	}
	return n, err
}

// Stop releases the watchdog; the underlying body keeps its own Close.
func (g *stallGuard) Stop() { g.timer.Stop() }

// aria2ControlPath 返回 aria2c 为某个目标文件留下的控制文件路径（默认 <文件>.aria2）。
func aria2ControlPath(destPath string) string { return destPath + ".aria2" }

// aria2TempControlPath 返回 aria2c 控制文件的中间态路径（默认 <文件>.aria2__temp）。
//
// aria2 正常收尾时把它 rename 成 .aria2 后删除；Windows + aria2 1.37.0 的
// --input-file=-（stdin）模式在进程退出后只留下这个中间态、没有 .aria2，断点续传因此
// 失效（上游 v1.7.9 85fabe1）。它既没有可续传的块映射，预分配出来的等长产物也不可信。
func aria2TempControlPath(destPath string) string { return destPath + ".aria2__temp" }

// hasAria2TempControlFile 报告目标文件旁边是否还有 aria2c 控制文件的中间态。
func hasAria2TempControlFile(destPath string) bool {
	_, err := os.Stat(aria2TempControlPath(destPath))
	return err == nil
}

// hasAria2ControlFile 报告目标文件旁边是否还有 aria2c 控制文件（= 上一次没下完）。
// 中间态 .aria2__temp 同样算「没下完」：Windows + stdin 模式只留它，若只看 .aria2，
// 预分配出来的等长残件会被当成完整文件跳过（上游 v1.7.9 85fabe1）。
func hasAria2ControlFile(destPath string) bool {
	if _, err := os.Stat(aria2ControlPath(destPath)); err == nil {
		return true
	}
	return hasAria2TempControlFile(destPath)
}

// purgeAria2TempResidue 在发现 .aria2__temp 时丢弃不可信的预分配产物与两个控制文件
// （上游 v1.7.9 85fabe1 的 PrepareAria2cTarget 同款）。每个文件都必须尝试删除，用位与
// 语义：不能因为第一个删成功/失败就漏掉后面的。
func purgeAria2TempResidue(destPath string) error {
	ok := true
	for _, stale := range []string{destPath, aria2ControlPath(destPath), aria2TempControlPath(destPath)} {
		if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
			util.LogDebug("清理 aria2 未收尾残留失败: %s: %v", stale, err)
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("aria2c 无法清理未收尾的控制文件残留: %s，已中止下载（请手动删除后重试）", destPath)
	}
	return nil
}

// existingDownloadComplete 判定「磁盘上已有完整文件，可以跳过下载」。
//
// 大小相等只是**必要条件**：aria2c 用「预分配 + 控制文件」续传，中断时磁盘上的文件可能已经
// 等于远端总长，只有 <文件>.aria2（或 Windows + stdin 模式遗留的 .aria2__temp，见
// hasAria2ControlFile）还在才说明它是残的。只看大小会把残件当完整件跳过，后面混流就会拿
// 半个视频去 mux（上游 1.7.4 修的正是这个，v1.7.9 85fabe1 补上 .aria2__temp）。
// 控制文件**保留**给 aria2c 续传。
func existingDownloadComplete(destPath string, remoteSize int64) bool {
	if remoteSize <= 0 {
		return false
	}
	info, err := os.Stat(destPath)
	if err != nil || info.Size() != remoteSize {
		return false
	}
	return !hasAria2ControlFile(destPath)
}

// authoritativeSizeProbeTimeout 是「跳过前复核权威总长」单字节 GET 的独立超时
// （上游 GetAuthoritativeSizeAsync 的 15s CancelAfter）。变量化便于测试收窄/注入。
var authoritativeSizeProbeTimeout = 15 * time.Second

// probeAuthoritativeSize 用 GET Range: bytes=0-0 读取资源的**权威总长**（上游
// GetAuthoritativeSizeAsync）。HEAD 的 Content-Length 可能来自 CDN 缓存/占位，既有产物
// 长度恰好等于该占位值时会被误判为「已完整下载」，把陈旧/截断文件报成成功。
//
// 返回 (0, nil) 表示**无法确认**权威总长（形态被拒/未声明总长/瞬时网络错误）——调用方必须
// 退回纯长度跳过、绝不能删除既有文件；否则对 bytes 0-0/* 或分块响应的源，每次重跑都会误删
// 一份完整文件。只有调用方 ctx 被取消才返回错误（真正的取消必须向上传播）。
func probeAuthoritativeSize(ctx context.Context, url string, cfg DownloadConfig) (int64, error) {
	client := cfg.Client.DownloadClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-0")
	if needsBilibiliReferer(url) {
		req.Header.Set("Referer", "https://www.bilibili.com")
	}
	req.Header.Set("User-Agent", cfg.userAgent())

	probeCtx, cancel := context.WithTimeout(ctx, authoritativeSizeProbeTimeout)
	defer cancel()
	resp, err := client.Do(req.WithContext(probeCtx))
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		util.LogDebug("权威大小复核失败，退回长度跳过: %v", err)
		return 0, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		util.LogDebug("权威大小复核被拒（HTTP %d），退回长度跳过", resp.StatusCode)
		return 0, nil
	}
	// 206 的 Content-Range 尾段是权威总长；缺尾段（bytes 0-0/*）无法确认。
	if total := rangeTotal(resp.Header.Get("Content-Range")); total > 0 {
		return total, nil
	}
	// 服务器忽略 Range 返回 200：Content-Length 是完整响应的权威总长。
	// 206 部分响应的 Content-Length 只是分片长度（bytes 0-0 时是 1），绝不能当总长。
	if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
		return resp.ContentLength, nil
	}
	util.LogDebug("权威大小复核未声明资源总长，退回长度跳过")
	return 0, nil
}

// verifyExistingTarget 在「目标已存在且长度 == 探测 size」时复核探测 size 是否可信
// （上游 VerifyExistingTargetAsync / D-7）。返回 trustworthy=true 表示可以跳过下载；
// 只有权威总长**已知且与探测不符**时才删除既有产物与续传清单，并返回权威总长供调用方继续
// 下载——"无法确认"绝不删除文件。
func verifyExistingTarget(ctx context.Context, url, destPath string, probedSize int64, cfg DownloadConfig) (bool, int64, error) {
	known, err := probeAuthoritativeSize(ctx, url, cfg)
	if err != nil {
		return false, probedSize, err
	}
	if known <= 0 || known == probedSize {
		return true, probedSize, nil
	}
	util.LogDebug("探测大小(%d)与权威大小(%d)不符，既有文件不可信，删除后完整重下", probedSize, known)
	if rmErr := os.Remove(destPath); rmErr != nil && !os.IsNotExist(rmErr) {
		util.LogDebug("删除不可信产物失败: %v", rmErr)
	}
	// 续传清单一并删掉：旧前缀对应的资源已被证伪，留着只会在下次被误当续传素材。
	if rmErr := os.Remove(destPath + ".tmp.meta"); rmErr != nil && !os.IsNotExist(rmErr) {
		util.LogDebug("删除续传清单失败: %v", rmErr)
	}
	return false, known, nil
}

// cleanupResidue 在「产物已完整、跳过下载」时回收各模式遗留的中间文件（t89，t82 评估 ③）。
//
// 删：
//   - dest.tmp（单线程下载的断点文件）；
//   - dest.tmp.meta（单线程续传清单，singleDownload 的 metaPath = tmp + ".meta"）；
//   - 多线程分片（3.2.0 D-8 命名 00000_<stem>.vclip/.aclip）与轨道续传清单；
//   - 旧命名 dest.NNN.vclip（3.1.x 及更早，仅匹配「数字+vclip」形态）；
//   - dest.dec（DRM 解密的唯一临时件）；
//   - dest.merging（多线程合并临时件，硬杀/断电时来不及 rename）；
//   - dest.segs（live 分段根目录）——**仅当它是空目录**。
//
// 不删：
//   - dest.aria2 / dest.aria2__temp：它们的存在本身就说明「上次没下完」，
//     existingDownloadComplete 会判未完成，这个分支根本走不到；.aria2 留着给 aria2c
//     续传（t68），.aria2__temp 没有块映射、不可续传，由 aria2c 路径丢弃重下或成功后的
//     removeStaleAria2Control 回收（上游 v1.7.9 85fabe1）；
//   - live 的会话目录 dest.segs/session-*：里面有分段，可能是用户唯一的恢复副本
//     （live.go 的 staleSessions 只告警不删，这里保持一致——只在根目录空了才收掉它）。
func cleanupResidue(destPath string) {
	removeIfExists := func(p string) {
		if err := os.Remove(p); err == nil {
			util.LogDebug("已清理残留: %s", p)
		}
	}
	removeIfExists(destPath + ".tmp")
	removeIfExists(destPath + ".tmp.meta")
	removeIfExists(destPath + ".dec")
	removeIfExists(destPath + ".merging")

	// 多线程分片与轨道清单（3.2.0 命名）：视频与音频 stem 相同，按扩展名精确匹配各自分片。
	removeTrackClips(destPath)

	// 旧命名分片：精确匹配 <base>.<数字>.vclip，避免误删同目录下的同名兄弟文件。
	dir := filepath.Dir(destPath)
	base := filepath.Base(destPath)
	if entries, err := os.ReadDir(dir); err == nil {
		prefix := base + "."
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".vclip") {
				continue
			}
			mid := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".vclip")
			if mid != "" && isAllDigits(mid) {
				removeIfExists(filepath.Join(dir, name))
			}
		}
	}

	// live 分段根目录：只在空目录时收掉（会话目录里的分段不碰）。
	if entries, err := os.ReadDir(destPath + ".segs"); err == nil && len(entries) == 0 {
		removeIfExists(destPath + ".segs")
	}
}

// removeTrackClips 删除某个目标路径的多线程分片与轨道续传清单（3.2.0 D-8 命名）。
//
// 只认「5 位数字_<stem><.vclip|.aclip>」与首分片旁车清单：视频 xxx.mp4 与音频 xxx.m4a 的
// stem 相同，必须按扩展名区分，否则清理视频残留会误删音频轨可续传的分片。旧命名
// <dest>.<数字>.vclip 的地址形态不同，由 cleanupResidue 的旧前缀循环单独回收（不迁移）。
func removeTrackClips(destPath string) {
	dir := filepath.Dir(destPath)
	ext := filepath.Ext(destPath)
	stem := strings.TrimSuffix(filepath.Base(destPath), ext)
	clipExt := clipExtForTrack(destPath)
	const prefixLen = 5
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, clipExt) {
				continue
			}
			body := strings.TrimSuffix(name, clipExt)
			if len(body) != prefixLen+1+len(stem) || body[prefixLen] != '_' ||
				!isAllDigits(body[:prefixLen]) || !strings.HasSuffix(body, stem) {
				continue
			}
			if err := os.Remove(filepath.Join(dir, name)); err == nil {
				util.LogDebug("已清理残留: %s", name)
			}
		}
	}
	if manifest := trackManifestPath(destPath); os.Remove(manifest) == nil {
		util.LogDebug("已清理残留: %s", manifest)
	}
}

// CleanupProductResidues 在「产物已完整、跳过下载」时回收**产物级**的混流临时文件。
//
// 混流临时件由 workflow 写成 <base>.muxing-<UnixNano><ext>（成功即 rename，失败即删）；
// 进程被硬杀（SIGKILL）/断电时这次删除来不及发生，而下次重跑走「已存在, 跳过下载」分支
// 根本不会再执行混流代码——垃圾就永久留在产物目录（upstream 1.7.5 补的 .merging 清理同款）。
// 只认「<base>.muxing-<纯数字><ext>」这一种形态，避免误删同目录下的同名兄弟文件。
func CleanupProductResidues(productPath string) {
	ext := filepath.Ext(productPath)
	dir := filepath.Dir(productPath)
	base := strings.TrimSuffix(filepath.Base(productPath), ext)
	prefix := base + ".muxing-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ext) {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ext)
		if mid == "" || !isAllDigits(mid) {
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err == nil {
			util.LogDebug("已清理残留: %s", path)
		}
	}
}

// isAllDigits 报告 s 是否非空且全部是 ASCII 数字（用于精确匹配分片/混流临时名的序号段）。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// removeStaleAria2Control 在**非 aria2c** 路径成功落盘之后清掉遗留的 aria2 控制文件。
//
// 为什么要清：控制文件是「还有东西可以续」的凭证。文件已经被我们完整重写之后它就成了谎言——
// 留着会让下一次判断永远按「未完成」处理（白重下），也会诱导 aria2c 拿旧偏移去续一个内容
// 已经换了的文件。aria2c 自己的下载路径不调用它（续传凭证归 aria2c 自己管理）。
//
// 要清**两种**：有块映射、可续传的 .aria2，以及 Windows + stdin 模式遗留、没有块映射的
// .aria2__temp（上游 v1.7.9 85fabe1；留着会让下一次永远按未完成处理）。
func removeStaleAria2Control(destPath string) {
	for _, control := range []string{aria2ControlPath(destPath), aria2TempControlPath(destPath)} {
		if err := os.Remove(control); err == nil {
			util.LogDebug("已清理遗留的 aria2 控制文件: %s", control)
		}
	}
}

func DownloadFile(ctx context.Context, url, destPath string, cfg DownloadConfig) error {
	if cfg.UseAria2c {
		util.LogDebug("Start downloading: %s", util.MaskUrl(url))
		return downloadWithAria2c(ctx, url, destPath, cfg)
	}

	// Force-http replacement: gated by the option, mcdn excluded (upstream).
	url = forceHTTPIfNeeded(url, cfg.ForceHTTP)

	// 上游 DownloadFileCoreAsync / MultiThreadDownloadCoreAsync 都以脱敏 URL 打这一行
	// （每文件一次）。本仓此前完全没有：用户报「404 概率高」时，日志里既看不出是哪台
	// host、也看不出哪条路径——「强制替换到镜像后 404」这种最常见的解释因此无法证实。
	util.LogDebug("Start downloading: %s", util.MaskUrl(url))

	multi := cfg.MultiThread
	if multi && strings.Contains(url, "-cmcc-") {
		util.LogWarn("检测到cmcc域名cdn, 已经禁用多线程")
		multi = false
	}

	pr, err := probeFile(ctx, url, cfg)
	if err == nil && pr.size > 0 && existingDownloadComplete(destPath, pr.size) {
		// 上游 D-7（v1.7.12 Q7）：HEAD 长度可能来自 CDN 缓存/占位，等长陈旧文件会被误判为
		// 已完整。跳过前用 GET bytes=0-0 复核权威总长；只有**确认不符**才删文件重下，
		// 复核失败/未知总长退回纯长度跳过（绝不误删有效文件）。
		trustworthy, known, verifyErr := verifyExistingTarget(ctx, url, destPath, pr.size, cfg)
		if verifyErr != nil {
			return verifyErr
		}
		if trustworthy {
			util.Log("%s 已存在, 跳过下载...", destPath)
			// t89（t82 评估 ③）：产物已完整时顺手回收各模式遗留的中间文件，避免磁盘垃圾与
			// 「下次又续到旧前缀」的困惑。**不删** dest.aria2（它存在就说明未完成，跳过分支根本
			// 走不到这里），**不删** live 的会话目录（可能是用户唯一的恢复副本）。
			cleanupResidue(destPath)
			return nil
		}
		// 权威总长与探测值不符：既有产物已在上一步删除，按权威总长继续走下载路径。
		pr.size = known
	}
	// 走到这里说明要么没有本地文件、要么大小不符、要么大小相符但旁边还有 aria2 控制文件
	// （= 预分配出来的残件）。后一种情况必须走下载：交给 aria2c 续传，或由单/多线程从头覆盖。
	if err == nil && pr.size > 0 && hasAria2ControlFile(destPath) {
		util.LogWarn("%s 大小已等于远端总长，但仍存在 aria2 控制文件，按**未完成**处理（续传或重下）", destPath)
	}

	if multi && pr.ranges && pr.size > int64(cfg.segmentSize())*1024*1024 {
		err := multiThreadDownload(ctx, url, destPath, pr, cfg)
		if err == ErrRangeNotSupported {
			util.LogWarn("服务器可能并不支持多线程下载, 请使用 --multi-thread false")
			if err := singleDownload(ctx, url, destPath, pr, cfg); err != nil {
				return err
			}
			removeStaleAria2Control(destPath)
			return nil
		}
		if err != nil {
			return err
		}
		removeStaleAria2Control(destPath)
		return nil
	}
	if err := singleDownload(ctx, url, destPath, pr, cfg); err != nil {
		return err
	}
	removeStaleAria2Control(destPath)
	return nil
}

// forceHTTPIfNeeded downgrades https to http only when the option is enabled
// (upstream: default off; .mcdn.bilivideo.cn never downgraded).
func forceHTTPIfNeeded(url string, force bool) string {
	if !force {
		return url
	}
	if strings.Contains(url, ".mcdn.bilivideo.cn:") {
		return url
	}
	return strings.Replace(url, "https:", "http:", 1)
}

// needsBilibiliReferer mirrors upstream BBDownDownloadUtil: app/TV 平台
// (platform=android*) 的下载 URL 不能携带 Referer，否则 CDN 返回 403；
// web (pc) URL 则必须携带。
func needsBilibiliReferer(url string) bool {
	return !strings.Contains(url, "platform=android_tv_yst") && !strings.Contains(url, "platform=android")
}

// probeKind 是体积探测请求的形态，按上游 SizeProbeOrder 的顺序尝试：
// HEAD → GET Range: bytes=0-0 → 不带 Range 的 GET。
//
// 背景（上游 v1.7.12 Q1）：海外源 upos-hz-mirrorakam.akamaized.net 只接受闭区间 Range，
// HEAD、无 Range 的 GET、开放区间一律 403；镜像 upos-sz-mirrorcosov 对 HEAD/无 Range GET
// 返回 567。旧实现只发 HEAD，非 2xx 直接判探测失败——「替换 host 失败后回退原地址」因此
// 永远走不通（回退路径也要重新探测）。
type probeKind int

const (
	probeByHead probeKind = iota
	probeByRangedGet
	probeByPlainGet
)

func (k probeKind) String() string {
	switch k {
	case probeByHead:
		return "HEAD"
	case probeByRangedGet:
		return "GET Range: bytes=0-0"
	default:
		return "GET"
	}
}

// probeTotalSize 从探测响应读取资源总长（上游 ReadProbeTotalSize）：206 只认
// Content-Range 尾段——其 Content-Length 只是分片长度（bytes=0-0 时是 1），绝不能当总长；
// 200/HEAD 用 Content-Length。无法确认时返回 <=0。
func probeTotalSize(status int, header http.Header, contentLength int64) int64 {
	if status == http.StatusPartialContent {
		return rangeTotal(header.Get("Content-Range"))
	}
	return contentLength
}

// probeFile 按三种形态依次探测资源总长、Range 能力与资源校验器（上游
// GetFileSizeAndHeadersAsync）：HEAD 优先（不传输响应体，连接可直接回池）；HEAD 被拒或
// 未声明长度时回退 GET Range: bytes=0-0（总长取 206 Content-Range 尾段）；最后才是不带
// Range 的 GET（总长取 Content-Length）。三形态全被拒才判探测失败，错误沿用最后一种形态
// 的原因（便于定位是哪一步全灭了）。
func probeFile(ctx context.Context, url string, cfg DownloadConfig) (probeResult, error) {
	pr := probeResult{}
	client := cfg.Client.DownloadClient()
	var lastErr error
	for i := 0; i < 3; i++ {
		kind := probeKind(i)
		method := http.MethodGet
		if kind == probeByHead {
			method = http.MethodHead
		}
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			return pr, err
		}
		if kind == probeByRangedGet {
			req.Header.Set("Range", "bytes=0-0")
		}
		if needsBilibiliReferer(url) {
			req.Header.Set("Referer", "https://www.bilibili.com")
		}
		req.Header.Set("User-Agent", cfg.userAgent())

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || i == 2 {
				return pr, err
			}
			util.LogDebug("%s 探测失败（%v），改用下一种探测", kind, err)
			continue
		}
		size := probeTotalSize(resp.StatusCode, resp.Header, resp.ContentLength)
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			resp.Body.Close()
			lastErr = fmt.Errorf("%s 探测失败: HTTP %d", kind, resp.StatusCode)
			if ctx.Err() != nil || i == 2 {
				return pr, lastErr
			}
			util.LogDebug("%s 探测被拒（HTTP %d），改用下一种探测", kind, resp.StatusCode)
			continue
		}
		etag := resp.Header.Get("ETag")
		lastModified := resp.Header.Get("Last-Modified")
		// 206 本身已证明 Range 可用；HEAD/200 只能看 Accept-Ranges。
		ranges := resp.StatusCode == http.StatusPartialContent ||
			strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
		resp.Body.Close()
		if size <= 0 && i < 2 {
			// 未声明长度（部分 CDN 对 HEAD 不给 Content-Length；Content-Range 为 bytes 0-0/*）：
			// 换下一种探测；最后一种仍未知时按 0（未知）返回，交下载路径处理。
			util.LogDebug("%s 探测未声明资源总长，改用下一种探测", kind)
			continue
		}
		pr.size = size
		pr.ranges = ranges
		pr.etag = etag
		pr.lastModified = lastModified
		return pr, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("无法探测资源大小")
	}
	return pr, lastErr
}

// singleDownload downloads with resume support: partial data goes to dest+".tmp"
// and is renamed on success. An existing .tmp is resumed via Range only when a
// sidecar manifest proves the remote resource identity matches, otherwise the
// stale prefix is discarded (upstream resume-manifest semantics).
func singleDownload(ctx context.Context, url, destPath string, pr probeResult, cfg DownloadConfig) error {
	// 逐字节进度观察者（serve 的 SSE 数据源）随 ctx 进来，不落 DownloadConfig：
	// 先取一次，nil 表示没装——下面的进度门槛与渲染路径都保持与改前一致。
	// 身份绑定：本件产物的路径。同一文件续传/重试拿同一个身份，上层据此累计任务级字节。
	observer := progressObserverFor(ctx, destPath)

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := destPath + ".tmp"
	metaPath := tmp + ".meta"

	readManifest := func() (resumeManifest, bool) {
		var m resumeManifest
		data, err := os.ReadFile(metaPath)
		if err != nil || json.Unmarshal(data, &m) != nil {
			return m, false
		}
		return m, true
	}

	// 身份比对用**稳定身份**（上游 v1.6.20 起）：签名参数每次刷新，比完整 URL 会让同一资源
	// 永远无法续传——B 站每次解析都会换 deadline/sign/trid/upsig。
	currentIdentity := stableResourceIdentity(url)
	identityMatches := func(m resumeManifest) bool {
		return manifestMatchesProbe(m, currentIdentity, pr.size, pr.etag, pr.lastModified)
	}

	// 声明长度未知（HEAD 不被支持/没带 Content-Length）时，磁盘上的旧 .tmp 无从校验：从 0 写入
	// 会把上一次的尾部留在产物里——新资源比旧 .tmp 短时，产物比本次实际写入的字节还长，末尾是
	// 上一份资源的残留。--skip-mux 保留原始轨道时这个文件就是交付物，没有任何下游环节能发现它。
	if pr.size <= 0 {
		if fileSizeOrZero(tmp) > 0 {
			util.LogDebug("断点续传: 服务器未声明长度, 丢弃无法校验的临时文件")
		}
		os.Remove(tmp)
		os.Remove(metaPath)
	}

	// 续传判定必须基于**上一轮进程**留下的清单：下面的下载循环会在首字节前把清单改写成本次
	// 探测值。若先写后读，比较永远对着自己——身份/校验器校验形同虚设（本仓 3.1.2 及更早的
	// 缺陷；上游 PrepareSingleThreadTargetAsync 先读旧清单做决策，下载前才写新清单）。
	previousManifest, hadPreviousManifest := readManifest()

	lastErr := fmt.Errorf("download failed")
	// 候选链：主地址在前，替换前的原地址与 playurl 的 backup_url 依次在后（本仓有意差异，§4.33）。
	// 换候选的触发条件见 planTrackRetry：404、网络/传输失败，以及 5xx（镜像 567 等临时故障换回
	// 原地址可能恢复，上游 v1.7.12 Q4 实测）；只有链上还有候选时才换。
	// 每个候选至少出场一次，所以尝试次数取 max(--retry-count, 候选数)。
	chain := cfg.candidateChain(url)
	attempts := candidateAttempts(chain, cfg.retryCount())
	cur := 0
	// 闭区间首请求（上游 v1.7.12 Q2）：总长已知时发 bytes=N-(total-1)——海外源
	// akamaized.net 拒绝开放区间 bytes=N-（403）。206 未声明总长时降级为开放区间重来一次；
	// 206 的权威总长与探测不符时按权威总长修正一次。这两种重来都**不消耗 --retry-count**
	// （上游 MissingRangeTotalException / RemoteSizeMismatchException 的 catch 不递增 retry），
	// 否则 --retry-count 1 时修正后没有剩余下载机会。循环改成手动递增 attempt 以表达这一点。
	useClosedRange := true
	sizeRepaired := false
	for attempt := 0; attempt < attempts; {
		activeURL := chain[cur]

		var offset int64
		var ifRange string
		if pr.size > 0 {
			if info, err := os.Stat(tmp); err == nil {
				// 首个 attempt 用上一轮进程留下的清单判定（此时尚未被本次探测值覆盖）；
				// 同一次运行内的重试读本次写下的清单（描述当前资源的部分前缀）。
				m, ok := previousManifest, hadPreviousManifest
				if attempt > 0 {
					m, ok = readManifest()
				}
				trusted := ok && identityMatches(m)
				switch {
				case info.Size() == pr.size && trusted:
					// Complete temp file with matching identity: adopt it.
					util.LogDebug("断点续传: 检测到已完整下载的临时文件且资源身份一致, 直接移动")
					if err := os.Rename(tmp, destPath); err != nil {
						return err
					}
					os.Remove(metaPath)
					return nil
				case info.Size() > 0 && info.Size() < pr.size && trusted:
					offset = info.Size()
					// RFC 7233 forbids weak validators in If-Range; fall back to
					// Last-Modified so the server can still confirm the prefix.
					ifRange = selectIfRange(m.ETag, m.LastModified)
					util.LogDebug("断点续传: 从现有临时文件 %d 字节处继续（资源身份一致）", offset)
				case !trusted || info.Size() > pr.size:
					// Stale prefix / changed resource / oversized tmp: discard.
					util.LogDebug("断点续传: 临时文件资源身份不可信, 删除后完整重下")
					os.Remove(tmp)
					os.Remove(metaPath)
				}
			}
		}

		// Write the manifest BEFORE the first byte: an interrupted .tmp must carry a
		// manifest or the next run cannot trust it and has to redownload.
		{
			m := resumeManifest{Identity: currentIdentity, URL: url, Size: pr.size, ETag: pr.etag, LastModified: pr.lastModified}
			if data, err := json.Marshal(m); err == nil {
				os.WriteFile(metaPath, data, 0o644)
			}
		}

		err := func() error {
			client := cfg.Client.DownloadClient()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, activeURL, nil)
			if err != nil {
				return err
			}
			if needsBilibiliReferer(activeURL) {
				req.Header.Set("Referer", "https://www.bilibili.com")
			}
			req.Header.Set("User-Agent", cfg.userAgent())
			if cfg.Cookie != "" {
				req.Header.Set("Cookie", cfg.Cookie)
			}
			if pr.size > 0 && useClosedRange {
				// 闭区间：bytes=N-(total-1)。续传时 N 是本地已就位的前缀长度；总长未知
				// （pr.size<=0）不发 Range，保持整文件 GET 的既有语义。
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, pr.size-1))
			} else if offset > 0 || !useClosedRange {
				// 续传偏移，或闭区间 206 未声明总长后的降级：发开放区间 bytes=N-。
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			}
			if offset > 0 && ifRange != "" {
				// Let the server confirm the local prefix still belongs to this
				// resource; a 200/412 response makes us restart/rewrite below.
				req.Header.Set("If-Range", ifRange)
			}

			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()

			switch {
			case resp.StatusCode == http.StatusPartialContent:
				contentRange := resp.Header.Get("Content-Range")
				// 有界 Range 信任（上游 v1.7.12 Q3）：Content-Range 的起始必须等于我们请求的偏移。
				// 旧行为在偏移不符时静默把 offset 归零继续写——服务器若把偏移 400 起的字节当成
				// 从 0 开始的响应体返回，本地长度恰好匹配，就会把错位内容当成功交付。这里丢弃
				// 本地内容并按可重试错处理（retryClassOther，沿用退避重试）。
				if got := rangeStart(contentRange); got != offset {
					if err := discardLocalPrefix(tmp); err != nil {
						return err
					}
					return &rangeOffsetMismatchError{requested: offset, actual: got}
				}
				total := rangeTotal(contentRange)
				// 闭区间由探测总长划定；206 没声明尾段（bytes N-M/*）时无法确认总长，改用
				// 开放区间重来一次（不读响应体，直接由调用方重试；上游 MissingRangeTotalException）。
				if pr.size > 0 && useClosedRange && total <= 0 {
					return errMissingClosedRangeTotal
				}
				// 206 尾段是权威总长：与探测值不符说明 HEAD 拿到的是缓存/占位长度。丢弃本地内容、
				// 按权威总长重来一次（上游 RemoteSizeMismatchException，不消耗 --retry-count）。
				if pr.size > 0 && total > 0 && total != pr.size {
					if err := discardLocalPrefix(tmp); err != nil {
						return err
					}
					return &remoteSizeMismatchError{expected: pr.size, actual: total}
				}
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				// Full body (no range support or If-Range mismatch): restart.
				offset = 0
				if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
					return err
				}
			default:
				return newHTTPStatusError(resp.StatusCode, "download failed")
			}

			out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			defer out.Close()
			if _, err := out.Seek(offset, io.SeekStart); err != nil {
				return err
			}

			guard := newStallGuard(resp.Body, downloadStallTimeout)
			defer guard.Stop()
			// 小于 1MiB 的辅助资源（封面/字幕等）不显示进度条：它们在百毫秒内完成，
			// 进度条只会留下一行 100% 噪声。--progress-json 与观察者不看终端、也不看大小——
			// 它们正是给 GUI/自动化/SSE 消费的，每个文件都该有事件（含收尾帧）。
			// 尺寸门槛优先看 HEAD 探测；探测失败（pr.size=0）时回退到本次响应自报的
			// Content-Length——探测失败不等于下载失败，进度条不能跟着一起消失（整页重试
			// 的续轮里 HEAD 更容易先吃到 412/超时，用户看到的就是「重试时不显示进度条」）。
			withProgress := resp.ContentLength > 0 &&
				(progressJSONEnabled.Load() || observer != nil || (isTerminalOut() && (pr.size >= 1<<20 || resp.ContentLength >= 1<<20)))
			// 观察者还多覆盖一种情况：响应没声明长度（chunked / 无 Content-Length）。
			// 终端与 JSON 的既有门槛不变，观察者照收事件、Total 报 0（未知）或由 HEAD
			// 探测到的整份长度推出本次剩余。
			if resp.ContentLength <= 0 && observer != nil {
				withProgress = true
			}
			if !withProgress {
				_, err = io.Copy(out, guard)
				return err
			}
			// 终端进度条、JSON 事件与观察者共用一个读取器与一套口径：total 是本次响应的
			// **剩余**长度，base=offset 是磁盘上已就位的字节数。曾经终端那条忘了设 base，
			// 于是同一次续传里百分比按 current/total、x/y 却按 (base+current)/total。
			remaining := resp.ContentLength
			if remaining < 0 {
				remaining = 0
				if pr.size > offset {
					remaining = pr.size - offset
				}
			}
			pr2 := newProgressReader(guard, remaining, observer)
			pr2.base = offset
			pr2.cursor = cfg.ProgressCursor
			defer pr2.Close()
			_, err = io.Copy(out, pr2)
			return err
		}()
		// Verify the final length before adopting the file.
		if err == nil && pr.size > 0 {
			if info, statErr := os.Stat(tmp); statErr != nil || info.Size() != pr.size {
				err = fmt.Errorf("下载产物长度(%d)与服务器声明(%d)不符", fileSizeOrZero(tmp), pr.size)
			}
		}
		if err == nil {
			if renameErr := os.Rename(tmp, destPath); renameErr != nil {
				return renameErr
			}
			os.Remove(metaPath)
			return nil
		}

		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// 闭区间降级 / 权威总长修正都不消耗 --retry-count：同一次尝试内重来，attempt 不递增。
		if errors.Is(err, errMissingClosedRangeTotal) {
			useClosedRange = false
			util.LogDebug("闭区间响应未声明资源总长，改用开放区间下载")
			continue
		}
		var sizeMismatch *remoteSizeMismatchError
		if errors.As(err, &sizeMismatch) {
			if sizeRepaired {
				// 同一下载只按权威总长修正一次：再次不符说明远端声明本身不稳定，按失败返回。
				return err
			}
			sizeRepaired = true
			pr.size = sizeMismatch.actual
			util.LogDebug("Content-Range 总长与探测大小不符，已按权威总长(%d)继续下载", pr.size)
			continue
		}
		// 分类重试策略（见 retry_policy.go）：确定性失败立刻放弃；412 只在成功轮换自动 UA
		// 之后才重试；网络/404 有候选就立刻换地址，没有候选时才退避（网络短退避、404 沿用阶梯）。
		plan := planTrackRetry(err, attempt, len(chain)-cur, cfg.retryDelay())
		if !plan.Retry {
			util.LogDebug("下载失败（%s，不再重试）: %v", plan.Class, err)
			break
		}
		if attempt+1 >= attempts {
			break // 阶梯用尽：不要再轮换 UA / 换候选（那些只对"下一次尝试"有意义）
		}
		if plan.NeedsUARotation && !cfg.rotateUserAgentFor412() {
			util.LogDebug("下载被风控拦截(412)，但 UA 为显式指定、无法轮换，不再重试: %v", err)
			break
		}
		if plan.SwitchCandidate {
			cur++
			util.LogWarn("%s，改用候选地址重试: %s", candidateSwitchReason(err), util.MaskUrl(chain[cur]))
		}
		retryNumber := attempt + 1
		// 手动递增：上面的降级/修正 continue 路径不经过这里，因此不消耗 --retry-count。
		attempt++
		if plan.Backoff <= 0 {
			continue
		}
		// 轨道级重试（上游 BBDownDownloadUtil.DownloadFileCoreAsync）记 Debug：
		// 终端默认只该看到页面级那条 Warn。两级此前用同一句话，日志读起来像
		// 「3×3=9 次连续重试」——用户实测就是这么被绕进去的。
		util.LogDebug("下载失败(%s，第%d次重试, %dms后): %v", plan.Class, retryNumber, plan.Backoff.Milliseconds(), lastErr)
		if !sleepCtx(ctx, plan.Backoff) {
			return ctx.Err()
		}
	}
	return lastErr
}

// fileSizeOrZero returns the size of a file, or 0 on error.
func fileSizeOrZero(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// rangeTotal 解析 Content-Range 声明的资源总长（"bytes N-M/S" 的 S），未知返回 -1。
// 它是**权威总长**：HEAD 的 Content-Length 可能来自缓存/占位，206 的 S 是这次真正要给的
// 那份内容的总长——两者不一致说明对象已经换了，产物不可信（上游 RemoteSizeMismatchException）。
func rangeTotal(contentRange string) int64 {
	idx := strings.Index(contentRange, "/")
	if idx < 0 {
		return -1
	}
	total := strings.TrimSpace(contentRange[idx+1:])
	if total == "" || total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// rangeStart parses the start offset from a Content-Range header ("bytes N-M/S").
func rangeStart(contentRange string) int64 {
	if contentRange == "" {
		return -1
	}
	rest := strings.TrimPrefix(strings.ToLower(contentRange), "bytes ")
	if idx := strings.Index(rest, "-"); idx > 0 {
		if n, err := strconv.ParseInt(rest[:idx], 10, 64); err == nil {
			return n
		}
	}
	return -1
}

// errMissingClosedRangeTotal：闭区间响应没有 Content-Range 尾段（bytes N-M/*），无法确认资源
// 总长。调用方据此降级为开放区间重来一次，且不消耗 --retry-count（上游 MissingRangeTotalException）。
var errMissingClosedRangeTotal = errors.New("闭区间响应未声明资源总长")

// remoteSizeMismatchError：206 的权威总长（Content-Range 尾段）与探测总长不符。调用方据此
// 按权威总长修正一次并丢弃本地内容（上游 RemoteSizeMismatchException）。
type remoteSizeMismatchError struct {
	expected int64
	actual   int64
}

func (e *remoteSizeMismatchError) Error() string {
	return fmt.Sprintf("服务器两次声明的长度不一致：HEAD 探测 %d 字节，Range 响应 %d 字节", e.expected, e.actual)
}

// rangeOffsetMismatchError：206 的 Content-Range 起始≠请求偏移，响应体对应的区间不可信。
// 按可重试错处理（retryClassOther），本地内容已丢弃（上游 DownloadTransportException 语义）。
type rangeOffsetMismatchError struct {
	requested int64
	actual    int64
}

func (e *rangeOffsetMismatchError) Error() string {
	return fmt.Sprintf("Content-Range 起始偏移(%d)与请求偏移(%d)不符，远端内容已变化或服务器行为异常，已丢弃本地内容并重新下载", e.actual, e.requested)
}

// discardLocalPrefix 清空 .tmp 的本地前缀（上游 SetLength(0)）：偏移错位或权威总长修正时，
// 本地已就位的内容一律不可信；文件不存在视为已丢弃。
func discardLocalPrefix(tmp string) error {
	if err := os.Truncate(tmp, 0); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// selectIfRange picks the validator for an If-Range header (upstream
// BBDownDownloadUtil.SelectIfRange): a strong ETag wins; a weak ETag
// ("W/...") is forbidden by RFC 7233 and falls back to Last-Modified; with
// neither, no If-Range is sent and the 200/206 response decides.
func selectIfRange(etag, lastModified string) string {
	if e := strings.TrimSpace(etag); e != "" && !strings.HasPrefix(e, "W/") && !strings.HasPrefix(e, "w/") {
		return e
	}
	if lm := strings.TrimSpace(lastModified); lm != "" {
		return lm
	}
	return ""
}

// shardGroup 管理一次多线程下载的分片生命周期（t89，t82 评估 ②）：
// **首次**分片失败时取消其余在途分片，同时保留最初的失败原因（调用方最终看到的必须是它，
// 而不是后面那堆 context.Canceled）。
//
// 为什么做成类型：取消与「保留原始错误」的语义要能被确定性用例钉住——用真服务器观察
// 取消传播会受平台/时序影响（本机实测 handler 侧观察不稳定），机制层用纯逻辑测才可靠。
type shardGroup struct {
	mu     sync.Mutex
	first  error
	cancel context.CancelFunc
}

// newShardGroup 从父 ctx 派生可取消的 runCtx；调用方负责在结束时 cancel（defer）。
func newShardGroup(parent context.Context) (*shardGroup, context.Context) {
	ctx, cancel := context.WithCancel(parent)
	return &shardGroup{cancel: cancel}, ctx
}

// record 记录一次分片失败：只有**第一个**错误会被保留，并在那一刻取消其余在途分片。
// 返回是否为首个错误（调用方据此决定是否打印/计数）。
func (g *shardGroup) record(err error) bool {
	g.mu.Lock()
	first := g.first == nil
	if first {
		g.first = err
	}
	g.mu.Unlock()
	if first {
		g.cancel()
	}
	return first
}

// err 返回首个错误（没有则 nil）。
func (g *shardGroup) err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.first
}

// multiThreadDownload downloads segments concurrently, validates range responses
// and falls back to single-threaded download when the server ignores Range.
//
// 3.2.0 C（上游 v1.7.12 Q5/Q6）：分片按 00000_<stem>.vclip/.aclip 命名；轨道级续传清单挂在
// 首分片名下并在下载前写入；存在任意旧分片时先用清单校验资源身份与分片布局（segmentSize），
// 不符就一次性清空重下；已完整分片跳过并计入进度，部分分片从已落盘长度之后续传；每个分片
// 请求带 If-Range，服务器回 200 表示对象已换——整轨清空后按可重试错返回。
//
// 3.2.0 D（上游 v1.7.12 Q8）：分片 206 的 Content-Range 尾段声明了与 HEAD 探测不同的权威总长时，
// 按权威总长重新规划一次（第二次仍不一致则报错）；合并先写 dest.merging、按权威总长核对长度、
// 再 rename 原子替换成品，失败删 .merging 并保留分片；成功后只清本次分片列表（不扫目录）。
func multiThreadDownload(ctx context.Context, url, destPath string, pr probeResult, cfg DownloadConfig) error {
	size := pr.size
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	identity := stableResourceIdentity(url)
	// 尺寸错位重切分（上游 v1.7.12 Q8 / 设计 D-4）：某个分片的 206 Content-Range 尾段声明了与
	// HEAD 探测不同的权威总长时，说明探测值不可信（CDN 缓存/占位长度）。按权威总长重新规划布局
	// 只允许一次——第二次仍不一致说明服务器前后矛盾，继续重切分只会无限重下，必须报错。
	var clipPaths []string
	for sizeAttempt := 0; ; sizeAttempt++ {
		segSize := planSegmentBytes(size, cfg)
		clips := planClips(size, segSize)
		clipPaths = make([]string, len(clips))
		for i, c := range clips {
			clipPaths[i] = clipPath(destPath, c.idx)
		}

		// 轨道级续传清单（上游 v1.7.12 Q6）：挂在首分片名下，记录整条轨道的身份、总长、分片布局
		// （segmentSize）与校验器。分片由同一 URL 切出，身份不符（1080P→720P / AVC→HEVC）时若只按
		// 「分片长度够」复用，长度相同的前缀会被拼进新资源；调整 --thread-segment-size 后旧分片的
		// 偏移语义也会整体错位——所以 segmentSize 必须参与比对。
		segSizeBytes := clips[0].to - clips[0].from + 1
		manifestPath := trackManifestPath(destPath)
		ifRange := selectIfRange(pr.etag, pr.lastModified)

		// 中断可能只留下后续分片（首分片还没开始），所以「任一存在」就要校验；缺清单/损坏/身份或
		// 布局不符都按不可信处理，一次性清空全部分片，避免把旧资源的前缀拼进新资源。
		anyExisting := false
		for _, p := range clipPaths {
			if _, err := os.Stat(p); err == nil {
				anyExisting = true
				break
			}
		}
		if anyExisting {
			if m, ok := readTrackManifest(manifestPath); !ok ||
				!trackManifestMatches(m, identity, size, segSizeBytes, pr.etag, pr.lastModified) {
				util.LogDebug("多线程: 轨道分片资源身份不可信，删除全部分片后完整重下")
				removeTrackClips(destPath)
			}
		}
		// 下载第一片之前写清单：真正被中断时清单已落盘，下次才能确认已有分片的身份与布局。
		writeTrackManifest(manifestPath, resumeManifest{
			Identity:     identity,
			URL:          url,
			Size:         size,
			ETag:         pr.etag,
			LastModified: pr.lastModified,
			SegmentSize:  segSizeBytes,
		})

		// 逐字节进度观察者（serve 的 SSE 数据源）随 ctx 进来，与单线程路径同一契约；
		// 身份绑定在 destPath 上：分片聚合帧与单线程帧在服务端是同一个「文件」（同一条身份）。
		observer := progressObserverFor(ctx, destPath)

		// 进度按「分片累计字节」实时聚合（上游 ProgressAggregator），只按分片完成累加会让
		// 进度条以分片数为台阶跳变。
		aggregate := newProgressAggregator(len(clips))
		var totalBytes atomic.Int64
		pacer := newProgressPacer()
		reportProgress := func(idx int) func(int64) {
			return func(cumulative int64) {
				totalBytes.Store(aggregate.Report(idx, cumulative))
				// 数据到达即打点（合并式、不阻塞）：进度帧不再等 125ms 定时器（见 pacer.go）。
				pacer.Signal()
			}
		}

		progressDone := make(chan struct{})
		progressStopped := make(chan struct{})
		// 分P游标由编排层经 DownloadConfig 传入；聚合路径与单线程路径同一口径。
		go renderProgressBar(&totalBytes, size, cfg.ProgressCursor, pacer, progressDone, progressStopped, observer)

		sem := make(chan struct{}, maxConcurrentClips())
		var wg sync.WaitGroup
		var notSupported atomic.Bool
		// 尺寸错位的分片不参与「首个错误」判定：它由外层按权威总长重切分一次（上游 Q8 mismatchTotal）。
		var mismatchTotal atomic.Int64

		// t89（t82 评估 ②）：任一在途分片失败就取消其余分片——否则它们会把整段白白下完
		// （用户侧感受是「明明已经报错了还在跑」，同时白耗流量与时间）。取消的是派生 runCtx，
		// 调用方传入的 ctx 不受影响，用户取消语义照旧透传。
		group, runCtx := newShardGroup(ctx)

		recordErr := func(err error) {
			group.record(err)
		}

		for _, clip := range clips {
			if notSupported.Load() {
				break
			}
			wg.Add(1)
			go func(c clipRange) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-runCtx.Done():
					recordErr(runCtx.Err())
					return
				}

				n, err := downloadRange(runCtx, url, destPath, c, size, cfg, reportProgress(c.idx), ifRange)
				if err == ErrRangeNotSupported {
					notSupported.Store(true)
					recordErr(err)
					return
				}
				if err != nil {
					var mismatch *remoteSizeMismatchError
					if errors.As(err, &mismatch) {
						// CompareAndSwap 保留首个权威总长（上游 Interlocked.CompareExchange 同语义）。
						mismatchTotal.CompareAndSwap(0, mismatch.actual)
						return
					}
					recordErr(err)
					return
				}
				// 分片完成后再补一次 Add 是终端进度条的既有行为（帧在两次上报之间也不会低于
				// 已完成分片）；JSON 事件与观察者按聚合总量出数，不做这一步，否则会发出
				// downloaded > total（percent 只能靠截断才不越界）——那是给程序读的数据
				// （SSE 事件同属这一类），不能自相矛盾。
				if !progressJSONEnabled.Load() && observer == nil {
					totalBytes.Add(n)
				}
			}(clip)
		}
		wg.Wait()
		close(progressDone)
		// 等进度行擦干净再往下打日志：不等的话日志会和最后一帧挤在同一行。
		<-progressStopped
		group.cancel()

		firstErr := group.err()
		if notSupported.Load() {
			// 回退单线程：分片不再有消费者，清掉分片与清单，避免下次误用旧布局。
			removeTrackClips(destPath)
			return ErrRangeNotSupported
		}
		if errors.Is(firstErr, errRemoteResourceChanged) {
			// 200 + If-Range：远端对象已换，其它分片可能属于旧版本，整轨清空后交给页面级重试。
			removeTrackClips(destPath)
			return firstErr
		}
		if authoritative := mismatchTotal.Load(); authoritative > 0 {
			if sizeAttempt > 0 {
				// 第二次仍不一致：服务器自己前后矛盾，不能无限重切分（上游 Q8：sizeAttempt>0 直接抛）。
				return &remoteSizeMismatchError{expected: size, actual: authoritative}
			}
			if firstErr != nil && !isSizeArtifactFailure(firstErr) {
				// 伴随的确定性失败（412/403/取消等）不是尺寸错位的次生失败，原样抛出，不能借机重下整轨。
				return firstErr
			}
			size = authoritative
			removeTrackClips(destPath)
			util.LogDebug("Content-Range 总长与探测大小不符，已按权威总长(%d)重新切分下载", size)
			continue
		}
		if firstErr != nil {
			// 其它失败（网络/5xx/用户取消）保留已完成与部分分片及清单：下次运行逐片续传（上游同语义）。
			return firstErr
		}

		// 合并前再核对每个分片的字节数：分片请求的 Content-Length 恰好比实际体短时，
		// http 客户端可能以 EOF 静默收尾，长度校验是最后一道防线。
		shortClip := false
		for _, c := range clips {
			info, statErr := os.Stat(clipPath(destPath, c.idx))
			if statErr != nil || info.Size() != c.to-c.from+1 {
				shortClip = true
				break
			}
		}
		if shortClip {
			for _, p := range clipPaths {
				_ = os.Remove(p)
			}
			return fmt.Errorf("分片大小校验失败")
		}

		return finalizeMultiThread(ctx, destPath, clipPaths, size)
	}
}

// planClips 按分片大小把 [0,size) 切成闭区间列表（与上游 GetAllClips 同一刀法）。
func planClips(size, segSize int64) []clipRange {
	var clips []clipRange
	var offset int64
	idx := 0
	for offset < size {
		end := offset + segSize - 1
		if end >= size {
			end = size - 1
		}
		clips = append(clips, clipRange{idx: idx, from: offset, to: end})
		offset = end + 1
		idx++
	}
	return clips
}

// finalizeMultiThread 原子地合并分片（上游 v1.7.12 Q8 / 设计 D-5）：
//
// 先合并到 destPath+".merging"，按权威总长核对合并产物长度，再用 rename 原子替换产物；
// 失败时删除 .merging 并保留分片（下次可续传），绝不会把半成品暴露成产物。成功后只清理
// 本次传入的分片列表与轨道清单——不扫描目录，避免误删其它任务/页/轨的残留。
//
// 变异验证：去掉长度核对，短分片会被直接 rename 成产物；把清理改成扫描目录，会误删
// 同目录下无关任务的 00000_<其它 stem>.vclip。
func finalizeMultiThread(ctx context.Context, destPath string, clipPaths []string, expectedSize int64) error {
	merging := destPath + ".merging"
	util.Log("合并分片...")
	if err := util.CombineMultipleFilesIntoSingleFile(ctx, clipPaths, merging); err != nil {
		_ = os.Remove(merging)
		return err
	}
	mergedLength := int64(0)
	if info, err := os.Stat(merging); err == nil {
		mergedLength = info.Size()
	}
	if expectedSize > 0 && mergedLength != expectedSize {
		_ = os.Remove(merging)
		return fmt.Errorf("分片合并产物长度 (%d 字节) 与服务器声明总长 (%d 字节) 不符，已触发重试", mergedLength, expectedSize)
	}
	if err := os.Rename(merging, destPath); err != nil {
		_ = os.Remove(merging)
		return err
	}
	util.Log("清理分片...")
	for _, p := range clipPaths {
		_ = os.Remove(p)
	}
	_ = os.Remove(trackManifestPath(destPath))
	return nil
}

// isSizeArtifactFailure 判断整条轨道的首个错误是否属于「尺寸错位引发的次生失败」。
//
// 探测总长偏小/偏大时，越界分片会收到 416、连接被重置或 5xx——这些失败本身说明不了资源
// 身份，允许按 Content-Range 权威总长重切分一次；取消、Range 不支持、412/403 等确定性错误
// 则必须原样抛出，不能借「尺寸错位」之名重下整条轨道（上游 Q8 IsSizeArtifactFailure 的 Go 口径）。
func isSizeArtifactFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrRangeNotSupported) || errors.Is(err, errRemoteResourceChanged) {
		return false
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.code == http.StatusRequestedRangeNotSatisfiable || se.code >= 500
	}
	switch classifyTrackError(err) {
	case retryClassNetwork, retryClassServer:
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// countingWriter 把已写入的累计字节数回报给进度聚合。
type countingWriter struct {
	w       io.Writer
	written int64
	onWrite func(int64)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.written += int64(n)
		if c.onWrite != nil {
			c.onWrite(c.written)
		}
	}
	return n, err
}

type clipRange struct {
	idx      int
	from, to int64
}

// clipExtForTrack 按目标扩展名判定轨道类型（上游 v1.7.12 D-8 的 IsVideoClipPath）：
// .mp4（大小写不敏感）是视频轨 .vclip，其余是音频轨 .aclip。视频 xxx.mp4 与音频 xxx.m4a 的
// stem 相同，必须靠扩展名把两条轨的分片隔离——否则清理视频残留会连带删掉音频轨的可续传分片。
func clipExtForTrack(dest string) string {
	if strings.EqualFold(filepath.Ext(dest), ".mp4") {
		return ".vclip"
	}
	return ".aclip"
}

// clipPath 返回某条轨道第 idx 个分片的路径（上游 v1.7.12 D-8 命名）：
// <dir>/<5 位序号>_<stem><.vclip|.aclip>。5 位对齐让目录内按名排序即分片顺序；旧命名
// <dest>.<3 位序号>.vclip 3.2.0 起废弃，历史残留由 cleanupResidue 按旧前缀顺手回收（不迁移）。
func clipPath(dest string, idx int) string {
	ext := filepath.Ext(dest)
	stem := strings.TrimSuffix(filepath.Base(dest), ext)
	return filepath.Join(filepath.Dir(dest), fmt.Sprintf("%05d_%s%s", idx, stem, clipExtForTrack(dest)))
}

// trackManifestPath 是轨道级续传清单的路径：挂在首分片名下（上游 v1.7.12 Q6：
// 00000_<stem>.vclip.manifest.json），与单线程 .tmp.meta 的旁车语义互不干扰。
func trackManifestPath(dest string) string {
	return clipPath(dest, 0) + ".manifest.json"
}

// readTrackManifest 读取轨道清单；缺失/损坏/为空都按「不可信」处理（返回 false），
// 调用方据此清空全部分片后完整重下。
func readTrackManifest(path string) (resumeManifest, bool) {
	var m resumeManifest
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &m) != nil {
		return m, false
	}
	return m, true
}

// writeTrackManifest 在下载第一片之前写入轨道清单（上游 v1.7.12 Q6）：真正被中断时清单已落盘，
// 下次才能确认已有分片的身份与布局。先写同目录临时文件再 rename，避免进程被杀留下截断 JSON。
// 写入失败不阻断下载（下次缺清单时拒绝续传、完整重下即可），只记 debug。
func writeTrackManifest(path string, m resumeManifest) {
	data, err := json.Marshal(m)
	if err != nil {
		util.LogDebug("写入轨道续传清单失败: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		util.LogDebug("写入轨道续传清单失败: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		util.LogDebug("写入轨道续传清单失败: %v", err)
		_ = os.Remove(tmp)
	}
}

// downloadRange downloads one byte range with per-clip retries and validates
// that the server honored the requested offset. 3.2.0 C：分片文件本身就是续传素材——
// 完整分片直接跳过，超长分片清空，部分分片从已落盘长度之后续传；每个请求带 If-Range。
//
// onProgress 收到的是**该分片自己的累计字节数**（不是增量）：聚合方按「新值 - 上次值」
// 推进总量，重试时先上报 0 让总量回退，与上游 ProgressAggregator 同语义；续传时上报的
// 累计值包含磁盘上已就位的前缀。
func downloadRange(ctx context.Context, url, destPath string, clip clipRange, expectedTotal int64, cfg DownloadConfig, onProgress func(int64), ifRange string) (int64, error) {
	tmpPath := clipPath(destPath, clip.idx)
	rangeLen := clip.to - clip.from + 1

	// 候选链与单线程路径同语义：每个分片独立走一遍链，404/连接失败/5xx 就换下一个候选
	// （5xx 见上游 v1.7.12 Q4；本仓有意差异，见 §4.33）。
	chain := cfg.candidateChain(url)
	attempts := candidateAttempts(chain, cfg.retryCount())
	cur := 0
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		activeURL := chain[cur]
		if attempt > 0 && onProgress != nil {
			onProgress(0) // 分片从头重下，聚合总量随之回退
		}

		n, err := func() (int64, error) {
			// 每次尝试都重新读磁盘上的分片长度：上一轮已写入的字节是可信前缀，本轮从它之后
			// 续传（上游 RangeDownloadToTmpAsync 的 downloadedBytes = FromPosition + 本地长度）。
			start := clip.from
			if info, statErr := os.Stat(tmpPath); statErr == nil {
				switch {
				case info.Size() == rangeLen:
					// 分片已完整：不发请求，按整片进度上报（上游同款短路）。
					if onProgress != nil {
						onProgress(rangeLen)
					}
					return rangeLen, nil
				case info.Size() > rangeLen:
					// 超过规划长度（旧切分/写坏）：清空重下，否则合并出的产物会带多余尾部。
					if truncErr := os.Truncate(tmpPath, 0); truncErr != nil {
						return 0, truncErr
					}
				default:
					start += info.Size()
				}
			}

			client := cfg.Client.DownloadClient()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, activeURL, nil)
			if err != nil {
				return 0, err
			}
			if needsBilibiliReferer(activeURL) {
				req.Header.Set("Referer", "https://www.bilibili.com")
			}
			req.Header.Set("User-Agent", cfg.userAgent())
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, clip.to))
			// 3.2.0 Q5：每个分片都带 If-Range（有校验器时），让服务器确认分片仍属于当前对象；
			// 200 表示对象已换，分片模式不能把它当成单片内容（见下）。
			if ifRange != "" {
				req.Header.Set("If-Range", ifRange)
			}
			if cfg.Cookie != "" {
				req.Header.Set("Cookie", cfg.Cookie)
			}

			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()

			switch {
			case resp.StatusCode == http.StatusPartialContent:
				contentRange := resp.Header.Get("Content-Range")
				// 有界 Range 信任（上游 v1.7.12 Q3）：Content-Range 起始必须等于本次请求偏移
				// （续传时是 clip.from + 本地已有字节数）。错位说明远端内容已变化或服务器行为
				// 异常，响应体对应的区间不可信——清空本地分片并按可重试错返回。
				if got := rangeStart(contentRange); got != start {
					_ = os.Truncate(tmpPath, 0)
					return 0, &rangeOffsetMismatchError{requested: start, actual: got}
				}
				// 产物校验：分片声明的内容总长必须与规划分片时的总长一致，否则拼出来的是另一份
				// 资源的前缀——旧行为会把它当成功合并出去（每个分片的字节数都"对"）。
				if total := rangeTotal(contentRange); total > 0 && expectedTotal > 0 && total != expectedTotal {
					_ = os.Truncate(tmpPath, 0)
					return 0, &remoteSizeMismatchError{expected: expectedTotal, actual: total}
				}
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				if ifRange != "" {
					// 200 + If-Range：服务器认为对象已变化。分片模式不能把完整响应当单片，
					// 且其它分片可能属于旧版本——整轨清空后由页面级重试重新探测（Q5）。
					return 0, errRemoteResourceChanged
				}
				// Server sent the full body: it does not support ranges.
				return 0, ErrRangeNotSupported
			default:
				return 0, newHTTPStatusError(resp.StatusCode, "range request failed")
			}

			out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return 0, err
			}
			defer out.Close()
			prefix := start - clip.from
			if _, err := out.Seek(prefix, io.SeekStart); err != nil {
				return 0, err
			}
			counter := &countingWriter{w: out, onWrite: func(n int64) {
				if onProgress != nil {
					onProgress(prefix + n)
				}
			}}
			if _, err := io.Copy(counter, resp.Body); err != nil {
				return prefix + counter.written, err
			}
			return prefix + counter.written, nil
		}()
		if err == nil {
			return n, nil
		}
		var sizeMismatch *remoteSizeMismatchError
		if err == ErrRangeNotSupported || errors.As(err, &sizeMismatch) ||
			errors.Is(err, errRemoteResourceChanged) || ctx.Err() != nil {
			return 0, err
		}
		lastErr = err
		// 保留已写入的分片前缀：下一次尝试（或下次运行）从它之后续传；确定性协议失败
		// （分片总长矛盾/偏移错位）已在上面自行清空本地内容。
		// 与单线程同一条分类策略（见 retry_policy.go）：分片 412 同样只在轮换 UA 后重试，
		// 404/连接失败同样立刻换候选（镜像覆盖不全时会整片 404）。
		plan := planTrackRetry(err, attempt, len(chain)-cur, cfg.retryDelay())
		if !plan.Retry {
			util.LogDebug("分段下载失败（%s，不再重试）: %v", plan.Class, err)
			return 0, err
		}
		if attempt+1 >= attempts {
			continue // 阶梯用尽：循环随即结束，不再轮换 UA / 换候选
		}
		if plan.NeedsUARotation && !cfg.rotateUserAgentFor412() {
			util.LogDebug("分段下载被风控拦截(412)，但 UA 为显式指定、无法轮换，不再重试: %v", err)
			return 0, err
		}
		if plan.SwitchCandidate {
			cur++
			util.LogWarn("%s，改用候选地址重试: %s", candidateSwitchReason(err), util.MaskUrl(chain[cur]))
		}
		if plan.Backoff <= 0 {
			continue
		}
		// 上游多线程分片重试用同一口径的 Debug（分段下载失败(第N次重试, Xms后)）。
		util.LogDebug("分段下载失败(%s，第%d次重试, %dms后): %v", plan.Class, attempt+1, plan.Backoff.Milliseconds(), lastErr)
		if !sleepCtx(ctx, plan.Backoff) {
			return 0, ctx.Err()
		}
	}
	return 0, lastErr
}

// renderProgressBar 是给测试留的接缝：替换它即可在不依赖真实终端的前提下断言
// 「进度行收尾之后才允许打日志」的时序。observer 为 nil 表示没装进度观察者；
// cursor 是分P游标（空串 = 单P），见 DownloadConfig.ProgressCursor。
var renderProgressBar = renderAggregateProgress

// renderAggregateProgress 画多线程下载的聚合进度行，并把帧交给观察者。
//
// 帧内容与单线程路径**同一个渲染函数**（renderProgressFrame）：进度条 + 信息段
// （百分比 · 速率 · ETA · 总量）。此前这里是一份私有格式，只有百分比与速率、速率还
// 不对齐——同一次下载在 --multi-thread true/false 下看到两种进度行。
//
// 观察者（serve 的 SSE 数据源）与进度行 / JSON 事件共用 runProgressLoop 的节奏：
// 只在节流后的帧上回调，而不是每个 32KiB 写入块一次。回调不持锁（counter 是原子的，
// 帧数字先取出再调）。
//
// 返回前关闭 stopped：调用方据此保证「进度行已擦干净」先于后续日志（上游用 using
// 作用域表达同一件事——ProgressBar 的 Dispose 必须在合并日志之前完成）。
func renderAggregateProgress(counter *atomic.Int64, total int64, cursor string, pacer progressPacer, done <-chan struct{}, stopped chan<- struct{}, observer func(ProgressEvent)) {
	defer close(stopped)

	// notify 把一帧交给观察者；nil 时立刻返回（未装观察者 = 不进回调路径）。
	notify := func(downloaded int64, speedBps float64) {
		if observer == nil {
			return
		}
		observer(ProgressEvent{Current: downloaded, Total: total, SpeedBps: speedBps})
	}

	// --progress-json：同一套节奏，帧内容换成一行 JSON（写 stderr），收尾补 done 帧。
	// 零值 progressLine（enabled=false）保证这条路径不碰终端。
	if progressJSONEnabled.Load() {
		emit := newJSONProgressEmitter(total)
		runProgressLoop(pacer.Signals(), done, true, &progressLine{}, func() {
			emit.progress(counter.Load())
			// 观察者与 JSON 事件同帧、同速率口径（emitter 的 1 秒窗口）。
			notify(counter.Load(), emit.speed)
		})
		emit.done(counter.Load())
		// 收尾事件与 done 帧同口径：调用方拿到 stopped 时它一定已经回调过。
		notify(counter.Load(), emit.speed)
		return
	}
	line := newProgressLine()
	// 改前非终端就没有进度帧可画；只有观察者时才继续跑这条纯回调循环。
	if !line.enabled && observer == nil {
		return
	}
	animIdx := 0
	lastBytes := int64(0)
	lastTime := time.Now()
	var speedBps float64
	render := func() {
		cur := counter.Load()
		now := time.Now()
		// 速率窗口与单线程路径同口径（增量 / 实际间隔、满 1 秒结算一次）：ETA 由它推算。
		if elapsed := now.Sub(lastTime).Seconds(); elapsed >= 1.0 {
			delta := cur - lastBytes
			if delta > 0 {
				speedBps = float64(delta) / elapsed
			}
			lastBytes = cur
			lastTime = now
		}
		line.draw(renderProgressFrameWith(progressFrame{
			speedBps:   speedBps,
			downloaded: cur,
			total:      total,
			cursor:     cursor,
		}, progressChars[animIdx%len(progressChars)]))
		animIdx++
		// 同一帧、画完之后回调（数字已复制成值，不持任何锁）。
		notify(cur, speedBps)
	}

	// 首帧、节流、静默心跳与收尾擦行统一在 runProgressLoop 里（见 pacer.go）：
	// 上游此处是 125ms 定时器，本仓按「数据到达即重绘」的节奏驱动。
	runProgressLoop(pacer.Signals(), done, true, line, render)
	// 末帧可能被节流合并掉：补一条收尾事件，保证观察者一定看到最终计数。
	notify(counter.Load(), speedBps)
}

// isTerminalOut 是变量而非函数：用例需要在不依赖真实终端的前提下驱动进度条绘制。
var isTerminalOut = func() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// aria2cGOOS 是「input-file 走 stdin 还是临时文件」这条平台分支的注入点（默认
// runtime.GOOS）。变量而非常量：Unix 的测试把它改成 "windows" 后用假 aria2c 跑真实的
// 临时文件路径（windows-latest 上的 shell 脚本用例会跳过），纯函数用例则在所有平台钉住
// windows/non-windows 的选择——该分支改动的是 Windows 上断点续传能不能工作的行为。
var aria2cGOOS = runtime.GOOS

// aria2cInputTempDir 存放 Windows 上 input-file 的私有临时文件（"" = os.TempDir()）。
// 变量而非常量：测试指向 t.TempDir() 以断言临时文件的创建与删除。
var aria2cInputTempDir string

// aria2cNeedsTempInputFile 报告是否用私有临时文件而非 stdin 传 aria2c 的 input-file。
// Windows 上 aria2 1.37.0 的 stdin 模式收尾不了控制文件（中断和成功都只留 .aria2__temp
// 而没有 .aria2，续传失效），上游 v1.7.9 85fabe1 改为临时文件；其它平台保持 stdin——
// Cookie 不落盘，且与改前逐字一致。
func aria2cNeedsTempInputFile(goos string) bool { return goos == "windows" }

// aria2cInputFileArg 返回传给 aria2c 的 --input-file 参数值。纯函数（goos 由调用方注入）
// 以便 windows-latest CI 在没有真实 aria2c 时也能钉住平台选择：windows → 临时文件形态，
// 其它平台 → "-"（stdin）。
func aria2cInputFileArg(goos, tempPath string) string {
	if aria2cNeedsTempInputFile(goos) {
		return "--input-file=" + tempPath
	}
	return "--input-file=-"
}

// writeAria2cInputTempFile 把 input-file 内容写成仅当前用户可读的临时文件（os.CreateTemp
// 以 0600 创建；Windows 上位于当前用户 %TEMP%，ACL 继承该目录）。调用方负责在 cmd.Run
// 返回后删除（含错误/取消路径），见 downloadWithAria2c 的 defer。
func writeAria2cInputTempFile(content string) (string, error) {
	f, err := os.CreateTemp(aria2cInputTempDir, "bbdown-aria2-*.txt")
	if err != nil {
		return "", fmt.Errorf("创建 aria2c 输入临时文件失败: %w", err)
	}
	name := f.Name()
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(name)
		return "", fmt.Errorf("写入 aria2c 输入临时文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", fmt.Errorf("关闭 aria2c 输入临时文件失败: %w", err)
	}
	return name, nil
}

// downloadWithAria2c invokes aria2c with the upstream-compatible argument set,
// passing URL/headers/cookie/dir/out via an input-file so credentials do not
// appear on the command line: Unix uses stdin (nothing touches disk), Windows
// uses a private temp file because aria2 1.37.0's stdin mode fails to finalize
// the control file and breaks resume (upstream v1.7.9 85fabe1).
func downloadWithAria2c(ctx context.Context, url, destPath string, cfg DownloadConfig) error {
	bin := "aria2c"
	if cfg.Aria2cPath != "" {
		bin = cfg.Aria2cPath
	}
	// .aria2__temp 是控制文件的中间态：没有可续传的块映射，预分配出来的等长产物也不可信，
	// 整组丢弃后完整重下（上游 v1.7.9 85fabe1 的 PrepareAria2cTarget 同款）；清不掉就中止，
	// 绝不把残件当成品交给混流。只对中间态这样处理：正常的 .aria2 有块映射，留给 aria2c
	// --continue 续传。
	if hasAria2TempControlFile(destPath) {
		util.LogDebug("aria2c: 发现未收尾的控制文件临时文件（%s），丢弃不可信残留后完整重下", aria2TempControlPath(destPath))
		if err := purgeAria2TempResidue(destPath); err != nil {
			return err
		}
	}
	args := []string{
		"--auto-file-renaming=false",
		"--download-result=hide",
		"--allow-overwrite=true",
		"--console-log-level=warn",
		"-x16", "-s16", "-j16", "-k5M",
	}
	// 逐字节进度（任务 R）：aria2c 是黑盒，只有 --summary-interval 的摘要块能给出已下载/
	// 总量/速率。**只在挂了观察者时加**：没有观察者时摘要只是终端噪声，而 CLI 的 aria2c
	// 路径必须与改前逐字一致（参数、stderr 转发方式都不动）。
	observer := progressObserverFor(ctx, destPath)
	if observer != nil {
		args = append(args, fmt.Sprintf("--summary-interval=%d", aria2cSummaryInterval))
	}
	if cfg.Aria2cArgs != "" {
		args = append(args, splitArgs(cfg.Aria2cArgs)...)
	}

	inputContent := buildAria2cInputFile(url, needsBilibiliReferer(url), cfg.Cookie, cfg.userAgent(),
		filepath.Dir(destPath), filepath.Base(destPath))
	// 输入文件传递方式按平台分流（不是风格选择）：Windows 上 aria2 1.37.0 的
	// --input-file=- 收尾不了控制文件，中断和成功都只留 .aria2__temp 而没有 .aria2，
	// 续传失效（上游 v1.7.9 85fabe1）。临时文件仅存活于本次 aria2c 进程期间：失败/取消
	// 路径也在 defer 里删；进程被强杀时可能残留，但文件名随机且位于当前用户临时目录。
	useTempInput := aria2cNeedsTempInputFile(aria2cGOOS)
	inputFile := ""
	if useTempInput {
		path, err := writeAria2cInputTempFile(inputContent)
		if err != nil {
			return err
		}
		inputFile = path
		defer func() { _ = os.Remove(inputFile) }()
	}
	args = append(args, aria2cInputFileArg(aria2cGOOS, inputFile))

	// A hung aria2c would hold a concurrency slot forever. The task context already
	// carries user cancellation; this adds a hard ceiling on top (upstream 6h).
	aria2cCtx, cancelAria2c := context.WithTimeout(ctx, aria2cHardTimeout)
	defer cancelAria2c()
	cmd := exec.CommandContext(aria2cCtx, bin, args...)
	cmd.Stdout = os.Stdout
	if observer == nil {
		// 没有观察者（普通 CLI）：stderr 直接继承，行为与改前逐字一致。
		cmd.Stderr = os.Stderr
	} else {
		// 有观察者（serve 的 SSE 等）：stdout 与 stderr **两条流都**走解析泵——实测 aria2c 的
		// 摘要块写在 **stdout** 上（--summary-interval 的摘要 + --show-console-readout 的进度条），
		// 只接 stderr 会一帧都收不到；stderr 上则可能来 --log 与错误行。泵只消费识别出的
		// 摘要行，其余行一律转发到 os.Stderr（错误一个都不吞）；解析失败静默降级。
		pump := startAria2ProgressPump(func(s aria2Summary) {
			observer(s.progressEvent(destPath))
		})
		defer pump.Close() // 等泵处理完所有已写出的行再返回：事件不会漏在返回之后
		cmd.Stdout = pump
		cmd.Stderr = pump
	}

	if !useTempInput {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		go func() {
			defer stdin.Close()
			io.WriteString(stdin, inputContent)
		}()
	}

	// aria2c 只给退出码、自己不核对长度：先探一次服务器声明的长度，跑完复核落盘字节数。
	// 探测失败（CDN 不支持 HEAD 等）就退化为「只检查文件存在」，不凭空造出误报。
	var declared int64
	if cfg.Client != nil {
		if pr, perr := probeFile(ctx, url, cfg); perr == nil && pr.size > 0 {
			declared = pr.size
		}
	}

	if err := cmd.Run(); err != nil {
		return err
	}
	// .aria2 或 .aria2__temp 任一残留都说明 aria2c 没正常收尾（没有块映射/产物不可信）。
	if hasAria2ControlFile(destPath) {
		return fmt.Errorf("aria2下载可能存在错误")
	}
	info, err := os.Stat(destPath)
	if err != nil {
		return fmt.Errorf("aria2下载可能存在错误: 未找到输出文件")
	}
	if declared > 0 && info.Size() != declared {
		return fmt.Errorf("aria2 产物长度(%d)与服务器声明(%d)不符", info.Size(), declared)
	}
	return nil
}

// splitArgs splits an argument string the way a shell would: whitespace
// separates, single and double quotes group. strings.Fields would break a quoted
// value such as --user-agent="Mozilla/5.0 (X11)" into three tokens, and an
// unclosed quote must keep the collected tail instead of discarding the whole
// configuration (upstream behaves the same way).
func splitArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle, inDouble, started := false, false, false

	for _, r := range s {
		switch {
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			started = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			started = true
		case (r == ' ' || r == '\t' || r == '\n') && !inSingle && !inDouble:
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if started {
		out = append(out, cur.String())
	}
	return out
}

// aria2cSanitize strips the line breaks that would let a value break out of its
// aria2c input-file line and inject extra options.
func aria2cSanitize(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(v)
}

// buildAria2cInputFile renders one aria2c input-file entry. Every interpolated
// value is forced onto a single line: the URL comes straight from the API
// response (base_url), so a mirror or an --insecure MITM could otherwise append
// "\n  out=..." and make aria2c write to an arbitrary path. The Cookie already
// had this guard while the URL — the one value that is never local — did not.
func buildAria2cInputFile(url string, needsReferer bool, cookie, userAgent, dir, out string) string {
	var sb strings.Builder
	sb.WriteString(aria2cSanitize(url) + "\n")
	if needsReferer {
		sb.WriteString("  header=Referer: https://www.bilibili.com\n")
	}
	sb.WriteString("  header=User-Agent: " + aria2cSanitize(userAgent) + "\n")
	if cookie != "" {
		sb.WriteString("  header=Cookie: " + aria2cSanitize(cookie) + "\n")
	}
	sb.WriteString("  dir=" + aria2cSanitize(dir) + "\n")
	sb.WriteString("  out=" + aria2cSanitize(out) + "\n")
	return sb.String()
}

// SortVideoTracks sorts video tracks by encoding and quality priority
// (upstream TrackSort: codecs priority, dfn priority, id descending, bandwidth).
func SortVideoTracks(tracks []entity.Video, dfnPriority, encodingPriority map[string]int, ascending bool) []entity.Video {
	sorted := make([]entity.Video, len(tracks))
	copy(sorted, tracks)
	sort.SliceStable(sorted, func(i, j int) bool {
		epI, ok := encodingPriority[sorted[i].Codecs]
		if !ok {
			epI = 100
		}
		epJ, ok := encodingPriority[sorted[j].Codecs]
		if !ok {
			epJ = 100
		}
		if epI != epJ {
			return epI < epJ
		}
		dpI, ok := dfnPriority[sorted[i].Dfn]
		if !ok {
			dpI = 100
		}
		dpJ, ok := dfnPriority[sorted[j].Dfn]
		if !ok {
			dpJ = 100
		}
		if dpI != dpJ {
			return dpI < dpJ
		}
		idI := parseTrackQuality(sorted[i].ID)
		idJ := parseTrackQuality(sorted[j].ID)
		if idI != idJ {
			return idI > idJ
		}
		if ascending {
			return sorted[i].Bandwidth < sorted[j].Bandwidth
		}
		return sorted[i].Bandwidth > sorted[j].Bandwidth
	})
	return sorted
}

// parseTrackQuality 解析清晰度 id：失败或超 Int32 一律降级为 0。
//
// 上游用 int.TryParse（Int32）——"999999999999" 这类服务器可控的畸形值在那边是 0，
// 用 Go 的 Atoi（64 位）会把它当合法值参与排序，位次与上游不同（RF-31 的降级语义）。
// NumberStyles.Integer 容忍两侧空白，这里一并 TrimSpace。
func parseTrackQuality(id string) int {
	v, err := strconv.ParseInt(strings.TrimSpace(id), 10, 32)
	if err != nil {
		return 0
	}
	return int(v)
}

// SortAudioTracks sorts audio tracks by encoding priority (upstream uses the
// short codec name, e.g. E-AC-3 => EAC3).
func SortAudioTracks(tracks []entity.Audio, encodingPriority map[string]int, ascending bool) []entity.Audio {
	sorted := make([]entity.Audio, len(tracks))
	copy(sorted, tracks)
	sort.SliceStable(sorted, func(i, j int) bool {
		epI, ok := encodingPriority[sorted[i].ShortCodecs()]
		if !ok {
			epI = 100
		}
		epJ, ok := encodingPriority[sorted[j].ShortCodecs()]
		if !ok {
			epJ = 100
		}
		if epI != epJ {
			return epI < epJ
		}
		if ascending {
			return sorted[i].Bandwidth < sorted[j].Bandwidth
		}
		return sorted[i].Bandwidth > sorted[j].Bandwidth
	})
	return sorted
}

// PrintAllTracks displays available tracks, in the order upstream Display.PrintAllTracksInfo
// prints them: 背景音频流与配音（仅当两者都存在时）→ 视频流 → 音频流。
//
// 每一段都是「段标题（带时间戳的日志行）+ 表头 + 数据行」。表头与数据行共用同一个 plan
// （见 tracklayout.go）：每一列的宽度只算一次、只有一处，用户看得到每列是什么，终端窄时
// 按同一份优先级省列，不会各打印一处、各排一套。
func PrintAllTracks(result *entity.ParsedResult, pageDur int, onlyShowInfo bool) {
	plan := newTrackPlan(util.TerminalWidth())
	// 每行自带缩进（折行的续行是悬挂缩进，与首行不同），所以这里按行写、不再另加缩进。
	printRows := func(lines []planLine) {
		for _, line := range lines {
			util.LogColorNoTimeIndent(line.indent, "%s", line.text)
		}
	}

	// 背景音频与配音属于同一块信息（上游 Display.cs:19-35）：两者都存在才打印，
	// 只打印首条配音名下的配音流。
	if len(result.BackgroundAudioTracks) > 0 && len(result.RoleAudioList) > 0 {
		util.Log("共计%d条背景音频流.", len(result.BackgroundAudioTracks))
		printRows(plan.headerLines(audioTrackHeaders))
		for i, a := range result.BackgroundAudioTracks {
			printRows(plan.audioLines(fmt.Sprintf("%d.", i), a, pageDur))
		}
		if firstRole := result.RoleAudioList[0].Audio; len(firstRole) > 0 {
			util.Log("共计%d条配音, 每条包含%d条配音流.", len(result.RoleAudioList), len(firstRole))
			printRows(plan.headerLines(audioTrackHeaders))
			for i, a := range firstRole {
				printRows(plan.audioLines(fmt.Sprintf("%d.", i), a, pageDur))
			}
		}
	}
	if len(result.VideoTracks) > 0 {
		util.Log("共计%d条视频流.", len(result.VideoTracks))
		printRows(plan.headerLines(videoTrackHeaders))
		for i, v := range result.VideoTracks {
			printRows(plan.videoLines(fmt.Sprintf("%d.", i), v, pageDur))
			// --only-show-info：每条流后面直接给出可下载地址（上游 Console.WriteLine(v.baseUrl)），
			// 少了这一行，-I 拿到的就只是体积/码率清单，脚本无法据此取流。
			if onlyShowInfo {
				printStreamURL(plan, v.BaseURL)
			}
		}
	}
	if len(result.AudioTracks) > 0 {
		util.Log("共计%d条音频流.", len(result.AudioTracks))
		printRows(plan.headerLines(audioTrackHeaders))
		for i, a := range result.AudioTracks {
			printRows(plan.audioLines(fmt.Sprintf("%d.", i), a, pageDur))
			if onlyShowInfo {
				printStreamURL(plan, a.BaseURL)
			}
		}
	}
}

// printStreamURL 打出一条流的直链（--only-show-info）。
//
// 管道/重定向里**逐字节原样**输出（一行地址加换行：无缩进、无颜色、无截断），600+ 字符的
// CDN 直链也必须完整——脚本按行取地址是本仓的对外契约（TestOnlyShowInfoKeepsRawURLInPipe）。
// 终端里则换成省略形式的提示行（↳ host/…/文件名）：这么长的地址在终端里既读不了、也复制不走，
// 还会把整份清单冲散；要全文用 --print-urls（专为管道设计的出口）。
func printStreamURL(plan trackPlan, raw string) {
	if raw == "" {
		return
	}
	if !isTerminalOut() {
		fmt.Println(raw)
		return
	}
	for _, line := range plan.urlLines(raw) {
		util.LogColorNoTimeIndent(line.indent, "%s", line.text)
	}
}

// PrintSelectedTrack shows the chosen tracks (matching C# format).
//
// 与流清单共用 tracklayout.go 的同一套列宽与缩进：行首是 [视频]/[音频] 标签而不是序号，
// 但名称列、码率列、体积列都落在与清单行相同的显示列上，上下对照着看。
//
// 这里不另打表头：同一次运行里清单刚打过表头（workflow 先 PrintAllTracks 再走到这里），
// 而且这两行自带 [视频]/[音频] 标签说明各自是什么；再插一行标签只会把两行数据挤散。
func PrintSelectedTrack(video *entity.Video, audio *entity.Audio, pageDur int) {
	plan := newTrackPlan(util.TerminalWidth())
	if video != nil {
		for _, line := range plan.videoLines("[视频]", *video, pageDur) {
			util.LogColorNoTimeIndent(line.indent, "%s", line.text)
		}
	}
	if audio != nil {
		for _, line := range plan.audioLines("[音频]", *audio, pageDur) {
			util.LogColorNoTimeIndent(line.indent, "%s", line.text)
		}
	}
}

// ParsePriority converts a comma-separated priority string to a map with index
// values (kept for API compatibility; the workflow uses parseEncodingPriority/
// parseDfnPriority with upstream index++ semantics).
func ParsePriority(priorityStr string) map[string]int {
	if priorityStr == "" {
		return nil
	}
	result := make(map[string]int)
	parts := strings.Split(priorityStr, ",")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result[p] = i
		}
	}
	return result
}

// FormatSavePath builds the output file path from the save pattern (upstream
// PathHelper placeholder set).
func FormatSavePath(pattern, title string, video *entity.Video, audio *entity.Audio, page entity.Page, pagesCount int, apiType string, pubTime int64) string {
	result := strings.ReplaceAll(pattern, "\\", "/")
	title = util.GetValidFileName(title, "_", true)
	title = strings.Trim(strings.TrimRight(title, "."), " ")
	pageTitle := util.GetValidFileName(page.Title, "_", true)
	pageTitle = strings.Trim(strings.TrimRight(pageTitle, "."), " ")
	ownerName := util.GetValidFileName(page.OwnerName, "_", true)
	ownerName = strings.Trim(strings.TrimRight(ownerName, "."), " ")

	result = strings.ReplaceAll(result, "<videoTitle>", title)
	result = strings.ReplaceAll(result, "<pageNumber>", fmt.Sprintf("%d", page.Index))
	result = strings.ReplaceAll(result, "<pageNumberWithZero>", fmt.Sprintf("%0*d", digits(pagesCount), page.Index))
	result = strings.ReplaceAll(result, "<pageTitle>", pageTitle)
	result = strings.ReplaceAll(result, "<aid>", util.SanitizePathSegment(page.Aid))
	result = strings.ReplaceAll(result, "<cid>", util.SanitizePathSegment(page.Cid))
	result = strings.ReplaceAll(result, "<bvid>", page.Bvid())
	result = strings.ReplaceAll(result, "<ownerName>", ownerName)
	result = strings.ReplaceAll(result, "<ownerMid>", util.SanitizePathSegment(page.OwnerMid))
	result = strings.ReplaceAll(result, "<apiType>", apiType)

	if video != nil {
		result = strings.ReplaceAll(result, "<dfn>", util.SanitizePathSegment(video.Dfn))
		result = strings.ReplaceAll(result, "<videoCodecs>", util.SanitizePathSegment(video.Codecs))
		result = strings.ReplaceAll(result, "<res>", util.SanitizePathSegment(video.Res))
		result = strings.ReplaceAll(result, "<fps>", util.SanitizePathSegment(video.FPS))
		result = strings.ReplaceAll(result, "<videoBandwidth>", fmt.Sprintf("%d", video.Bandwidth))
	}
	if audio != nil {
		result = strings.ReplaceAll(result, "<audioCodecs>", util.SanitizePathSegment(audio.Codecs))
		result = strings.ReplaceAll(result, "<audioBandwidth>", fmt.Sprintf("%d", audio.Bandwidth))
	}
	result = replaceDatePlaceholder(result, "<publishDate:", pubTime, "yyyy-MM-dd_HH-mm-ss")
	result = replaceDatePlaceholder(result, "<videoDate:", page.PubTime, "yyyy-MM-dd_HH-mm-ss")
	result = strings.ReplaceAll(result, "<publishDate>", dateOrEmpty(pubTime))
	result = strings.ReplaceAll(result, "<videoDate>", dateOrEmpty(page.PubTime))

	return result
}

// replaceDatePlaceholder handles <key:fmt> placeholders.
func replaceDatePlaceholder(s, prefix string, ts int64, defFmt string) string {
	for {
		idx := strings.Index(s, prefix)
		if idx < 0 {
			return s
		}
		end := strings.IndexByte(s[idx:], '>')
		if end < 0 {
			return s
		}
		format := s[idx+len(prefix) : idx+end]
		if format == "" {
			format = defFmt
		}
		value := ""
		if ts > 0 {
			value = formatTimeStamp(ts, format)
		}
		s = s[:idx] + value + s[idx+end+1:]
	}
}

// dateOrEmpty formats the default timestamp, empty for zero.
func dateOrEmpty(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return formatTimeStamp(ts, "yyyy-MM-dd_HH-mm-ss")
}

// digits returns the number of decimal digits of n (min 1).
func digits(n int) int {
	if n <= 0 {
		return 1
	}
	d := 0
	for n > 0 {
		n /= 10
		d++
	}
	return d
}

// formatTimeStamp converts a unix timestamp with a yyyy-MM-dd_HH-mm-ss style
// format string (upstream FormatTimeStamp token subset).
func formatTimeStamp(ts int64, format string) string {
	t := time.Unix(ts, 0).Local()
	r := strings.NewReplacer(
		"yyyy", "2006",
		"MM", "01",
		"dd", "02",
		"HH", "15",
		"mm", "04",
		"ss", "05",
		"M", "1",
		"d", "2",
		"H", "3",
		"m", "4",
		"s", "5",
	)
	return t.Format(r.Replace(format))
}
