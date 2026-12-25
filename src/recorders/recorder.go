//go:generate go run go.uber.org/mock/mockgen -package recorders -destination mock_test.go github.com/bililive-go/bililive-go/src/recorders Recorder,Manager
package recorders

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/notify"
	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/hlsproxy"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/parser"
	"github.com/bililive-go/bililive-go/src/pkg/parser/bililive_recorder"
	"github.com/bililive-go/bililive-go/src/pkg/parser/ffmpeg"
	"github.com/bililive-go/bililive-go/src/pkg/parser/native/flv"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/pkg/streamprobe"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/bililive-go/bililive-go/src/recorders/danmaku"
	"github.com/bililive-go/bililive-go/src/tools"
)

const (
	begin uint32 = iota
	pending
	running
	stopped
)

const (
	soopRetryWarnInterval       = time.Minute
	bililiveRecorderPart0Suffix = "_PART000"
	// FixFlvByBililiveRecorder 会生成 base.fix_p001.flv 等修复产物，多段重命名后为 base001.flv。
	fixFlvOutputSuffix         = ".fix_p001"
	fixFlvMultiPartIndexSuffix = "001"
	convertMp4TempPrefix       = ".converting_"
	burnSubtitlesTempPrefix    = ".burning_"
)

// fastFailThreshold 判断一次尝试是否真的拉到了流：解析持续时间短于它就按"秒退"处理。
const fastFailThreshold = 5 * time.Second

// salvageFFmpegWaitTimeout 主动停止挽救路径在 legacy custom_commandline 下等待后台 FFmpeg
// 异步初始化的超时上限，避免后台下载卡住时收尾协程或 CloseForRestart 无限挂起。
var salvageFFmpegWaitTimeout = 2 * time.Minute

// 取流/录制连续失败时的重试间隔：
// 本场从未录上过说明源此刻根本不可用，慢慢试（本来也没在丢内容）；
// 已经录上过则优先保断流后的内容连续性，只稍微拉长间隔。
const (
	minRecordRetryInterval          = 5 * time.Second
	maxRecordRetryIntervalNeverHeld = 60 * time.Second
	maxRecordRetryIntervalAfterHold = 15 * time.Second
)

// isStreamFLV 统一判断流是否为 FLV：优先信任显式 Format 字段，缺失时再按 URL 推断。
func isStreamFLV(format string, u *url.URL) bool {
	f := strings.ToLower(strings.TrimSpace(format))
	if f != "" {
		return f == "flv"
	}
	return streamprobe.IsStreamFLV(u)
}

// shouldSegmentFLV 在 StreamProbe 替换 URL 前，根据原始直播源决定是否启用 FFmpeg 分段。
// 无显式格式时兼容仅通过查询参数 format=flv 标识的流，不能因此把 HLS 播放列表交给 FLV 代理。
func shouldSegmentFLV(feature configs.Feature, format string, u *url.URL) bool {
	if !feature.EnableFlvProxySegment || feature.GetEffectiveDownloaderType() != configs.DownloaderFFmpeg ||
		u == nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.TrimSpace(format) != "" {
		return isStreamFLV(format, u)
	}
	return !streamprobe.IsStreamHLS(u) && streamprobe.LooksLikeFLV(u, "")
}

// isStreamHLS 统一判断流是否为 HLS：优先信任显式 Format 字段，缺失时再按 URL 推断。
func isStreamHLS(format string, u *url.URL) bool {
	f := strings.ToLower(strings.TrimSpace(format))
	if f != "" {
		return f == "hls" || f == "m3u8"
	}
	return streamprobe.IsStreamHLS(u)
}

// detectStreamFormat 统一规范流格式字符串：优先保留显式 Format，缺失时按 HLS -> FLV 顺序推断。
func detectStreamFormat(format string, u *url.URL) string {
	if f := strings.ToLower(strings.TrimSpace(format)); f != "" {
		return f
	}
	if u == nil {
		return ""
	}
	if isStreamHLS("", u) {
		return "hls"
	}
	if isStreamFLV("", u) {
		return "flv"
	}
	return ""
}

// replaceFileExt 安全替换输出文件的扩展名；无扩展名时直接追加，兼容任意长度后缀及带点目录路径。
func replaceFileExt(fileName, ext string) string {
	return utils.RecordingBase(fileName) + ext
}

// for test
var (
	// newParser 根据配置的下载器类型创建 parser，并实现回退逻辑：
	// bililive-recorder -> ffmpeg -> native
	newParser = func(u *url.URL, downloaderType configs.DownloaderType, cfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		// 判断是否为 FLV 流（优先使用显式 stream_format）
		isFLV := isStreamFLV(cfg["stream_format"], u)

		// 根据下载器类型选择 parser，并实现回退逻辑
		parserName := resolveParserName(downloaderType, isFLV, logger)

		return parser.New(parserName, cfg, logger)
	}

	mkdir = func(path string) error {
		return os.MkdirAll(path, os.ModePerm)
	}

	removeEmptyFile = func(file string) {
		if stat, err := os.Stat(file); err == nil && stat.Size() == 0 {
			os.Remove(file)
		}
	}

	validateOutputFilePath = utils.ValidateOutputFilePath

	isBililiveRecorderAvailable = bililive_recorder.IsAvailable

	runCustomCommand = func(ctx context.Context, bash string, args []string) error {
		cmd := exec.CommandContext(ctx, bash, args...)
		// 跟随全局 Debug 开关输出
		cmd.Stdout = utils.NewDebugControlledWriter(os.Stdout)
		cmd.Stderr = utils.NewDebugControlledWriter(os.Stderr)
		return cmd.Run()
	}

	// closeAndWaitTimeout 是 CloseAndWait 等待 run() 退出的兜底超时。
	// 正常情况下 parser.Stop() 会快速终止录制（FFmpeg 最长 3s 后强杀），
	// 该兜底上限用于防止异常挂死的底层进程永久锁死关闭屏障、同房间重启与优雅更新。
	closeAndWaitTimeout = 30 * time.Second

	customCmdInFlightMu    sync.Mutex
	customCmdInFlightPaths = make(map[string]int)
)

func normalizePostProcessPath(path string) string {
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = filepath.Clean(abs)
	}
	if runtime.GOOS == "windows" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

// acquireCustomCmdPath 在关闭屏障解除前登记正在由后台 custom_commandline 处理的文件路径，
// 返回幂等的释放函数。
func acquireCustomCmdPath(path string) func() {
	key := normalizePostProcessPath(path)
	customCmdInFlightMu.Lock()
	customCmdInFlightPaths[key]++
	customCmdInFlightMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			customCmdInFlightMu.Lock()
			if customCmdInFlightPaths[key] <= 1 {
				delete(customCmdInFlightPaths, key)
			} else {
				customCmdInFlightPaths[key]--
			}
			customCmdInFlightMu.Unlock()
		})
	}
}

// resolveAvailableOutputFileName 避开异步 custom_commandline 仍在处理的路径。
// 启用 FLV 分段时还要保护之前的文件，避免固定模板让下一轮 FFmpeg 用 -y 覆盖上一段。
func resolveAvailableOutputFileName(fileName string, preserveSegments bool) string {
	ext := filepath.Ext(fileName)
	base := strings.TrimSuffix(fileName, ext)
	for i := 0; ; i++ {
		candidate := fileName
		if i > 0 {
			candidate = fmt.Sprintf("%s_%d%s", base, i, ext)
		}
		key := normalizePostProcessPath(candidate)
		customCmdInFlightMu.Lock()
		busy := customCmdInFlightPaths[key] > 0
		customCmdInFlightMu.Unlock()
		if busy {
			continue
		}
		if i == 0 && !preserveSegments {
			return candidate
		}
		if _, err := os.Stat(candidate); err == nil {
			continue
		}
		if preserveSegments && hasSegmentOutput(candidate) {
			continue
		}
		return candidate
	}
}

// 转封装或烧录后源文件可能已删除，仍需避开同名成品和字幕。
func hasSegmentOutput(fileName string) bool {
	base := utils.RecordingBase(fileName)
	for _, ext := range []string{".mp4", ".mkv", ".ass"} {
		if _, err := os.Stat(base + ext); err == nil {
			return true
		}
	}
	return false
}

func cloneLiveInfoForPostProcess(info *live.Info) *live.Info {
	if info == nil {
		return nil
	}
	cloned := *info
	if len(info.AvailableStreams) > 0 {
		cloned.AvailableStreams = make([]*live.AvailableStreamInfo, len(info.AvailableStreams))
		for i, s := range info.AvailableStreams {
			if s != nil {
				sCopy := *s
				cloned.AvailableStreams[i] = &sCopy
			}
		}
	}
	return &cloned
}

// cleanupOrphanedDanmakuFiles 清理没有对应视频文件的 ASS 弹幕文件。
// 视频流快速失败时（如 404），弹幕录制器可能已创建 .ass 文件但视频未生成，
// 遗留的孤立 .ass 文件会在前端显示为无效录制，需要清理。
func cleanupOrphanedDanmakuFiles(assFile string) {
	if assFile == "" {
		return
	}
	dir := filepath.Dir(assFile)
	listing, err := utils.ReadRecordingDirectory(dir)
	if err != nil {
		return
	}
	base := listing.Key(utils.RecordingBase(filepath.Base(assFile)))
	partPrefix := listing.Key(base + "_PART")
	videoBases := listing.VideoBases()
	for _, entry := range listing.Entries {
		name := entry.Name()
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(name), ".ass") {
			continue
		}
		assBase := listing.Key(utils.RecordingBase(name))
		if assBase != base && !strings.HasPrefix(assBase, partPrefix) {
			continue
		}
		if !videoBases[assBase] {
			os.Remove(filepath.Join(dir, name))
		}
	}
}

// findBililiveRecorderOutputFiles 查找录播姬生成的分段文件
// 录播姬的输出文件命名模式: {原文件名}_PART{3位序号}{扩展名}
// 例如: video.flv -> video_PART000.flv, video_PART001.flv, ...
// 注意：不使用 filepath.Glob，因为方括号 [] 在 glob 中是特殊字符
func findBililiveRecorderOutputFiles(expectedFileName string) []string {
	dir := filepath.Dir(expectedFileName)
	base := filepath.Base(expectedFileName)
	ext := filepath.Ext(base)
	nameWithoutExt := strings.TrimSuffix(base, ext)

	// 读取目录中的所有文件
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	// 文件名前缀: {nameWithoutExt}_PART
	prefix := nameWithoutExt + "_PART"

	// 过滤符合 {nameWithoutExt}_PARTXXX{ext} 格式的文件
	var validFiles []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		// 检查扩展名是否匹配
		if !strings.HasSuffix(name, ext) {
			continue
		}
		// 移除扩展名后检查前缀
		nameNoExt := strings.TrimSuffix(name, ext)
		if !strings.HasPrefix(nameNoExt, prefix) {
			continue
		}
		// 检查后缀是否为3位数字
		suffix := strings.TrimPrefix(nameNoExt, prefix)
		if len(suffix) == 3 {
			if _, err := strconv.Atoi(suffix); err == nil {
				validFiles = append(validFiles, filepath.Join(dir, name))
			}
		}
	}

	// 排序文件（按文件名字母顺序）
	if len(validFiles) > 1 {
		sort.Strings(validFiles)
	}

	return validFiles
}

// outputFileModTimeSkew 容忍操作系统粗粒度文件时钟（如 Linux coarse timer / Windows 文件时间 tick）
// 导致的新建文件 ModTime 略早于 Go 高精度 time.Now() 的微小偏差，仅用于未采集基线快照时的回退校验。
const outputFileModTimeSkew = 50 * time.Millisecond

// outputFileSnapshot 记录本轮录制开始前磁盘上已存在文件的大小与修改时间，
// 用于在复用输出文件名时区分残留旧文件与本次录制新写入或更新的文件。
type outputFileSnapshot struct {
	size    int64
	modTime time.Time
}

type fileFingerprint struct {
	size    int64
	modTime time.Time
}

type currentOutputFile struct {
	expectedPath string
	actualPath   string
	size         int64
	exists       bool
	hasData      bool
}

func statOutputFile(path string) (int64, time.Time, bool) {
	fileInfo, err := os.Stat(path)
	if err != nil || fileInfo.IsDir() {
		return 0, time.Time{}, false
	}
	return fileInfo.Size(), fileInfo.ModTime(), true
}

// snapshotExistingOutputFiles 采集本轮录制开始前已存在的输出文件快照。
// 当使用 BililiveRecorder 时同时扫描已有的 _PARTxxx 文件；非录播姬路径仅检查期望路径，避免额外目录遍历。
func snapshotExistingOutputFiles(expectedFileName string, includeBililiveParts bool) map[string]outputFileSnapshot {
	baseline := make(map[string]outputFileSnapshot)
	if size, modTime, ok := statOutputFile(expectedFileName); ok {
		baseline[expectedFileName] = outputFileSnapshot{size: size, modTime: modTime}
	}
	if includeBililiveParts {
		for _, partPath := range findBililiveRecorderOutputFiles(expectedFileName) {
			if size, modTime, ok := statOutputFile(partPath); ok {
				baseline[partPath] = outputFileSnapshot{size: size, modTime: modTime}
			}
		}
	}
	return baseline
}

// isOutputFileFromCurrentSession 判断文件是否属于本次录制产生或更新的文件：
//   - 若已采集本轮启动前基线快照（baseline != nil）：
//     启动后新建的文件（不在基线中）直接视为本次文件，避免 1s/2s 精度文件系统截断与时钟回拨导致误过滤；
//     启动前已存在的文件仅在大小或修改时间发生变化时才视为本次录制写入，防止旧残留文件被误判为正在录制。
//   - 若未采集基线（baseline == nil，如直接构造结构体测试时）：
//     回退到基于 minModTime（含微小粗时钟容差）的修改时间校验。
func isOutputFileFromCurrentSession(path string, size int64, modTime time.Time, minModTime time.Time, baseline map[string]outputFileSnapshot) bool {
	if baseline != nil {
		prev, existedBefore := baseline[path]
		if !existedBefore {
			return true
		}
		return size != prev.size || !modTime.Equal(prev.modTime)
	}
	if minModTime.IsZero() {
		return true
	}
	return !modTime.Before(minModTime.Add(-outputFileModTimeSkew))
}

func inspectBililiveRecorderOutputFiles(expectedFileName string, minModTime time.Time, baseline map[string]outputFileSnapshot) (latestPath string, latestSize int64, exists bool, hasData bool) {
	partFiles := findBililiveRecorderOutputFiles(expectedFileName)
	for i := len(partFiles) - 1; i >= 0; i-- {
		size, modTime, ok := statOutputFile(partFiles[i])
		if !ok {
			continue
		}
		if !isOutputFileFromCurrentSession(partFiles[i], size, modTime, minModTime, baseline) {
			continue
		}
		if !exists {
			latestPath = partFiles[i]
			latestSize = size
			exists = true
		}
		if size > 0 {
			hasData = true
		}
		if exists && hasData {
			break
		}
	}
	return
}

func appendFileNameSuffix(fileName, suffix string) string {
	extension := filepath.Ext(fileName)
	return strings.TrimSuffix(fileName, extension) + suffix + extension
}

func prependFileNamePrefix(fileName, prefix string) string {
	dir, base := filepath.Split(fileName)
	return dir + prefix + base
}

func bililiveRecorderPart0FileName(fileName string) string {
	return appendFileNameSuffix(fileName, bililiveRecorderPart0Suffix)
}

func fixFlvOutputFileName(fileName string) string {
	return appendFileNameSuffix(fileName, fixFlvOutputSuffix)
}

// candidateOutputFilePathsForValidation 计算本次录制及内置后处理 Pipeline 实际可能生成的
// 候选输出与临时文件路径列表，供 Windows 兼容路径长度校验逐一检查。
// 当配置了 legacy CustomCommandline 时，自定义命令产物路径由用户脚本决定，不在静态校验范围内。
func candidateOutputFilePathsForValidation(
	fileName string,
	effectiveParserName string,
	onRecordFinished configs.OnRecordFinished,
	danmakuEnable bool,
) []string {
	recordedPath := fileName
	if effectiveParserName == bililive_recorder.Name {
		// 仅在实际使用 BililiveRecorder 解析器时，首个落盘文件才会追加 _PART000。
		recordedPath = bililiveRecorderPart0FileName(recordedPath)
	}

	candidates := make([]string, 0, 5)
	seen := make(map[string]struct{}, 5)
	addCandidate := func(path string) {
		if path == "" {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		candidates = append(candidates, path)
	}

	addCandidate(recordedPath)

	if danmakuEnable {
		// 弹幕录制会基于原始 fileName 生成同名 .ass 文件（如 .ts -> .ass 会多 1 个字符）。
		addCandidate(replaceFileExt(fileName, ".ass"))
	}

	if onRecordFinished.CustomCommandline != "" {
		return candidates
	}

	// 按 pipeline.ConvertLegacyConfig 的实际执行顺序推导各内置阶段的临时/输出文件路径。
	pipelineInputPath := recordedPath
	if onRecordFinished.FixFlvAtFirst && strings.EqualFold(filepath.Ext(pipelineInputPath), ".flv") {
		addCandidate(fixFlvOutputFileName(pipelineInputPath))
		// 若 FLV 修复拆分为多个分段，tools.FixFlvByBililiveRecorder 会去掉 ".fix_p" 形成 base001.flv
		// 再传给后续转换/烧录阶段，此处按最坏分段命名继续推导后续产物路径。
		pipelineInputPath = appendFileNameSuffix(pipelineInputPath, fixFlvMultiPartIndexSuffix)
	}

	if onRecordFinished.ConvertToMp4 && !strings.EqualFold(filepath.Ext(pipelineInputPath), ".mp4") {
		mp4Path := replaceFileExt(pipelineInputPath, ".mp4")
		addCandidate(prependFileNamePrefix(mp4Path, convertMp4TempPrefix))
		pipelineInputPath = mp4Path
	}

	if onRecordFinished.BurnSubtitles {
		mkvPath := utils.BurnedVideoPath(pipelineInputPath)
		addCandidate(prependFileNamePrefix(mkvPath, burnSubtitlesTempPrefix))
		pipelineInputPath = mkvPath
	}

	if onRecordFinished.SaveCover {
		addCandidate(replaceFileExt(pipelineInputPath, ".jpg"))
	}

	return candidates
}

func validateOutputFilePaths(paths []string) error {
	for _, path := range paths {
		if err := validateOutputFilePath(path); err != nil {
			return err
		}
	}
	return nil
}

// snapshotExistingOutputs 在 ParseLiveStream 开始前记录目标基础文件及既有录播姬分段文件快照，
// 用于在解析返回错误时区分“本次尝试新建/修改的输出”与“复用路径残留的历史旧文件”。
func snapshotExistingOutputs(fileName string, downloaderType configs.DownloaderType) map[string]fileFingerprint {
	snap := make(map[string]fileFingerprint)
	record := func(path string) {
		if stat, err := os.Stat(path); err == nil && !stat.IsDir() {
			snap[path] = fileFingerprint{
				size:    stat.Size(),
				modTime: stat.ModTime(),
			}
		}
	}
	record(fileName)
	if downloaderType == configs.DownloaderBililiveRecorder {
		for _, f := range findBililiveRecorderOutputFiles(fileName) {
			record(f)
		}
	}
	return snap
}

func isOutputProducedByAttempt(path string, stat os.FileInfo, existingSnap map[string]fileFingerprint) bool {
	if existingSnap == nil {
		return true
	}
	prev, existed := existingSnap[path]
	if !existed {
		return true
	}
	return stat.Size() != prev.size || !stat.ModTime().Equal(prev.modTime)
}

// resolveRecordedOutputFiles 统一解析本次录制实际产出的非空输出文件列表。
// 当使用录播姬下载器时，会检测 *_PARTXXX 分段文件，并在单分段且未启用 FixFlvAtFirst 时重命名为期望文件名。
// 当 existingSnap 非 nil（解析失败路径）时，仅返回本次尝试新建或实际更新过的文件，避免误处理复用路径上的历史旧文件。
func resolveRecordedOutputFiles(fileName string, downloaderType configs.DownloaderType, fixFlvAtFirst bool, logger *livelogger.LiveLogger, existingSnap map[string]fileFingerprint) []string {
	var outputFiles []string
	if downloaderType == configs.DownloaderBililiveRecorder {
		partFiles := findBililiveRecorderOutputFiles(fileName)
		var validPartFiles []string
		for _, f := range partFiles {
			if stat, err := os.Stat(f); err == nil && !stat.IsDir() && stat.Size() > 0 && isOutputProducedByAttempt(f, stat, existingSnap) {
				validPartFiles = append(validPartFiles, f)
			}
		}
		if len(validPartFiles) > 0 {
			outputFiles = validPartFiles
			if logger != nil {
				logger.Infof("检测到录播姬分段文件: %d 个", len(validPartFiles))
				for i, f := range validPartFiles {
					logger.Debugf("  分段 %d: %s", i, f)
				}
			}

			// 单文件重命名逻辑：
			// 1. 仅存在一个分段文件（_PART000）且为非空有效文件
			// 2. 未启用 FixFlvAtFirst（修复阶段会自行管理分段文件名）
			// 3. 在错误路径下，若目标基础文件本身为历史旧文件，避免重命名覆盖旧文件
			_, baseExistedBefore := existingSnap[fileName]
			if len(partFiles) == 1 && len(validPartFiles) == 1 && !fixFlvAtFirst && !baseExistedBefore {
				originalFileName := fileName
				partFileName := validPartFiles[0]
				if err := os.Rename(partFileName, originalFileName); err != nil {
					if logger != nil {
						logger.WithError(err).Warnf("无法将 %s 重命名为 %s，保留原文件名", partFileName, originalFileName)
					}
				} else {
					if logger != nil {
						logger.Infof("录播姬单文件重命名: %s -> %s", filepath.Base(partFileName), filepath.Base(originalFileName))
					}
					outputFiles = []string{originalFileName}
				}
			}
		}
	}

	if len(outputFiles) == 0 {
		if stat, err := os.Stat(fileName); err == nil && !stat.IsDir() && stat.Size() > 0 && isOutputProducedByAttempt(fileName, stat, existingSnap) {
			outputFiles = []string{fileName}
		}
	}

	return outputFiles
}

// runCustomCommandline 按输出文件逐个渲染并执行 legacy custom_commandline 后处理命令。
func (r *recorder) runCustomCommandline(cfg *configs.Config, info *live.Info, cmdStr string, ffmpegPath string, outputFiles []string, deleteSource bool) {
	customTmpl, errCmdTmpl := template.New("custom_commandline").Funcs(utils.GetFuncMap(cfg)).Parse(cmdStr)
	if errCmdTmpl != nil {
		r.getLogger().WithError(errCmdTmpl).Error("custom commandline parse failure")
		return
	}
	r.runCustomCommandlineWithContext(context.Background(), customTmpl, info, ffmpegPath, outputFiles, deleteSource)
}

func (r *recorder) runCustomCommandlineWithContext(ctx context.Context, customTmpl *template.Template, info *live.Info, ffmpegPath string, outputFiles []string, deleteSource bool) {
	var bash string
	var argsPrefix []string
	if runtime.GOOS == "windows" {
		bash = "cmd"
		argsPrefix = []string{"/C"}
	} else {
		bash = "sh"
		argsPrefix = []string{"-c"}
	}

	stdout := utils.NewDebugControlledWriter(os.Stdout)
	stderr := utils.NewDebugControlledWriter(os.Stderr)
	for _, outputFile := range outputFiles {
		buf := new(bytes.Buffer)
		if execErr := customTmpl.Execute(buf, struct {
			*live.Info
			FileName string
			Ffmpeg   string
		}{
			Info:     info,
			FileName: outputFile,
			Ffmpeg:   ffmpegPath,
		}); execErr != nil {
			r.getLogger().WithError(execErr).Errorf("failed to render custom commandline for %s", filepath.Base(outputFile))
			continue
		}
		renderedCmd := buf.String()
		args := append(append([]string{}, argsPrefix...), renderedCmd)
		r.getLogger().Debugf("start executing custom_commandline for %s: %s", filepath.Base(outputFile), renderedCmd)
		var execErr error
		if r.execCommand != nil {
			execErr = r.execCommand(bash, args, stdout, stderr)
		} else {
			execErr = runCustomCommand(ctx, bash, args)
		}
		if execErr != nil {
			r.getLogger().WithError(execErr).Debugf("custom commandline execute failure (%s %s)\n", bash, strings.Join(args, " "))
			continue
		}
		if deleteSource {
			if removeErr := os.Remove(outputFile); removeErr != nil && !os.IsNotExist(removeErr) {
				r.getLogger().WithError(removeErr).Warnf("删除源文件失败: %s", outputFile)
			}
		}
		r.getLogger().Debugf("end executing custom_commandline for %s: %s", filepath.Base(outputFile), renderedCmd)
	}
}

// removeEmptyRecordingOutputs 清理 0 字节的录制输出文件（含录播姬的空分段文件）。
func removeEmptyRecordingOutputs(fileName string, downloaderType configs.DownloaderType) {
	removeEmptyFile(fileName)
	if downloaderType == configs.DownloaderBililiveRecorder {
		for _, partFile := range findBililiveRecorderOutputFiles(fileName) {
			removeEmptyFile(partFile)
		}
	}
}

// resolveParserName 根据下载器类型返回实际使用的 parser 名称
// 实现回退逻辑：bililive-recorder -> ffmpeg -> native
func resolveParserName(downloaderType configs.DownloaderType, isFLV bool, logger *livelogger.LiveLogger) string {
	switch downloaderType {
	case configs.DownloaderBililiveRecorder:
		// BililiveRecorder 只支持 FLV 流
		if isFLV && isBililiveRecorderAvailable() {
			return bililive_recorder.Name
		}
		// 回退到 ffmpeg
		if logger != nil {
			if !isFLV {
				logger.Info("BililiveRecorder 不支持非 FLV 流，回退到 ffmpeg")
			} else {
				logger.Info("BililiveRecorder 工具不可用，回退到 ffmpeg")
			}
		}
		fallthrough

	case configs.DownloaderFFmpeg:
		// 检查 ffmpeg 是否可用（通过尝试获取路径）
		// 如果 ffmpeg 不可用，则回退到 native（仅限 FLV）
		if isFLV {
			// 对于 FLV 流，如果 ffmpeg 不可用，可以回退到 native
			return ffmpeg.Name
		}
		return ffmpeg.Name

	case configs.DownloaderNative:
		// Native parser 仅支持 FLV
		if isFLV {
			return flv.Name
		}
		// 非 FLV 流使用 ffmpeg
		if logger != nil {
			logger.Info("原生 FLV 解析器不支持非 FLV 流，使用 ffmpeg")
		}
		return ffmpeg.Name

	default:
		// 默认使用 ffmpeg
		return ffmpeg.Name
	}
}

func getDefaultFileNameTmpl() *template.Template {
	cfg := configs.GetCurrentConfig()
	return template.Must(template.New("filename").Funcs(utils.GetFuncMap(cfg)).
		Parse(`{{ .Live.GetPlatformCNName }}/{{ with .Live.GetOptions.NickName }}{{ . | filenameFilter }}{{ else }}{{ .HostName | filenameFilter }}{{ end }}/[{{ now | date "2006-01-02 15-04-05"}}][{{ .HostName | filenameFilter }}][{{ .RoomName | filenameFilter }}].flv`))
}

type Recorder interface {
	Start(ctx context.Context) error
	StartTime() time.Time
	GetStatus() (map[string]interface{}, error)
	Close()
	// CloseAndWait 关闭 recorder，并等待录制循环（parser 停止、弹幕停止与文件累积）退出；
	// 异步后处理（Pipeline 与 custom_commandline）在后台执行，不阻塞关闭屏障。
	CloseAndWait()
	// GetParserPID 获取当前 parser 进程的 PID
	// 如果 parser 未启动或不支持 PID 获取，返回 0
	GetParserPID() int
	// IsRecording 返回当前是否正在实际录制（输出文件已有数据写入）
	// 与 HasRecorder 不同：HasRecorder 只要 recorder 存在就返回 true（包括重试等待中），
	// IsRecording 仅在输出文件实际写入数据后才返回 true（排除 ffmpeg 因 404 等原因秒退的情况）
	IsRecording() bool
	// RequestSegment 请求在下一个关键帧处分段
	// 仅在使用 FLV 代理时有效
	// 返回 true 表示请求已接受，false 表示不支持或请求被拒绝
	RequestSegment() bool
	// HasFlvProxy 检查当前是否使用 FLV 代理
	HasFlvProxy() bool
	// CloseForRestart 用于分段重启场景：关闭 recorder 但不推送摘要，
	// 等待 run() 完全退出后返回已累积的录制文件列表
	CloseForRestart() []notify.RecordingFileDetail
	// SetInitialRecordedFiles 设置初始录制文件列表（从上一个 recorder 继承）
	SetInitialRecordedFiles(files []notify.RecordingFileDetail)
}

// danmakuRecorder 弹幕录制器接口，支持不同平台的实现
type danmakuRecorder interface {
	Start(ctx context.Context) error
	Stop()
	OutputFile() string
	GetCount() int
	IsRunning() bool
	GetStatus() map[string]interface{}
	SetBroadcastCallback(cb danmaku.DanmakuBroadcastCallback)
}

// 编译期接口断言
var (
	_ danmakuRecorder = (*danmaku.DanmakuRecorder)(nil)
	_ danmakuRecorder = (*danmaku.DouyinDanmakuRecorder)(nil)
	_ danmakuRecorder = (*danmaku.DouyuDanmakuRecorder)(nil)
	_ danmakuRecorder = (*danmaku.HuyaDanmakuRecorder)(nil)
)

// pipelineSharedState 封装可在分段重启时共享的 Pipeline 状态
// 分段重启时新旧 recorder 通过 redirect 链共享同一份状态，
// 确保旧任务的回调能正确递减新 recorder 的计数器
type pipelineSharedState struct {
	mu              sync.Mutex
	pendingCount    int                                 // 尚未完成的 Pipeline 任务数
	enqueued        bool                                // 是否有 Pipeline 任务已入队
	summarySent     bool                                // 摘要是否已发送（幂等保护）
	runExited       bool                                // run() 是否已退出（defer 中置位，回调中检查）
	details         []notify.RecordingFileDetail        // 收集的文件详情
	sourceNames     map[string]bool                     // 被 Pipeline 消费的原始文件名（用于合并时排除已删除的源文件）
	onAllTasksDone  func()                              // 所有任务完成时的回调（分段重启时设置）
	suppressSummary bool                                // 为 true 时，run() 退出不推送摘要（分段重启场景），用 mu 保护
	redirectedTo    atomic.Pointer[pipelineSharedState] // 分段重启时重定向到新 recorder 的共享状态
}

// resolveState 沿 redirect 链找到当前活跃的 pipelineSharedState。
// 使用无锁遍历 + 锁内验证的方式，避免与 TransferPipelineState 产生死锁。
// 返回时调用者持有 result.mu 锁。
func resolveState(state *pipelineSharedState) *pipelineSharedState {
	for {
		// 无锁遍历找到链尾候选（通过 atomic.Load 避免与写入端的数据竞争）
		final := state
		for next := final.redirectedTo.Load(); next != nil; next = final.redirectedTo.Load() {
			final = next
		}
		// 锁住候选状态，验证没有被并发重定向
		final.mu.Lock()
		if final.redirectedTo.Load() == nil {
			return final // 调用者持有 final.mu 锁
		}
		final.mu.Unlock()
	}
}

type recorder struct {
	Live       live.Live
	ed         events.Dispatcher
	cache      simplecache.Cache[live.Live, *live.Info]
	startTime  time.Time
	parser     parser.Parser
	parserLock *sync.RWMutex
	danmakuRec danmakuRecorder

	stop  chan struct{}
	state uint32

	// 当前录制文件信息（currentFileBaseline 一旦发布即不可变，仅在 setCurrentFilePath 中整体替换）
	currentFileLock     sync.RWMutex
	currentFilePath     string
	currentFileBaseline map[string]outputFileSnapshot

	// closeForRestart 标记当前 recorder 正在分段重启，run() 退出时不发送摘要。
	// 在 CloseForRestart 中设置（早于 Close），run() 的 defer 中检查。
	closeForRestart atomic.Bool

	// pipelineState 封装 Pipeline 相关的共享状态
	// 使用指针，分段重启时新旧 recorder 共享同一份状态
	pipelineState *pipelineSharedState

	// transferWg 用于分段重启时的摘要屏障。
	// RestartRecorder 在创建新 recorder 后 Add(1)，
	// TransferPipelineState 完成后 Done()。
	// sendAccumulatedSummary 在发送前 Wait()，确保旧分段状态已转入。
	// 非分段重启场景为 nil，Wait 是 no-op。
	transferWg *sync.WaitGroup

	// notifyWg 跟踪异步通知 goroutine（go sendAccumulatedSummary）。
	// 由 RecorderManager 持有，关闭流程中等待所有通知发送完成。
	notifyWg *sync.WaitGroup

	// 当前录制的流信息（来自平台 API）
	currentStreamInfo *live.AvailableStreamInfo

	// 当前录制使用的原始流 URL 和 Headers（供调试和前端展示）
	currentStreamURL     string
	currentStreamHeaders map[string]string

	// 实际流头部信息（来自 StreamProbe 探测）
	actualStreamInfo atomic.Pointer[streamprobe.StreamHeaderInfo]

	// 录制摘要兜底主播名快照：防止删除房间先于 run()/Pipeline 回调清理共享缓存时丢失主播名或跳过摘要
	lastHostName atomic.Pointer[string]

	// 累积的录制文件信息，待录制结束后统一推送摘要
	// recordedFilesMu 保护 recordedFiles 的并发访问：
	// run() goroutine 中的 accumulateRecordedFiles 和 RestartRecorder 中的
	// SetInitialRecordedFiles 可能并发操作此 slice
	recordedFilesMu sync.Mutex
	recordedFiles   []notify.RecordingFileDetail

	// done 在 run() 退出时关闭，用于 CloseForRestart / Manager.Close 等待 goroutine 完成
	done    chan struct{}
	started atomic.Bool
	// suppressSummary 已移入 pipelineSharedState，用 pipelineState.mu 保护

	retryLogMu              sync.Mutex
	lastRetryLogKey         string
	lastRetryLogAt          time.Time
	suppressedRetryLogCount int

	recordingErrorMu sync.RWMutex
	recordingError   string

	// 下面三项用于连续"秒退"时逐步拉长重试间隔，避免录不了的房间不间断敲平台取流接口。
	// consecutiveFastFailures/lastAttemptHeldStream 只被 run() 这一个 goroutine 读写
	// （tryRecord 是它的同步调用），因此不加锁；everHeldStream 需要跨分段重启传递，用原子类型。
	consecutiveFastFailures int
	everHeldStream          atomic.Bool
	lastAttemptHeldStream   bool

	// execCommand 执行自定义后处理命令的函数，默认使用 defaultExecCommand，便于单测按实例注入以避免全局数据竞争。
	execCommand func(name string, args []string, stdout, stderr io.Writer) error
}

func NewRecorder(ctx context.Context, live live.Live) (Recorder, error) {
	inst := instance.GetInstance(ctx)

	r := &recorder{
		Live:       live,
		cache:      inst.Cache,
		startTime:  time.Now(),
		ed:         inst.EventDispatcher.(events.Dispatcher),
		state:      begin,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		parserLock: new(sync.RWMutex),
		pipelineState: &pipelineSharedState{
			sourceNames: make(map[string]bool),
		},
	}
	if inst.Cache != nil {
		if info, err := inst.Cache.Get(live); err == nil && info != nil && info.HostName != "" {
			r.recordSummaryHostName(info.HostName)
		}
	}
	return r, nil
}

func (r *recorder) recordSummaryHostName(hostName string) {
	if hostName == "" {
		return
	}
	copied := hostName
	r.lastHostName.Store(&copied)
}

func (r *recorder) resolveSummaryHostName() (string, bool) {
	if r.cache != nil {
		if info, err := r.cache.Get(r.Live); err == nil && info != nil {
			if info.HostName != "" {
				r.recordSummaryHostName(info.HostName)
			}
			return info.HostName, true
		}
	}
	if snapshot := r.lastHostName.Load(); snapshot != nil {
		return *snapshot, true
	}
	return "", false
}

func (r *recorder) tryRecord(ctx context.Context) {
	r.tryRecordWithPostProcessContext(ctx, ctx)
}

func (r *recorder) tryRecordWithPostProcessContext(ctx, postProcessCtx context.Context) {
	// 每次重试前重置探测状态，避免上次录制的旧数据残留
	// （例如上次探测成功但本次流分辨率已变化）
	r.actualStreamInfo.Store(nil)
	// 早退（取流失败、FFmpeg 缺失等）同样算"这次没撑住"，由 run() 拉长下次重试间隔
	r.lastAttemptHeldStream = false

	cfg := configs.GetCurrentConfig()

	// 获取层级配置
	platformKey := configs.GetPlatformKeyFromUrl(r.Live.GetRawUrl())
	room, roomErr := cfg.GetLiveRoomByUrl(r.Live.GetRawUrl())
	if roomErr != nil {
		// 如果找不到房间配置，使用空的房间配置
		room = &configs.LiveRoom{Url: r.Live.GetRawUrl()}
	}
	resolvedConfig := cfg.ResolveConfigForRoom(room, platformKey)

	var streamInfos []*live.StreamUrlInfo
	var err error
	// 本轮偏好取这一次尝试开头解析好的值，不再重读全局配置：延迟解析要跑几百毫秒的平台
	// 请求，期间用户在面板点"切换清晰度"改的就是这个偏好，重读会让下面的最终选择与
	// 上面的解析顺序按两套偏好算，选中根本没解析过 Url 的候选。
	preference := resolvedConfig.StreamPreference
	// Bilibili/Soop 的取流结果会受 AudioOnly 影响。先固定一份不可变的 Options
	// 快照，取流结束后再核对录制相关选项的版本：若期间发生过变化，本轮流地址属于哪个模式
	// 已无法可靠判断，必须丢弃后重取，不能再和另一版本的解析参数混用。
	optionsControlAudioMode := live.RoomOptionsControlAudioMode(platformKey)
	var recordingOptions *live.Options
	if optionsControlAudioMode {
		recordingOptions = r.Live.GetOptions()
	}
	if streamInfos, err = r.getStreamInfosForRecording(preference); err == live.ErrNotImplemented {
		var urls []*url.URL
		// TODO: remove deprecated method GetStreamUrls
		//nolint:staticcheck
		if urls, err = r.Live.GetStreamUrls(); err == live.ErrNotImplemented {
			panic("GetStreamInfos and GetStreamUrls are not implemented for " + r.Live.GetPlatformCNName())
		} else if err == nil {
			streamInfos = utils.GenUrlInfos(urls, make(map[string]string))
		}
	}
	if err != nil || len(streamInfos) == 0 {
		if err != nil && r.stopRetryForExplicitOffline(err) {
			return
		}
		// 这里不再自己 sleep：重试节奏统一由 run() 的退避决定，
		// 保留固定的 5 秒只会让人误以为下限就是 5 秒。
		r.logStreamURLRetry(err, r.pendingRetryInterval())
		return
	}
	if optionsControlAudioMode && !live.SameRecordingOptions(recordingOptions, r.Live.GetOptions()) {
		r.logStreamURLRetry(errors.New("直播间选项在取流期间发生变化"), r.pendingRetryInterval())
		return
	}
	r.resetRetryLogState()

	var info *live.Info
	if r.cache != nil {
		info, _ = r.cache.Get(r.Live)
	}
	if info == nil {
		r.getLogger().Warn("直播间缓存信息缺失，跳过本轮录制尝试")
		return
	}
	if info.HostName != "" {
		r.recordSummaryHostName(info.HostName)
	}
	if optionsControlAudioMode && recordingOptions != nil {
		// 缓存修正与选项发布不是一个原子步骤，而且缓存也可能仍是轮询的旧结果。
		// 本轮文件名、扩展名和解析器参数必须全部使用取流时固定的同一份音频模式。
		recordingInfo := *info
		recordingInfo.AudioOnly = recordingOptions.AudioOnly
		info = &recordingInfo
	}

	tmpl := getDefaultFileNameTmpl()
	// 使用层级配置的 OutputTmpl
	if resolvedConfig.OutputTmpl != "" {
		_tmpl, errTmpl := template.New("user_filename").Funcs(utils.GetFuncMap(cfg)).Parse(resolvedConfig.OutputTmpl)
		if errTmpl == nil {
			tmpl = _tmpl
		}
	}

	buf := new(bytes.Buffer)
	if err = tmpl.Execute(buf, info); err != nil {
		// 文件名模板渲染失败通常是配置错误（如引用了不存在的字段），每次重试都会
		// 重复失败。请求 manager 仅回收该 recorder，避免无意义的 5s 重试风暴与
		// 日志刷屏，也不再被误计入活跃录制数；不要派发具有全局直播状态语义的
		// LiveEnd，否则会错误地提前结束仍在进行的 live session。
		r.getLogger().WithError(err).Error("failed to render filename, stopping recorder (check out_put_tmpl)")
		r.ed.DispatchEvent(events.NewEventWithSource(RecorderStopRequested, r.Live, r))
		return
	}
	// 使用层级配置的 OutPutPath
	fileName := filepath.Join(resolvedConfig.OutPutPath, buf.String())

	// 按本轮固定下来的偏好选流
	var streamInfo, fallback *live.StreamUrlInfo
	if platformKey == configs.PlatformKeyDouyin {
		streamInfo, fallback = r.selectDouyinStream(streamInfos, preference)
	} else {
		streamInfo = r.selectPreferredStream(streamInfos, preference)
	}
	if streamInfo == nil || streamInfo.Url == nil {
		// 选中的这一路没有播放地址：延迟解析的列表里除被解析的那一路之外只有元信息。
		// 走到这里说明本轮的输入已经不再自洽，绝不能继续往下解引用 Url，
		// 也不能持着 currentFileLock 崩掉整个录制线程（状态接口的读锁会一起挂住）。
		if streamInfo != nil {
			err = fmt.Errorf("清晰度 %s 尚未解析出播放地址", streamInfo.Quality)
		} else {
			err = fmt.Errorf("没有可用的播放流")
		}
		r.logStreamURLRetry(err, r.pendingRetryInterval())
		return
	}
	// 回退仅改变本次录制使用的流，保留完整列表供面板展示和下次重试。
	r.updateAvailableStreams(ctx, streamInfos)
	requireVideo := platformKey == configs.PlatformKeyDouyin && streamInfo.Quality == "real_origin"
	retry := r.recordSelectedStream(ctx, postProcessCtx, cfg, resolvedConfig, info, fileName, streamInfo, requireVideo)
	if retry && fallback != nil && ctx.Err() == nil && !r.isUserStopped() {
		r.getLogger().Warnf("抖音真原画不可用，回退至 %s (%s)", fallback.Quality, fallback.Format)
		r.actualStreamInfo.Store(nil)
		r.recordSelectedStream(ctx, postProcessCtx, cfg, resolvedConfig, info, fileName, fallback, false)
	}
}

// recordSelectedStream 只在所选流不可播放时请求回退，配置错误或正常停止不触发换流。
// 重新走一遍文件名、下载器和代理选择，确保从 HLS 回退到 FLV 时三者一致。
func (r *recorder) recordSelectedStream(ctx, postProcessCtx context.Context, cfg *configs.Config,
	resolvedConfig configs.ResolvedConfig, info *live.Info, fileName string,
	streamInfo *live.StreamUrlInfo, requireVideo bool) (retryWithFallback bool) {
	var err error
	url := streamInfo.Url

	if isStreamHLS(streamInfo.Format, url) {
		fileName = replaceFileExt(fileName, ".ts")
	}

	if info.AudioOnly {
		fileName = replaceFileExt(fileName, ".aac")
	}

	segmentFLV := shouldSegmentFLV(resolvedConfig.Feature, streamInfo.Format, url)
	fileName = resolveAvailableOutputFileName(fileName, segmentFLV)

	// 使用层级配置的下载器类型，并基于实际生效的解析器和后处理配置校验输出路径兼容性
	downloaderType := resolvedConfig.Feature.GetEffectiveDownloaderType()
	originalURL := url
	isFLV := segmentFLV || isStreamFLV(streamInfo.Format, originalURL)
	effectiveParserName := resolveParserName(downloaderType, isFLV, nil)
	pathsToValidate := candidateOutputFilePathsForValidation(
		fileName,
		effectiveParserName,
		resolvedConfig.OnRecordFinished,
		resolvedConfig.DanmakuEnable,
	)
	if err = validateOutputFilePaths(pathsToValidate); err != nil {
		if r.setRecordingError(err) {
			r.getLogger().WithError(err).Error("输出文件路径不兼容 Windows，已取消本次录制")
		} else {
			r.getLogger().WithError(err).Debug("输出文件路径仍不兼容 Windows，继续跳过本次录制")
		}
		return
	}
	r.clearRecordingError()

	r.saveCurrentStreamInfo(streamInfo)

	// 保存原始流 URL 和 Headers（供前端调试展示）
	r.currentFileLock.Lock()
	r.currentStreamURL = url.String()
	r.currentStreamHeaders = streamInfo.HeadersForDownloader
	r.currentFileLock.Unlock()

	outputPath, _ := filepath.Split(fileName)
	if err = mkdir(outputPath); err != nil {
		r.getLogger().WithError(err).Errorf("failed to create output path[%s]", outputPath)
		return
	}
	parserCfg := map[string]string{
		"timeout_in_us": strconv.Itoa(resolvedConfig.TimeoutInUs),
		"audio_only":    strconv.FormatBool(info.AudioOnly),
	}

	// 纯音频录制不等待视频关键帧，也不因被丢弃的视频轨改变配置而切段。
	if segmentFLV && !info.AudioOnly {
		parserCfg["use_flv_proxy"] = "true"
	}

	if streamInfo.Format != "" {
		parserCfg["stream_format"] = streamInfo.Format
	}

	// 预测本次录制最终使用的 parser：除显式选择 ffmpeg 外，bililive-recorder（工具不可用
	// 或非 FLV 流）与 native（非 FLV 流）在回退后同样会使用 ffmpeg。传 nil logger 避免与
	// 后续 newParser 内部的回退日志重复。
	// 若最终会用 ffmpeg，则先按当前直播间的层级配置验证路径；房间/平台级
	// ffmpeg_path 可能在全局 FFmpeg 状态为 not_found 时仍然可用，不能用全局状态
	// 直接否决。只有当前直播间实际取不到 FFmpeg 且后台仍在 checking/downloading
	// 时才等待；终态后仍取不到则直接返回，不再连接上游 / 启动 StreamProbe，避免
	// FFmpeg 缺失或下载失败时每 5 秒重试都触碰直播源、触发平台限流。
	usesFFmpeg := effectiveParserName == ffmpeg.Name
	if usesFFmpeg {
		_, ffmpegPathErr := utils.GetFFmpegPathForLive(ctx, r.Live)
		ffmpegState := tools.GetFFmpegStatus().State
		if ffmpegPathErr != nil && resolvedConfig.FfmpegPath != "" {
			r.getLogger().WithError(ffmpegPathErr).Warn("配置的 FFmpeg 路径不可用，本次录制跳过")
			return
		}
		if ffmpegPathErr != nil && (ffmpegState == "checking" || ffmpegState == "downloading") {
			if waitErr := tools.WaitFFmpegAsyncInitDone(ctx, r.stop); waitErr != nil {
				r.getLogger().WithError(waitErr).Warn("等待 FFmpeg 就绪被中断，放弃本次录制")
				return
			}
			_, ffmpegPathErr = utils.GetFFmpegPathForLive(ctx, r.Live)
		}
		if ffmpegPathErr != nil {
			r.getLogger().WithError(ffmpegPathErr).Warn("FFmpeg 不可用，本次录制跳过，等待下次重试")
			return
		}
	}

	// StreamProbe 探测：仅对 FLV 流使用代理探测
	// HLS 是分段 HTTP 请求协议，无法通过单一 HTTP 代理转发
	//
	// 使用前面已保存的 originalURL 与 isFLV：后续代理启动后 url 变量会被替换为 localhost 代理地址（路径固定为 /stream），
	// 但 newParser 需要基于原始流 URL 与显式 Format 选择下载器类型。
	//
	// 断线重连（feature.ffmpeg_reconnect）只在本次录制最终由 FFmpeg 下载时生效，做法取决于 FFmpeg 连的是谁：
	//   - FLV 流：FFmpeg 读取的是本地探测代理，由代理重连上游并接续时间戳（见 streamprobe.ReconnectConfig），
	//     FFmpeg 看到的始终是同一条连续的流。此时不能再给 FFmpeg 传 -reconnect：它只会作用在本地回环
	//     连接上，到不了直播源；而且 FFmpeg 8.x 重连后遇到新的 FLV 文件头会把时间戳算坏并报错退出。
	//     探测代理启动失败、回退到直连上游时同理，不重连。
	//   - 其余 http(s) 流：FFmpeg 直连上游，使用它自身的 -reconnect 参数。
	reconnect := resolvedConfig.Feature.FfmpegReconnect && usesFFmpeg
	if reconnect && !isFLV && !isStreamHLS(streamInfo.Format, originalURL) && streamprobe.LooksLikeFLV(url, streamInfo.Format) {
		// 路径里没有 .flv，但查询参数（format=flv）或流信息标明是 FLV：同样必须交给探测代理，
		// 否则会落到 FFmpeg 自身的 -reconnect 上。只在开启重连时放宽，未开启时取流路径保持原样。
		isFLV = true
	}
	if reconnect && !isFLV {
		parserCfg["ffmpeg_reconnect"] = "true"
	}
	if isFLV {
		// FLV 流：启动探测代理
		probeConfig := streamprobe.Config{
			UpstreamURL: url,
			Headers:     streamInfo.HeadersForDownloader,
			Format:      streamInfo.Format,
			OnProbed: func(info *streamprobe.StreamHeaderInfo) {
				r.actualStreamInfo.Store(info)
				r.getLogger().Infof("流探测完成: 编码=%s, 分辨率=%s, 帧率=%.1f, 状态=%s",
					info.VideoCodec, info.Resolution(), info.FrameRate, info.ProbeStatus())
			},
			OnProbeError: func(err error, msg string) {
				if err != nil {
					r.getLogger().Warnf("流探测警告: %s: %v", msg, err)
				} else {
					r.getLogger().Warnf("流探测警告: %s", msg)
				}
				// 探测出错时也设置状态，避免永远显示"探测中"
				r.actualStreamInfo.CompareAndSwap(nil, &streamprobe.StreamHeaderInfo{
					Unsupported:    true,
					UnsupportedMsg: fmt.Sprintf("流探测失败: %s", msg),
				})
			},
			Logger: r.getLogger(),
		}
		if reconnect {
			// 以下载器的读超时为基准：代理必须赶在 FFmpeg 的 -rw_timeout 触发之前恢复数据或放弃
			probeConfig.Reconnect = streamprobe.NewReconnectConfig(time.Duration(resolvedConfig.TimeoutInUs) * time.Microsecond)
		}

		if requireVideo {
			probeConfig.VideoStartTimeout = douyinVideoStartTimeout
		}
		probe := streamprobe.New(probeConfig)
		if probeErr := probe.Start(ctx); probeErr != nil {
			if requireVideo {
				r.getLogger().Warn("抖音真原画 FLV 连接失败或未检测到视频帧")
				return true
			}
			// 探测代理启动失败不应影响录制，回退到直连上游
			if reconnect {
				r.getLogger().WithError(probeErr).Warn("流探测代理启动失败，将直接连接上游（本次录制不支持断线重连）")
			} else {
				r.getLogger().WithError(probeErr).Warn("流探测代理启动失败，将直接连接上游")
			}
			r.actualStreamInfo.Store(&streamprobe.StreamHeaderInfo{
				Unsupported:    true,
				UnsupportedMsg: fmt.Sprintf("流探测代理启动失败: %v", probeErr),
			})
		} else {
			// 代理启动成功，用代理 URL 替换原始 URL
			defer probe.Stop()
			if probe.GetHeaderInfo() == nil {
				// 头部探测失败时 StreamProbe 透传原始数据，不能强制按 FLV 标签解析。
				delete(parserCfg, "use_flv_proxy")
			}
			streamInfo = &live.StreamUrlInfo{
				Url:                  probe.LocalURL(),
				HeadersForDownloader: nil, // 本地代理不需要 headers
				Format:               streamInfo.Format,
				Quality:              streamInfo.Quality,
				Description:          streamInfo.Description,
				Codec:                streamInfo.Codec,
				Width:                streamInfo.Width,
				Height:               streamInfo.Height,
				Bitrate:              streamInfo.Bitrate,
				Vbitrate:             streamInfo.Vbitrate,
				FrameRate:            streamInfo.FrameRate,
			}
			url = probe.LocalURL()
		}
	} else if requireVideo && isStreamHLS(streamInfo.Format, originalURL) {
		probeCtx, cancel := context.WithTimeout(ctx, douyinVideoStartTimeout)
		hlsInfo, probeErr := streamprobe.ProbeHLSVideo(probeCtx, url, streamInfo.HeadersForDownloader)
		cancel()
		if probeErr != nil || hlsInfo == nil || !hlsInfo.HasVideoFrame {
			r.getLogger().Warn("抖音真原画 HLS 连接失败或未检测到视频")
			return true
		}
		r.actualStreamInfo.Store(hlsInfo)
	} else if isStreamHLS(streamInfo.Format, originalURL) {
		if r.Live.GetPlatformCNName() == "SOOP" {
			hlsFilterProxy, proxyErr := hlsproxy.New(url, streamInfo.HeadersForDownloader, true)
			if proxyErr != nil {
				r.getLogger().WithError(proxyErr).Warn("Soop HLS 过滤代理启动失败，将直接使用上游 m3u8")
			} else if proxyErr = hlsFilterProxy.Start(ctx); proxyErr != nil {
				r.getLogger().WithError(proxyErr).Warn("Soop HLS 过滤代理运行失败，将直接使用上游 m3u8")
			} else {
				defer hlsFilterProxy.Stop()
				streamInfo = &live.StreamUrlInfo{
					Url:                       hlsFilterProxy.LocalURL(),
					HeadersForDownloader:      nil,
					Format:                    streamInfo.Format,
					Quality:                   streamInfo.Quality,
					Description:               streamInfo.Description,
					Codec:                     streamInfo.Codec,
					Width:                     streamInfo.Width,
					Height:                    streamInfo.Height,
					Bitrate:                   streamInfo.Bitrate,
					Vbitrate:                  streamInfo.Vbitrate,
					FrameRate:                 streamInfo.FrameRate,
					Name:                      streamInfo.Name,
					AudioCodec:                streamInfo.AudioCodec,
					AttributesForStreamSelect: streamInfo.AttributesForStreamSelect,
				}
				url = hlsFilterProxy.LocalURL()
				r.getLogger().Info("Soop HLS 过滤代理已启用，将自动跳过 preloading 分片")
			}
		}

		// HLS 流：不使用代理，异步探测第一个 TS 分段的头部信息
		// 使用 tryRecord 的 ctx，当录制结束/重试时自动取消探测
		go func(probeCtx context.Context) {
			hlsInfo, probeErr := streamprobe.ProbeHLS(probeCtx, url, streamInfo.HeadersForDownloader, r.getLogger())
			if probeErr != nil {
				// context 取消不算真正的错误，不需要打印
				if probeCtx.Err() != nil {
					return
				}
				r.getLogger().Warnf("HLS 流探测失败: %v", probeErr)
				// 探测失败也设置一个状态，避免永远 pending
				r.actualStreamInfo.Store(&streamprobe.StreamHeaderInfo{
					Unsupported:    true,
					UnsupportedMsg: fmt.Sprintf("HLS 探测失败: %v", probeErr),
				})
				return
			}
			r.actualStreamInfo.Store(hlsInfo)
			r.getLogger().Infof("HLS 流探测完成: 编码=%s, 分辨率=%s, 帧率=%.1f",
				hlsInfo.VideoCodec, hlsInfo.Resolution(), hlsInfo.FrameRate)
		}(ctx)
	} else {
		// 其他格式：标记为不支持
		r.actualStreamInfo.Store(&streamprobe.StreamHeaderInfo{
			Unsupported:    true,
			UnsupportedMsg: "该流格式暂不支持头部数据探测",
		})
	}

	// 使用原始 URL 而非代理 URL 来判断下载器类型
	// 代理 URL 路径为 /stream，无法正确判断是否为 FLV 流
	p, err := newParser(originalURL, downloaderType, parserCfg, r.getLogger())
	if err != nil {
		r.getLogger().WithError(err).Error("failed to init parse")
		return
	}
	if !r.setAndCloseParser(p) {
		return
	}
	parseStartedAt := time.Now()
	r.setStartTime(parseStartedAt)

	// 弹幕录制（支持哔哩哔哩、抖音、斗鱼、虎牙平台）
	if resolvedConfig.DanmakuEnable {
		switch r.Live.GetPlatformCNName() {
		case "哔哩哔哩":
			r.startDanmakuRecorder(ctx, fileName, "哔哩哔哩", resolvedConfig,
				func(rid, cookies, assFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder {
					return danmaku.NewDanmakuRecorder(extractRoomIDFromUrl(r.Live.GetRawUrl()), cookies, assFile, cfg, logger)
				})
		case "抖音":
			r.startDanmakuRecorder(ctx, fileName, "抖音", resolvedConfig,
				func(rid, cookies, assFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder {
					return danmaku.NewDouyinDanmakuRecorder(rid, cookies, assFile, cfg, logger)
				})
		case "斗鱼":
			r.startDanmakuRecorder(ctx, fileName, "斗鱼", resolvedConfig,
				func(rid, cookies, assFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder {
					return danmaku.NewDouyuDanmakuRecorder(rid, cookies, assFile, cfg, logger)
				})
		case "虎牙":
			r.startDanmakuRecorder(ctx, fileName, "虎牙", resolvedConfig,
				func(rid, _, assFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder {
					return danmaku.NewHuyaDanmakuRecorder(rid, assFile, cfg, logger)
				})
		}
	} else {
		r.clearDanmakuRecorder()
	}

	// 设置当前录制文件路径
	r.setCurrentFilePath(fileName)
	stopRecordingWatch := r.watchRecordingActive(ctx)

	// 在开始拉流前记录已有同名/分段文件快照，避免解析失败时将复用路径上的历史旧文件误判为本次产出
	existingOutputs := snapshotExistingOutputs(fileName, downloaderType)

	r.getLogger().Debugln("Start ParseLiveStream(" + url.String() + ", " + fileName + ")")
	err = r.parser.ParseLiveStream(ctx, streamInfo, r.Live, fileName)

	becameRecording := stopRecordingWatch()
	// 清除当前录制文件路径
	r.setCurrentFilePath("")
	// 本次拉流曾实际写入数据、且录制器并未停止时（流中断即将进入重试），
	// 通知前端从「录制中」切回「录制准备中」；若正在关闭则由 RecorderStop 负责通知。
	if becameRecording && !r.isStopped() && ctx.Err() == nil && r.ed != nil {
		r.ed.DispatchEvent(events.NewEvent(RecorderRecordingStateChanged, r.Live))
	}

	// 停止弹幕录制
	r.currentFileLock.RLock()
	dmRec := r.danmakuRec
	r.currentFileLock.RUnlock()
	dmFile := ""
	if dmRec != nil {
		dmFile = dmRec.OutputFile()
		dmRec.Stop()
	}

	// 本次尝试是否"撑住过"由 run() 用来决定重试间隔：能持续拉流说明源可用，
	// 连续秒退则说明源此刻录不了，应该把下一次尝试推后。
	r.lastAttemptHeldStream = time.Since(parseStartedAt) >= fastFailThreshold

	r.getLogger().Debugln("End ParseLiveStream(" + url.String() + ", " + fileName + ")")
	cmdStr := strings.TrimSpace(resolvedConfig.OnRecordFinished.CustomCommandline)
	var outputFiles []string
	if err == nil {
		removeEmptyRecordingOutputs(fileName, downloaderType)
		// 真原画下载器即使正常退出，也可能没写出任何数据，不能把同名历史文件算作本次产出。
		if !requireVideo {
			existingOutputs = nil
		}
		outputFiles = resolveRecordedOutputFiles(fileName, downloaderType, resolvedConfig.OnRecordFinished.FixFlvAtFirst, r.getLogger(), existingOutputs)
	} else if r.isUserStopped() {
		// LiveEnd/Close 会先关闭 r.stop 再调用 parser.Stop()：FFmpeg 若未能在 3 秒内
		// 响应 stdin 的 "q" 退出请求（例如直播存在延迟缓冲、仍在阻塞读取网络数据），
		// 会被强制 SIGKILL，此处的 err 即为该次强制终止（如 "signal: killed"）。
		// 这种情况下已经写入的部分数据仍然有效，若直接 return 会把它们遗弃为
		// 一个未经过 fix_flv/convert_mp4 修复、往往无法直接播放的 FLV。
		// 因此只要是主动停止且存在本次产出的非空输出文件（含录播姬的 *_PARTXXX 分段文件），
		// 就继续走下面的后处理流程，尽量保留已录制内容。
		removeEmptyRecordingOutputs(fileName, downloaderType)
		outputFiles = resolveRecordedOutputFiles(fileName, downloaderType, resolvedConfig.OnRecordFinished.FixFlvAtFirst, r.getLogger(), existingOutputs)
		if len(outputFiles) == 0 {
			r.getLogger().WithError(err).Info("录制被主动停止中断，未产生非空输出文件，跳过后处理")
			if elapsed := time.Since(parseStartedAt); elapsed < fastFailThreshold {
				cleanupOrphanedDanmakuFiles(dmFile)
			}
			return
		}
		r.getLogger().WithError(err).Warn("录制被主动停止中断（可能是直播延迟导致 FFmpeg 被强制终止），尝试对已写入的部分文件进行后处理")
	} else {
		r.getLogger().WithError(err).Error("failed to parse live stream")
		// 先清理 0 字节视频文件，再检测本次尝试产出的非空输出；
		// 避免 0 字节视频文件被误判为“存在对应视频文件”从而阻碍孤立 .ass 清理。
		removeEmptyRecordingOutputs(fileName, downloaderType)
		// 真原画已经写出非空文件时不能用同名的回退录制覆盖它。
		if len(cmdStr) > 0 || requireVideo {
			outputFiles = resolveRecordedOutputFiles(fileName, downloaderType, resolvedConfig.OnRecordFinished.FixFlvAtFirst, r.getLogger(), existingOutputs)
		}
		if len(outputFiles) == 0 {
			// 视频流快速失败时（如 404），清理没有对应视频文件的残留弹幕
			if elapsed := time.Since(parseStartedAt); elapsed < fastFailThreshold {
				cleanupOrphanedDanmakuFiles(dmFile)
			}
			return requireVideo
		}
		r.getLogger().Warnf("录制结束时发生错误，但检测到 %d 个输出文件，继续后处理", len(outputFiles))
	}

	// 无有效视频输出时直接跳过后处理，同时不再累积无关联视频的 .ass 弹幕文件
	if len(outputFiles) == 0 {
		r.getLogger().Warn("没有找到任何输出文件，跳过后处理")
		return requireVideo
	}

	// 录制成功或主动停止挽救路径，均需累积非空弹幕文件（避免摘要与分段交接遗漏弹幕）
	if dmFile != "" {
		if fi, dmErr := os.Stat(dmFile); dmErr == nil && fi.Size() > 0 {
			r.accumulateRecordedFiles(dmFile)
		}
	}

	// 使用层级配置的 OnRecordFinished
	if len(cmdStr) > 0 {
		// 累积录制文件信息（legacy 路径），待录制结束后统一推送摘要
		r.accumulateRecordedFiles(outputFiles...)

		customTmpl, errCmdTmpl := template.New("custom_commandline").Funcs(utils.GetFuncMap(cfg)).Parse(cmdStr)
		if errCmdTmpl != nil {
			r.getLogger().WithError(errCmdTmpl).Error("custom commandline parse failure")
			return
		}

		ffmpegPath := ""
		// legacy custom_commandline 只有在模板确实引用 .Ffmpeg 时才需要等待 / 查找
		// FFmpeg；纯上传、通知等无关命令不应被首次启动的 FFmpeg 下载阻塞。
		if strings.Contains(cmdStr, ".Ffmpeg") {
			// 先按当前直播间的层级配置查找 FFmpeg：若房间/平台/全局已配置可用路径
			// 或系统 PATH 已就绪，无需等待全局 FFmpeg 异步下载，也不受已关闭的 r.stop 影响。
			var ffmpegErr error
			ffmpegPath, ffmpegErr = utils.GetFFmpegPathForLive(ctx, r.Live)
			if ffmpegErr != nil && resolvedConfig.FfmpegPath == "" {
				// 仅在未显式指定 ffmpeg_path 且后台仍在异步初始化时等待：
				// - 录制尚未被主动停止时传入 r.stop，保持可响应后续用户停止或分段重启信号；
				// - 已被主动停止（挽救路径）时 r.stop 已关闭，传入 nil 并附带有界超时，
				//   既避免被已关闭的 r.stop 立即中断，又防止后台下载卡住导致收尾无限挂起。
				waitCtx := ctx
				var waitCancel context.CancelFunc
				var stopCh <-chan struct{}
				if r.isUserStopped() {
					waitCtx, waitCancel = context.WithTimeout(ctx, salvageFFmpegWaitTimeout)
				} else {
					stopCh = r.stop
				}
				waitErr := tools.WaitFFmpegAsyncInitDone(waitCtx, stopCh)
				if waitCancel != nil {
					waitCancel()
				}
				if waitErr != nil {
					r.getLogger().WithError(waitErr).Warn("等待 FFmpeg 就绪被中断，跳过后处理命令")
					return
				}
				ffmpegPath, ffmpegErr = utils.GetFFmpegPathForLive(ctx, r.Live)
			}
			if ffmpegErr != nil {
				r.getLogger().WithError(ffmpegErr).Error("failed to find ffmpeg")
				return
			}
		}

		// custom_commandline 为用户自定义外部命令，耗时无边界且可能永不退出；
		// 先在同步阶段登记所有输出文件路径占用（确保早于关闭屏障解除，新一轮录制会自动分配独占路径），
		// 再放到应用级 context 控制的后台协程执行，避免阻塞 CloseAndWait / CloseForRestart。
		infoSnapshot := cloneLiveInfoForPostProcess(info)
		deleteFlv := resolvedConfig.OnRecordFinished.DeleteFlvAfterConvert
		filesToProcess := append([]string(nil), outputFiles...)
		releaseFns := make([]func(), 0, len(filesToProcess))
		for _, outputFile := range filesToProcess {
			releaseFns = append(releaseFns, acquireCustomCmdPath(outputFile))
		}
		releaseAllPaths := func() {
			for _, release := range releaseFns {
				release()
			}
		}
		cmdBaseCtx := postProcessCtx
		if inst := instance.GetInstance(postProcessCtx); inst != nil && inst.Ctx != nil {
			cmdBaseCtx = inst.Ctx
		} else if r.isUserStopped() {
			// 未挂载应用级 inst.Ctx 的单测/独立调用场景下，主动停止挽救不应被已取消的局部 ctx 中断。
			cmdBaseCtx = context.WithoutCancel(postProcessCtx)
		}
		bilisentry.GoWithContext(cmdBaseCtx, func(cmdCtx context.Context) {
			defer releaseAllPaths()
			r.runCustomCommandlineWithContext(cmdCtx, customTmpl, infoSnapshot, ffmpegPath, filesToProcess, deleteFlv)
		})
	} else {
		// 使用新的 Pipeline 系统处理后处理任务
		inst := instance.GetInstance(ctx)

		// 累积录制文件信息，待录制结束后统一推送摘要
		r.accumulateRecordedFiles(outputFiles...)

		// 获取 PipelineManager
		pipelineManager := pipeline.GetManager(inst)
		if pipelineManager == nil {
			r.getLogger().Warn("pipeline manager not available, skipping post-processing")
			return
		}

		// 将旧配置转换为 Pipeline 配置
		pipelineConfig := pipeline.GetEffectivePipelineConfig(&resolvedConfig.OnRecordFinished)

		// 如果没有配置任何处理阶段，跳过
		if len(pipelineConfig.Stages) == 0 {
			r.getLogger().Debug("no pipeline stages configured, skipping post-processing")
			return
		}

		// 先递增 pending 计数（在入队前，避免任务被异步调度完成后回调递减到 -1）
		r.pipelineState.mu.Lock()
		r.pipelineState.pendingCount++
		r.pipelineState.mu.Unlock()

		// 入队 Pipeline 任务
		if err := pipelineManager.EnqueueRecordingTask(info, pipelineConfig, outputFiles, r.onPipelineTaskComplete); err != nil {
			r.getLogger().WithError(err).Error("failed to enqueue pipeline task")
			// 入队失败，回滚计数
			r.pipelineState.mu.Lock()
			r.pipelineState.pendingCount--
			r.pipelineState.mu.Unlock()
		} else {
			r.pipelineState.enqueued = true
			// 记录 Pipeline 阶段顺序
			var stageNames []string
			for _, stage := range pipelineConfig.Stages {
				stageNames = append(stageNames, stage.Name)
			}
			r.getLogger().Infof("pipeline task enqueued: %d files, stages: %v", len(outputFiles), stageNames)
		}
	}
	return false
}

// danmakuRecorderFactory 弹幕录制器工厂函数类型
type danmakuRecorderFactory func(roomID, cookies, outputFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder

// clearDanmakuRecorder 在新一段开始前移除旧录制器，避免本次未能启动时重复处理上一段的字幕。
func (r *recorder) clearDanmakuRecorder() {
	r.currentFileLock.Lock()
	old := r.danmakuRec
	r.danmakuRec = nil
	r.currentFileLock.Unlock()
	if old != nil {
		old.Stop()
	}
}

// startDanmakuRecorder 解析房间 ID 并启动当前分段的弹幕录制器。
func (r *recorder) startDanmakuRecorder(ctx context.Context, fileName, platform string, resolvedConfig configs.ResolvedConfig, factory danmakuRecorderFactory) {
	r.clearDanmakuRecorder()
	assFile := replaceFileExt(fileName, ".ass")
	cookies := extractCookiesString(r.Live)

	var roomID string
	switch platform {
	case "哔哩哔哩":
		if id := extractRoomIDFromUrl(r.Live.GetRawUrl()); id > 0 {
			roomID = strconv.Itoa(id)
		}
	case "抖音":
		roomID = extractDouyinRoomID(r.Live)
	case "斗鱼":
		roomID = extractDouyuRoomID(r.Live)
	case "虎牙":
		if provider, ok := r.Live.(interface{ GetRoomID() string }); ok {
			roomID = provider.GetRoomID()
		}
	}

	if roomID == "" {
		r.getLogger().Warn("弹幕录制已启用但无法解析房间ID: " + r.Live.GetRawUrl())
		return
	}

	r.getLogger().Infof("弹幕录制已启用，房间ID: %s, 输出: %s", roomID, assFile)
	rec := factory(roomID, cookies, assFile, resolvedConfig.Danmaku, r.getLogger().Entry)
	// 设置弹幕广播回调，将消息通过 SSE 推送到前端
	if broadcastDanmakuFunc != nil {
		liveId := r.Live.GetLiveId()
		rec.SetBroadcastCallback(func(msgType, username, content string, extra map[string]interface{}) {
			broadcastDanmakuFunc(liveId, msgType, username, content, extra)
		})
	}

	if dmErr := rec.Start(ctx); dmErr != nil {
		r.getLogger().WithError(dmErr).Warn("弹幕录制启动失败，继续录制视频")
		return
	}

	r.currentFileLock.Lock()
	r.danmakuRec = rec
	r.currentFileLock.Unlock()
}

// stopRetryForExplicitOffline 在平台已明确给出"已下播"信号时补发一次 LiveEnd，
// 让 recorder manager 走正常回收流程，避免 recorder 永久停留在"录制准备中"。
func (r *recorder) stopRetryForExplicitOffline(err error) bool {
	if !errors.Is(err, live.ErrLiveOffline) {
		return false
	}
	r.getLogger().WithError(err).Info("stream source explicitly reported offline, dispatching LiveEnd")
	r.ed.DispatchEvent(events.NewEventWithSource(listeners.LiveEnd, r.Live, r))
	return true
}

// getStreamInfosForRecording 取得本次录制可用的流列表。
// 平台支持"先列候选、只解析选中的那一路"时优先走那条路径：Soop 每一档清晰度都要单独申请
// 一次播放凭证并查一次调度接口，全量解析的请求量随档位成倍增长，而每次录制实际只用一路。
// 候选里除了被选中的一路之外只有元信息（Url 为空），面板的清晰度列表因此仍然完整。
func (r *recorder) getStreamInfosForRecording(preference configs.StreamPreference) ([]*live.StreamUrlInfo, error) {
	resolver, ok := r.Live.(live.DeferredStreamResolver)
	if !ok {
		return r.Live.GetStreamInfos()
	}
	candidates, err := resolver.ListStreamCandidates()
	if err != nil {
		if errors.Is(err, live.ErrNotImplemented) {
			return r.Live.GetStreamInfos()
		}
		return nil, err
	}

	ordered := orderStreamsByPreference(candidates, preference)
	var firstErr error
	for i, candidate := range ordered {
		if err := resolver.ResolveStreamCandidate(candidate); err != nil {
			wrapped := fmt.Errorf("清晰度 %s: %w", candidate.Quality, err)
			if errors.Is(err, live.ErrLiveOffline) {
				// 房间在列完候选之后、解析这一档的几百毫秒里下播了：换别的档位同样取不到流，
				// 立即上抛让 stopRetryForExplicitOffline 收手，既不重试也不再敲剩下的档位。
				return nil, wrapped
			}
			if firstErr == nil {
				firstErr = wrapped
			}
			r.getLogger().WithError(err).Debugf("候选清晰度 %s 取流失败，尝试下一档", candidate.Quality)
			continue
		}
		// ordered[:i] 是本次尝试失败的高优先档位，与全量解析一样剔除；
		// ordered[i+1:] 没有尝试过，保留其元信息供面板展示可选档位。
		streams := make([]*live.StreamUrlInfo, 0, len(ordered))
		streams = append(streams, candidate)
		return append(streams, ordered[i+1:]...), nil
	}
	// 所有候选都解析失败：直接把第一路的错误上抛，由 run() 的退避拉长下一轮间隔。
	// 不再顺手全量解析一遍——那等于在同一次尝试里把每一档的凭证与调度请求再敲一次，
	// 而"全部失败"恰恰是最需要少发请求的状态（未登录、凭证被拒、调度异常）。
	// 候选与平台档位对不上时会由下一轮重新列候选自愈，代价是一轮退避间隔。
	if firstErr == nil {
		firstErr = fmt.Errorf("soop 未返回任何可解析的清晰度")
	}
	return nil, firstErr
}

// orderStreamsByPreference 按偏好分值从高到低排序，分值相同保持平台返回的先后顺序，
// 使"依次尝试"选出的第一路等于 selectPreferredStream 在全量列表上的选择结果。
func orderStreamsByPreference(candidates []*live.StreamUrlInfo, preference configs.StreamPreference) []*live.StreamUrlInfo {
	if preference.Quality == nil && preference.Attributes == nil {
		return candidates
	}
	ordered := append([]*live.StreamUrlInfo(nil), candidates...)
	sort.SliceStable(ordered, func(a, b int) bool {
		return streamPreferenceScore(ordered[a], preference) > streamPreferenceScore(ordered[b], preference)
	})
	return ordered
}

func (r *recorder) selectPreferredStream(streamInfos []*live.StreamUrlInfo, preference configs.StreamPreference) (ret *live.StreamUrlInfo) {
	// 如果没有可用流，直接返回 nil
	if len(streamInfos) == 0 {
		return nil
	}

	// 如果未配置流偏好（Quality 和 Attributes 均为 nil），直接返回第一个流
	if preference.Quality == nil && preference.Attributes == nil {
		return streamInfos[0]
	}

	bestScore := 0
	for _, info := range streamInfos {
		if score := streamPreferenceScore(info, preference); score > bestScore {
			ret = info
			bestScore = score
		}
	}

	// 如果没有任何匹配的流，回退到第一个可用流
	if ret == nil {
		r.getLogger().Warnf("没有流匹配配置的偏好 (quality=%s, attrs=%v)，使用第一个可用流", preferenceQuality(preference), preferenceAttributes(preference))
		return streamInfos[0]
	}
	return
}

// streamPreferenceScore 给一路流按偏好打分：画质名命中 +100，属性每命中一项 +1。
// 分值相同时由调用方保持列表原有先后顺序，与"取第一个匹配项"的旧行为一致。
func streamPreferenceScore(info *live.StreamUrlInfo, preference configs.StreamPreference) int {
	score := 0
	if quality := preferenceQuality(preference); quality != "" && info.Quality == quality {
		score += 100
	}
	if attrs := preferenceAttributes(preference); attrs != nil {
		for k, v := range attrs {
			if info.AttributesForStreamSelect[k] == v {
				score += 1
			}
		}
	}
	return score
}

func preferenceQuality(preference configs.StreamPreference) string {
	if preference.Quality == nil {
		return ""
	}
	return *preference.Quality
}

func preferenceAttributes(preference configs.StreamPreference) map[string]string {
	if preference.Attributes == nil {
		return nil
	}
	return *preference.Attributes
}

func (r *recorder) run(ctx context.Context) {
	defer close(r.done)
	defer func() {
		// 标记 run() 已退出，使回调在 remaining==0 时直接发送摘要，
		// 而不是等待 r.done 通道关闭（避免 defer 执行顺序导致的漏发窗口）
		r.pipelineState.mu.Lock()
		r.pipelineState.runExited = true
		r.pipelineState.mu.Unlock()
		// 分段重启时跳过摘要：CloseForRestart 已设置此标记，
		// TransferPipelineState 完成后由回调发送含完整 Pipeline 详情的摘要
		if !r.closeForRestart.Load() {
			r.sendAccumulatedSummary()
		}
	}()

	for {
		select {
		case <-r.stop:
			return
		default:
			// 每次 tryRecord 使用独立的子 context
			// tryRecord 返回时 cancel 会停止所有异步操作（如 HLS 探测 goroutine）
			tryCtx, tryCancel := context.WithCancel(ctx)
			start := time.Now()
			r.tryRecordWithPostProcessContext(tryCtx, ctx)
			tryCancel()

			// 按本次尝试是否撑住过更新退避档位：
			// 防快速失败（如 FFmpeg 秒退 404）导致紧密循环，也防录不了的房间不间断敲平台取流接口
			retryInterval := r.noteAttemptResult(r.lastAttemptHeldStream)
			if elapsed := time.Since(start); elapsed < retryInterval {
				delay := retryInterval - elapsed
				select {
				case <-r.stop:
					return
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
		}
	}
}

// noteAttemptResult 记录本次尝试有没有真正撑住过流，并返回下一次重试的间隔。
// 只有 run() 这一个 goroutine 会调用，因此状态字段无需加锁。
func (r *recorder) noteAttemptResult(heldStream bool) time.Duration {
	if heldStream {
		r.consecutiveFastFailures = 0
		r.everHeldStream.Store(true)
	} else {
		r.consecutiveFastFailures++
	}
	return recordRetryInterval(r.consecutiveFastFailures, r.everHeldStream.Load())
}

// pendingRetryInterval 预测"本次尝试失败"时 run() 即将采用的间隔，仅用于日志文案。
// 调用点在取流失败分支，此时 lastAttemptHeldStream 必为 false，
// noteAttemptResult 会把连续失败计数加一，所以这里同样按加一后的计数计算。
func (r *recorder) pendingRetryInterval() time.Duration {
	return recordRetryInterval(r.consecutiveFastFailures+1, r.everHeldStream.Load())
}

// recordRetryInterval 由连续"秒退"次数推出下一次重试间隔：
// 每失败一轮翻一倍，直到该档位的上限为止；一旦拉到过流就重新从最小间隔开始。
func recordRetryInterval(consecutiveFastFailures int, everHeldStream bool) time.Duration {
	maxInterval := maxRecordRetryIntervalNeverHeld
	if everHeldStream {
		maxInterval = maxRecordRetryIntervalAfterHold
	}
	// 限制位移次数，避免次数很大时溢出成负数
	shift := min(consecutiveFastFailures-1, 4)
	if shift < 0 {
		shift = 0
	}
	interval := minRecordRetryInterval << shift
	return min(interval, maxInterval)
}

// accumulateRecordedFiles 累积录制文件信息，仅记录实际存在的文件
func (r *recorder) accumulateRecordedFiles(files ...string) {
	r.recordedFilesMu.Lock()
	defer r.recordedFilesMu.Unlock()
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			r.recordedFiles = append(r.recordedFiles, notify.RecordingFileDetail{
				Name: filepath.Base(f),
				Size: fi.Size(),
			})
		}
	}
}

// sendAccumulatedSummary 录制结束后统一推送录制文件摘要通知
// 在 run() 退出时通过 defer 调用，确保所有分段文件汇总为一条通知
func (r *recorder) sendAccumulatedSummary() {
	// 分段重启屏障：等待 TransferPipelineState 完成，
	// 确保旧分段的 pipelineDetails/pendingCount 已转入再发送摘要
	if r.transferWg != nil {
		r.transferWg.Wait()
	}
	r.pipelineState.mu.Lock()
	pendingCount := r.pipelineState.pendingCount
	// 幂等保护：防止 defer 和回调并发双发
	if r.pipelineState.summarySent {
		r.pipelineState.mu.Unlock()
		return
	}
	// Pipeline 任务尚未全部完成，等待回调触发最终摘要
	if r.pipelineState.enqueued && pendingCount > 0 {
		r.pipelineState.mu.Unlock()
		r.getLogger().Infof("Pipeline 任务尚未全部完成（剩余 %d 个），延迟摘要推送", pendingCount)
		return
	}
	// 标记摘要已发送（在实际发送前，防止并发双发）
	r.pipelineState.summarySent = true
	suppressSummary := r.pipelineState.suppressSummary
	pipelineDetails := r.pipelineState.details
	pipelineSourceNames := r.pipelineState.sourceNames
	r.pipelineState.mu.Unlock()

	r.recordedFilesMu.Lock()
	defer r.recordedFilesMu.Unlock()
	if suppressSummary {
		r.getLogger().Infof("录制摘要推送已抑制（分段重启），累积 %d 个文件将传递给新 recorder", len(r.recordedFiles))
		return
	}
	if len(r.recordedFiles) == 0 && len(pipelineDetails) == 0 {
		r.getLogger().Info("无录制文件，跳过摘要推送")
		return
	}

	// 获取录制输出路径，用于查询剩余磁盘空间
	cfg := configs.GetCurrentConfig()
	outputPath := cfg.OutPutPath
	if room, roomErr := cfg.GetLiveRoomByUrl(r.Live.GetRawUrl()); roomErr == nil {
		platformKey := configs.GetPlatformKeyFromUrl(r.Live.GetRawUrl())
		resolved := cfg.ResolveConfigForRoom(room, platformKey)
		outputPath = resolved.OutPutPath
	}

	// 使用 Pipeline 收集的最终文件详情（如有），否则用录制累积的原始文件
	if len(pipelineDetails) > 0 {
		// 合并未被 Pipeline 覆盖的录制文件（如某分段因 stages==0 未入队）
		merged := append([]notify.RecordingFileDetail(nil), pipelineDetails...)
		if len(r.recordedFiles) > 0 {
			inPipeline := map[string]bool{}
			for _, d := range pipelineDetails {
				inPipeline[d.Name] = true
			}
			// 排除已被 Pipeline 转换并删除的源文件（如 convert_mp4 delete_source 场景）
			for name := range pipelineSourceNames {
				inPipeline[name] = true
			}
			for _, f := range r.recordedFiles {
				if !inPipeline[f.Name] {
					merged = append(merged, f)
				}
			}
			// 清理无关联视频的 .ass 文件（DAA/executor 可能已删除视频但 .ass 从 recordedFiles 加入）
			merged = filterOrphanedAssFromDetails(merged)
		}
		r.getLogger().Infof("推送 Pipeline 录制摘要：%d 个文件", len(merged))
		hostName, _ := r.resolveSummaryHostName()
		platform := r.Live.GetPlatformCNName()
		notify.SendPipelineRecordingSummary(
			r.getLogger(),
			hostName,
			platform,
			r.recordedFiles, // originalFiles（allUploaded 时显示用）
			merged,          // finalFiles（含未入队分段的文件）
			outputPath,
		)
	} else {
		// Pipeline 未产出有效文件详情，回退到录制累积
		if len(r.recordedFiles) == 0 {
			return
		}
		hostName, ok := r.resolveSummaryHostName()
		if !ok {
			r.getLogger().Error("获取直播信息失败，无法推送录制摘要")
			return
		}
		r.getLogger().Infof("推送录制摘要：%d 个文件", len(r.recordedFiles))
		notify.SendRecordingSummary(r.getLogger(), hostName, r.Live.GetPlatformCNName(), r.recordedFiles, outputPath)
	}
}

// onPipelineTaskComplete Pipeline 任务完成回调
// 由 Pipeline Manager 在 executeTask 结束时调用
func (r *recorder) onPipelineTaskComplete(task *pipeline.PipelineTask) {
	r.getLogger().Infof("Pipeline 回调触发：状态=%s, CurrentFiles=%d, LastStageFiles=%d, InitialFiles=%d",
		task.Status, len(task.CurrentFiles), len(task.LastStageFiles), len(task.InitialFiles))
	// 沿 redirect 链找到当前活跃的共享状态
	// 支持连续重启 A→B→C 场景：A 的回调通过 resolveState 找到 C 的状态
	ps := resolveState(r.pipelineState)
	// ps.mu 已被 resolveState 锁住

	ps.pendingCount--

	// 收集任务的最终文件详情
	switch task.Status {
	case pipeline.PipelineStatusCompleted:
		// 始终从 LastStageFiles 提取已上传的文件（含 Metadata["uploaded"] 标记）
		uploadedDetails := extractUploadedDetails(task.LastStageFiles)
		if len(uploadedDetails) > 0 {
			ps.details = append(ps.details, uploadedDetails...)
		}
		// 合并本地保留的文件（CurrentFiles 中未被上传标记覆盖的文件）
		uploadedNames := map[string]bool{}
		for _, d := range uploadedDetails {
			uploadedNames[d.Name] = true
		}
		for _, d := range pipeline.FileInfoToDetails(task.CurrentFiles) {
			if !uploadedNames[d.Name] {
				ps.details = append(ps.details, d)
			}
		}
		// 回退：无上传标记且无保留文件时用 InitialFiles
		if len(uploadedDetails) == 0 && len(task.CurrentFiles) == 0 {
			for _, d := range pipeline.FileInfoToDetails(task.InitialFiles) {
				d.Uploaded = true
				ps.details = append(ps.details, d)
			}
		}
	case pipeline.PipelineStatusFailed, pipeline.PipelineStatusCancelled:
		// 失败/取消时优先用 CurrentFiles（最后成功阶段的输出），回退到 InitialFiles
		if len(task.CurrentFiles) > 0 {
			ps.details = append(ps.details, pipeline.FileInfoToDetails(task.CurrentFiles)...)
		} else {
			ps.details = append(ps.details, pipeline.FileInfoToDetails(task.InitialFiles)...)
		}
	}

	// 收集被 Pipeline 转换的原始文件名（SourcePath），用于摘要合并时排除已删除的源文件
	collectSourceNames(ps.sourceNames, task.CurrentFiles, task.LastStageFiles)

	remaining := ps.pendingCount
	runExited := ps.runExited
	onAllDone := ps.onAllTasksDone

	ps.mu.Unlock()

	r.getLogger().Infof("Pipeline 任务完成（状态: %s），剩余 %d 个任务", task.Status, remaining)

	// 所有任务完成且录制已结束，发送统一摘要
	// 使用 goroutine 避免通知发送（Telegram/Email 等）阻塞 Pipeline 任务槽位
	if remaining == 0 {
		if onAllDone != nil {
			// 分段重启场景：通过共享回调触发摘要（回调内部检查 runExited）
			onAllDone()
		} else if runExited {
			// 非分段重启场景：run() 已退出，异步发送摘要
			if r.notifyWg != nil {
				r.notifyWg.Add(1)
			}
			go func() {
				defer func() {
					if r.notifyWg != nil {
						r.notifyWg.Done()
					}
				}()
				r.sendAccumulatedSummary()
			}()
		}
		// run() 仍在运行且无回调：等待 run() 退出时由 defer 中的 sendAccumulatedSummary 发送
	}
}

// extractUploadedDetails 从最后阶段输出文件中提取有上传标记的文件详情
// CloudUploadStage 会为成功上传的文件设置 Metadata["uploaded"]=true
// 排除封面文件（封面不在录制摘要中展示，与 FileInfoToDetails 保持一致）
func extractUploadedDetails(files []pipeline.FileInfo) []notify.RecordingFileDetail {
	var details []notify.RecordingFileDetail
	for _, f := range files {
		if f.Type == pipeline.FileTypeCover {
			continue
		}
		uploaded := false
		if f.Metadata != nil {
			if u, ok := f.Metadata["uploaded"].(bool); ok && u {
				uploaded = true
			}
		}
		if uploaded && f.Size > 0 {
			details = append(details, notify.RecordingFileDetail{
				Name:     filepath.Base(f.Path),
				Size:     f.Size,
				Uploaded: true,
			})
		}
	}
	logrus.WithFields(logrus.Fields{
		"input_count":    len(files),
		"uploaded_count": len(details),
	}).Debug("extractUploadedDetails")
	return details
}

// collectSourceNames 从 Pipeline 输出文件中收集被转换的原始文件名
// 当 convert_mp4/burn_subtitles 等阶段转换文件时，输出文件的 SourcePath 指向原始文件
// 这些原始文件可能已被 Pipeline 删除，摘要合并时需要排除，避免将已删除的源文件重新纳入
func collectSourceNames(sourceNames map[string]bool, fileSets ...[]pipeline.FileInfo) {
	for _, files := range fileSets {
		for _, f := range files {
			if f.SourcePath != "" {
				sourceNames[filepath.Base(f.SourcePath)] = true
			}
		}
	}
}

// filterOrphanedAssFromDetails 从文件详情列表中移除无关联视频的 .ass 文件
// 当 DAA/executor 删除了视频但 .ass 从 recordedFiles 加入 merged 时，
// 需要清理这些孤立的 .ass，避免通知误显为本地保留
func filterOrphanedAssFromDetails(details []notify.RecordingFileDetail) []notify.RecordingFileDetail {
	// 摘要只有文件名，文件也可能已上传并从本地删除。仅在摘要内忽略基名大小写，
	// 保留原始显示名称，不影响磁盘清理按目录匹配的规则。
	videoBases := map[string]bool{}
	for _, d := range details {
		if base, ok := utils.RecordingVideoBase(d.Name); ok {
			videoBases[strings.ToLower(base)] = true
		}
	}
	var result []notify.RecordingFileDetail
	for _, d := range details {
		if strings.EqualFold(filepath.Ext(d.Name), ".ass") {
			if !videoBases[strings.ToLower(utils.RecordingBase(d.Name))] {
				continue // 无关联视频，跳过
			}
		}
		result = append(result, d)
	}
	return result
}

func (r *recorder) logStreamURLRetry(err error, nextInterval time.Duration) {
	intervalText := nextInterval.Round(time.Second)
	if configs.IsDebug() || !strings.EqualFold(r.Live.GetPlatformCNName(), "SOOP") {
		r.warnStreamURLRetry(err, fmt.Sprintf("failed to get stream url, will retry in %s...", intervalText), 0)
		return
	}

	key := ""
	if err != nil {
		key = err.Error()
	}

	now := time.Now()

	r.retryLogMu.Lock()
	if key != r.lastRetryLogKey || r.lastRetryLogAt.IsZero() {
		r.lastRetryLogKey = key
		r.lastRetryLogAt = now
		r.suppressedRetryLogCount = 0
		r.retryLogMu.Unlock()
		r.warnStreamURLRetry(err, fmt.Sprintf("failed to get stream url, will retry in %s...", intervalText), 0)
		return
	}

	if now.Sub(r.lastRetryLogAt) >= soopRetryWarnInterval {
		suppressed := r.suppressedRetryLogCount
		r.lastRetryLogAt = now
		r.suppressedRetryLogCount = 0
		r.retryLogMu.Unlock()
		r.warnStreamURLRetry(err, fmt.Sprintf("failed to get stream url, still retrying, current interval %s", intervalText), suppressed)
		return
	}

	r.suppressedRetryLogCount++
	r.retryLogMu.Unlock()
}

func (r *recorder) warnStreamURLRetry(err error, msg string, suppressed int) {
	logger := r.getLogger()
	if suppressed > 0 {
		entry := logger.WithField("suppressed", suppressed)
		if err != nil {
			entry = entry.WithError(err)
		}
		entry.Warn(msg)
		return
	}

	if err != nil {
		logger.WithError(err).Warn(msg)
		return
	}
	logger.Warn(msg)
}

func (r *recorder) resetRetryLogState() {
	r.retryLogMu.Lock()
	defer r.retryLogMu.Unlock()

	r.lastRetryLogKey = ""
	r.lastRetryLogAt = time.Time{}
	r.suppressedRetryLogCount = 0
}

func (r *recorder) getParser() parser.Parser {
	if r.parserLock == nil {
		return r.parser
	}
	r.parserLock.RLock()
	defer r.parserLock.RUnlock()
	return r.parser
}

// setAndCloseParser 替换当前 parser，并返回新 parser 是否成功安装。
//
// recorder.Close 可能发生在 tryRecord 完成取流、创建 parser 之前。此时 Close
// 看不到 parser，只能先标记 stopped 并关闭 r.stop；迟到的 parser 若仍被安装并启动，
// run 将永远无法退出，CloseAndWait/CloseForRestart 也会一直等待 r.done。
// parserLock 使安装与 Close 的 getParser 互斥，并在同一临界区检查关闭状态，
// 确保关闭不会漏掉正在交接的 parser。
func (r *recorder) setAndCloseParser(p parser.Parser) bool {
	r.parserLock.Lock()
	defer r.parserLock.Unlock()
	if r.parser != nil {
		if err := r.parser.Stop(); err != nil {
			r.getLogger().WithError(err).Warn("failed to end recorder")
		}
	}
	closed := atomic.LoadUint32(&r.state) == stopped
	if !closed && r.stop != nil {
		select {
		case <-r.stop:
			closed = true
		default:
		}
	}
	if closed {
		if p != nil {
			if err := p.Stop(); err != nil {
				r.getLogger().WithError(err).Warn("failed to stop parser created after recorder closed")
			}
		}
		r.parser = nil
		return false
	}
	r.parser = p
	return true
}

func (r *recorder) Start(ctx context.Context) error {
	if !atomic.CompareAndSwapUint32(&r.state, begin, pending) {
		return nil
	}
	r.started.Store(true)
	bilisentry.GoWithContext(ctx, func(ctx context.Context) { r.run(ctx) })
	r.getLogger().Info("Record Start ", r.Live.GetRawUrl())
	r.ed.DispatchEvent(events.NewEvent(RecorderStart, r.Live))
	atomic.CompareAndSwapUint32(&r.state, pending, running)
	return nil
}

func (r *recorder) setStartTime(t time.Time) {
	r.currentFileLock.Lock()
	defer r.currentFileLock.Unlock()
	r.startTime = t
}

func (r *recorder) StartTime() time.Time {
	r.currentFileLock.RLock()
	defer r.currentFileLock.RUnlock()
	return r.startTime
}

// recordingStatePollInterval 轮询输出文件是否已写入首字节的间隔，
// 用于在 IsRecording() 由 false 变为 true 时及时通知前端从「录制准备中」切换为「录制中」。
var recordingStatePollInterval = 500 * time.Millisecond

func (r *recorder) isStopped() bool {
	return atomic.LoadUint32(&r.state) == stopped
}

// watchRecordingActive 在单次 ParseLiveStream 期间轮询输出文件是否已实际写入数据。
// 一旦 IsRecording() 首次变为 true，立刻派发 RecorderRecordingStateChanged 事件并退出协程，
// 对长期录制零持续开销。返回的 stop 函数会确保协程完全退出后再返回，避免与清除文件路径产生竞态。
func (r *recorder) watchRecordingActive(ctx context.Context) func() bool {
	watchDone := make(chan struct{})
	exited := make(chan struct{})
	var becameRecording atomic.Bool

	checkAndNotify := func() bool {
		// 若拉流已结束或录制器已停止，不再误发「变为录制中」事件
		select {
		case <-watchDone:
			return true
		default:
		}
		if r.isStopped() || ctx.Err() != nil {
			return true
		}
		if r.IsRecording() {
			becameRecording.Store(true)
			if r.ed != nil {
				r.ed.DispatchEvent(events.NewEvent(RecorderRecordingStateChanged, r.Live))
			}
			return true
		}
		return false
	}

	bilisentry.Go(func() {
		defer close(exited)
		if checkAndNotify() {
			return
		}
		interval := recordingStatePollInterval
		if interval <= 0 {
			interval = 500 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-watchDone:
				return
			case <-r.stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if checkAndNotify() {
					return
				}
			}
		}
	})

	var stopOnce sync.Once
	return func() bool {
		stopOnce.Do(func() {
			close(watchDone)
		})
		<-exited
		return becameRecording.Load()
	}
}

// IsRecording 返回当前是否正在实际录制
// 判断标准：输出文件已创建且有实际数据写入（size > 0）
// 仅有 parser（如 ffmpeg 进程）不代表真正在录制 —— ffmpeg 可能因为流 URL 404 等原因
// 启动后立即失败，没有写入任何视频数据
func (r *recorder) IsRecording() bool {
	return r.getCurrentOutputFile().hasData
}

// isUserStopped 返回 recorder 是否已被主动停止（LiveEnd/Close/CloseForRestart）。
// r.stop 在 Close() 中先于 parser.Stop() 被关闭，因此 tryRecord 里 ParseLiveStream
// 返回后据此可判断这次错误是否源自主动停止触发的强制终止，而非真正的录制异常。
func (r *recorder) isUserStopped() bool {
	select {
	case <-r.stop:
		return true
	default:
		return false
	}
}

func (r *recorder) Close() {
	for {
		state := atomic.LoadUint32(&r.state)
		if state == stopped {
			return
		}
		if state == begin {
			// 尚未启动过 run()，直接标记 stopped 并关闭 stop/done，
			// 避免后续 Start() 再启动或 CloseAndWait() 无限等待。
			if atomic.CompareAndSwapUint32(&r.state, begin, stopped) {
				if r.stop != nil {
					close(r.stop)
				}
				if r.done != nil {
					close(r.done)
				}
				return
			}
			continue
		}
		// pending 与 running 状态均允许平滑切换到 stopped，
		// 避免 Close() 落在 Start() 的 pending 窗口时被忽略。
		if atomic.CompareAndSwapUint32(&r.state, state, stopped) {
			break
		}
	}
	if r.stop != nil {
		close(r.stop)
	}
	if p := r.getParser(); p != nil {
		if err := p.Stop(); err != nil {
			r.getLogger().WithError(err).Warn("failed to end recorder")
		}
	}
	// 停止弹幕录制器
	r.currentFileLock.RLock()
	dmRec := r.danmakuRec
	r.currentFileLock.RUnlock()
	if dmRec != nil {
		dmRec.Stop()
	}
	r.getLogger().Info("Record End")
	r.ed.DispatchEvent(events.NewEvent(RecorderStop, r.Live))
}

func (r *recorder) CloseAndWait() {
	r.Close()
	if r.done == nil {
		return
	}
	timeout := closeAndWaitTimeout
	if timeout <= 0 {
		<-r.done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
		r.getLogger().Warnf("等待录制器退出超时（%s），继续解除关闭屏障以避免阻塞", timeout)
	}
}

func (r *recorder) CloseForRestart() []notify.RecordingFileDetail {
	// 先设置重启标记，使 run() 的 defer 跳过 sendAccumulatedSummary，
	// 避免在 TransferPipelineState 之前发送不含 Pipeline 详情的摘要
	r.closeForRestart.Store(true)
	r.pipelineState.mu.Lock()
	r.pipelineState.suppressSummary = true
	r.pipelineState.mu.Unlock()
	// CloseForRestart 在新 recorder 已接管且锁已释放后收尾，不占用 closing 屏障；
	// 必须等待 run() 真正退出（<-r.done），避免受 CloseAndWait 兜底超时影响而漏转最后一个录制文件。
	r.Close()
	if r.done != nil {
		<-r.done
	}
	r.recordedFilesMu.Lock()
	defer r.recordedFilesMu.Unlock()
	r.getLogger().Infof("分段重启：携带 %d 个累积文件传递给新 recorder", len(r.recordedFiles))
	return r.recordedFiles
}

func (r *recorder) SetInitialRecordedFiles(files []notify.RecordingFileDetail) {
	r.recordedFilesMu.Lock()
	// 分配新 slice 避免修改入参 files 的底层数组，防止调用方持有的切片被意外改变
	merged := make([]notify.RecordingFileDetail, 0, len(files)+len(r.recordedFiles))
	merged = append(merged, files...)
	merged = append(merged, r.recordedFiles...)
	r.recordedFiles = merged
	r.recordedFilesMu.Unlock()
	// 日志不依赖 r.recordedFiles，移到锁外减少持有时间
	r.getLogger().Infof("继承上一个 recorder 的 %d 个录制文件", len(files))
}

// TransferPipelineState 从旧 recorder 转移 Pipeline 状态
// 分段重启时由 RestartRecorder 调用，确保旧分段的 Pipeline 结果不丢失
// 使用 redirect 链替代指针覆盖，支持连续重启 A→B→C 场景
func (r *recorder) TransferPipelineState(old *recorder) {
	// "本场录上过"是单调事实，只能由 false 变 true，所以这里做或而不是覆盖：
	// 新 recorder 在 RestartRecorder 里先被 Start，等这里执行时它自己可能已经拉上过一次流，
	// 无条件写入会把那份成功抹回旧实例的 false，让后续重试退回"从未录上过"的 60 秒长间隔。
	// old 的 run() 已在 CloseForRestart 里等待退出，此处读旧值不会有并发写。
	if old.everHeldStream.Load() {
		r.everHeldStream.Store(true)
	}

	r.pipelineState.mu.Lock()
	defer r.pipelineState.mu.Unlock()

	// 沿 old 的 redirect 链找到最终活跃状态（可能经过多次重启 A→B→C→...）
	oldState := resolveState(old.pipelineState)
	// 此时 oldState.mu 已被 resolveState 锁住

	// 合并 Pipeline 状态
	r.pipelineState.enqueued = r.pipelineState.enqueued || oldState.enqueued
	r.pipelineState.pendingCount += oldState.pendingCount
	// 注意：suppressSummary 不合并。该标志表示"我是被重启的 recorder，不发摘要"，
	// 新 recorder 从未调用 CloseForRestart，应保持自己的 suppressSummary=false。
	// 回调通过 onAllTasksDone（含 runExited 检查）触发，不依赖 suppressSummary 传播。

	// 合并文件详情（旧 recorder 的详情追加到新 recorder）
	r.pipelineState.details = append(r.pipelineState.details, oldState.details...)

	// 合并已被 Pipeline 消费的原始文件名
	for name := range oldState.sourceNames {
		r.pipelineState.sourceNames[name] = true
	}

	// 设置回调：旧任务全部完成时，触发摘要发送
	// 回调与 suppressSummary 解耦：suppressSummary 是 recorder 级别的抑制标志，
	// 回调是 pipeline 级别的完成通知。多跳 A→B→C 场景下，A 的回调通过 redirect
	// 链解析到 C 的状态，如果只在 suppressSummary=true 时设置回调，B→C 转移时
	// B.suppressSummary=false 导致 C 没有回调，A 的摘要永远发不出。
	// runExited 检查确保只在新 recorder 已退出时发送，避免录制中提前发出摘要。
	r.pipelineState.onAllTasksDone = func() {
		r.pipelineState.mu.Lock()
		shouldSend := r.pipelineState.runExited
		r.pipelineState.mu.Unlock()
		if shouldSend {
			if r.notifyWg != nil {
				r.notifyWg.Add(1)
			}
			go func() {
				defer func() {
					if r.notifyWg != nil {
						r.notifyWg.Done()
					}
				}()
				r.sendAccumulatedSummary()
			}()
		}
		// run() 未退出时不发送：新 recorder 的 defer 会在退出时检查并发送
	}

	// 关键：设置 redirect 链，使旧 recorder 及更早的 recorder 的回调
	// 能通过 resolveState 找到当前活跃的共享状态
	oldState.redirectedTo.Store(r.pipelineState)
	oldState.mu.Unlock()

	r.getLogger().Infof("继承 Pipeline 状态：pending=%d, details=%d 个文件",
		r.pipelineState.pendingCount, len(r.pipelineState.details))
}

func (r *recorder) getLogger() *livelogger.LiveLogger {
	return r.Live.GetLogger()
}

// setCurrentFilePath 设置当前正在录制的文件路径，并在开始录制前采集已有输出文件的基线快照。
func (r *recorder) setCurrentFilePath(path string) {
	var baseline map[string]outputFileSnapshot
	if path != "" {
		// 在持有 currentFileLock 之前检查 parser 类型并采集磁盘快照，避免锁序耦合与锁内磁盘 I/O。
		baseline = snapshotExistingOutputFiles(path, r.isUsingBililiveRecorderParser())
	}
	r.currentFileLock.Lock()
	defer r.currentFileLock.Unlock()
	r.currentFilePath = path
	r.currentFileBaseline = baseline
}

func (r *recorder) isUsingBililiveRecorderParser() bool {
	p := r.getParser()
	if p == nil {
		return false
	}
	_, ok := p.(*bililive_recorder.Parser)
	return ok
}

func (r *recorder) getCurrentOutputFile() currentOutputFile {
	r.currentFileLock.RLock()
	expectedPath := r.currentFilePath
	startTime := r.startTime
	baseline := r.currentFileBaseline
	r.currentFileLock.RUnlock()

	if expectedPath == "" {
		return currentOutputFile{}
	}

	// BililiveRecorder downloader 会把传入的 output.flv 实际写成
	// output_PART000.flv、output_PART001.flv……。如果仍只检查 output.flv，
	// 前端会一直显示“录制准备中”，但磁盘上其实已经在正常写入 PART 文件。
	if r.isUsingBililiveRecorderParser() {
		if partPath, partSize, partExists, partHasData := inspectBililiveRecorderOutputFiles(expectedPath, startTime, baseline); partExists {
			return currentOutputFile{
				expectedPath: expectedPath,
				actualPath:   partPath,
				size:         partSize,
				exists:       true,
				hasData:      partHasData,
			}
		}
	}

	if expectedSize, expectedModTime, ok := statOutputFile(expectedPath); ok && isOutputFileFromCurrentSession(expectedPath, expectedSize, expectedModTime, startTime, baseline) {
		return currentOutputFile{
			expectedPath: expectedPath,
			actualPath:   expectedPath,
			size:         expectedSize,
			exists:       true,
			hasData:      expectedSize > 0,
		}
	}

	return currentOutputFile{
		expectedPath: expectedPath,
		actualPath:   expectedPath,
	}
}

// RecordingError 返回当前阻止录制启动的永久性错误，供 API 向前端展示。
func (r *recorder) RecordingError() string {
	r.recordingErrorMu.RLock()
	defer r.recordingErrorMu.RUnlock()
	return r.recordingError
}

// setRecordingError 保存错误，并返回错误内容是否发生变化。
func (r *recorder) setRecordingError(err error) bool {
	message := ""
	if err != nil {
		message = err.Error()
	}

	r.recordingErrorMu.Lock()
	defer r.recordingErrorMu.Unlock()
	if r.recordingError == message {
		return false
	}
	r.recordingError = message
	return true
}

func (r *recorder) clearRecordingError() {
	r.setRecordingError(nil)
}

func (r *recorder) GetStatus() (map[string]interface{}, error) {
	var status map[string]interface{}

	// 尝试从 parser 获取状态（FFmpeg 进度等）
	// 如果 parser 还没创建或不支持 StatusParser，使用空 map 继续
	// （流信息 stream_quality/stream_format 等仍然需要返回给前端）
	statusP, ok := r.getParser().(parser.StatusParser)
	if ok {
		var err error
		status, err = statusP.Status()
		if err != nil {
			status = nil
		}
	}
	if status == nil {
		status = make(map[string]interface{})
	}
	if recordingError := r.RecordingError(); recordingError != "" {
		status["recording_error"] = recordingError
	}

	// 添加文件路径和文件大小信息
	outputFile := r.getCurrentOutputFile()
	if outputFile.actualPath != "" {
		status["file_path"] = outputFile.actualPath
		if outputFile.expectedPath != "" && outputFile.expectedPath != outputFile.actualPath {
			status["expected_file_path"] = outputFile.expectedPath
		}
		// 获取文件大小
		if outputFile.exists {
			status["file_size"] = strconv.FormatInt(outputFile.size, 10)
		}
	}

	// 添加当前录制的流信息
	r.currentFileLock.RLock()
	streamInfo := r.currentStreamInfo
	r.currentFileLock.RUnlock()
	if streamInfo != nil {
		status["stream_format"] = streamInfo.Format
		status["stream_quality"] = streamInfo.Quality
		status["stream_quality_name"] = streamInfo.QualityName
		if streamInfo.Description != "" && streamInfo.Description != streamInfo.Quality {
			status["stream_description"] = streamInfo.Description
		}
		if streamInfo.Width > 0 && streamInfo.Height > 0 {
			status["stream_resolution"] = fmt.Sprintf("%dx%d", streamInfo.Width, streamInfo.Height)
		}
		if streamInfo.Bitrate > 0 {
			status["stream_bitrate"] = fmt.Sprintf("%d", streamInfo.Bitrate)
		}
		if streamInfo.FrameRate > 0 {
			status["stream_fps"] = fmt.Sprintf("%.0f", streamInfo.FrameRate)
		}
		if streamInfo.AttributesForStreamSelect != nil {
			status["stream_attributes_for_stream_select"] = streamInfo.AttributesForStreamSelect
		}
		status["stream_codec"] = streamInfo.Codec
	}

	// 添加实际流头部信息（来自 StreamProbe 探测）
	if actualInfo := r.actualStreamInfo.Load(); actualInfo != nil {
		status["probe_status"] = actualInfo.ProbeStatus()
		if actualInfo.Resolution() != "" {
			status["actual_resolution"] = actualInfo.Resolution()
		}
		if actualInfo.VideoCodec != "" {
			status["actual_video_codec"] = actualInfo.VideoCodec
		}
		if actualInfo.AudioCodec != "" {
			status["actual_audio_codec"] = actualInfo.AudioCodec
		}
		if actualInfo.VideoBitrate > 0 {
			status["actual_video_bitrate"] = fmt.Sprintf("%d", actualInfo.VideoBitrate)
		}
		if actualInfo.FrameRate > 0 {
			status["actual_frame_rate"] = fmt.Sprintf("%.1f", actualInfo.FrameRate)
		}
		if actualInfo.Unsupported {
			status["probe_message"] = actualInfo.UnsupportedMsg
		}

		// 判断实际分辨率与平台声称的是否一致
		if actualInfo.Width > 0 && actualInfo.Height > 0 && streamInfo != nil {
			resolutionMatch := (streamInfo.Width == 0 && streamInfo.Height == 0) || // 平台未提供分辨率，视为一致
				(actualInfo.Width == streamInfo.Width && actualInfo.Height == streamInfo.Height)
			status["resolution_match"] = resolutionMatch
		}
	} else {
		status["probe_status"] = "pending"
	}

	// 添加原始流 URL 和 Headers（供前端调试展示）
	// 对敏感 Header（如 Cookie、Authorization）进行脱敏处理，
	// 避免在 WebUI 无鉴权或被反代到公网时泄露凭据
	r.currentFileLock.RLock()
	if r.currentStreamURL != "" {
		status["stream_url"] = r.currentStreamURL
	}
	if len(r.currentStreamHeaders) > 0 {
		status["stream_headers"] = sanitizeHeaders(r.currentStreamHeaders)
	}
	// 弹幕录制状态（与 currentFileLock 同步保护 danmakuRec 的并发访问）
	if r.danmakuRec != nil {
		for k, v := range r.danmakuRec.GetStatus() {
			status[k] = v
		}
	}
	r.currentFileLock.RUnlock()

	return status, nil
}

// GetParserPID 获取当前 parser 进程的 PID
func (r *recorder) GetParserPID() int {
	p := r.getParser()
	if p == nil {
		return 0
	}
	// 检查 parser 是否实现了 PIDProvider 接口
	if pidProvider, ok := p.(parser.PIDProvider); ok {
		return pidProvider.GetPID()
	}
	return 0
}

// RequestSegment 请求在下一个关键帧处分段
func (r *recorder) RequestSegment() bool {
	p := r.getParser()
	if p == nil {
		return false
	}
	// 检查 parser 是否实现了 SegmentRequester 接口
	if segmentRequester, ok := p.(parser.SegmentRequester); ok {
		return segmentRequester.RequestSegment()
	}
	return false
}

// HasFlvProxy 检查当前是否使用 FLV 代理
func (r *recorder) HasFlvProxy() bool {
	p := r.getParser()
	if p == nil {
		return false
	}
	// 检查 parser 是否实现了 SegmentRequester 接口
	if segmentRequester, ok := p.(parser.SegmentRequester); ok {
		return segmentRequester.HasFlvProxy()
	}
	return false
}

// saveCurrentStreamInfo 保存当前录制的流信息
func (r *recorder) saveCurrentStreamInfo(s *live.StreamUrlInfo) {
	if s == nil {
		return
	}

	streamInfo := describeStream(s)
	r.currentFileLock.Lock()
	r.currentStreamInfo = streamInfo
	r.currentFileLock.Unlock()
}

// cachedAvailableStreamsUpdater 让 WrappedLive 在同一房间的缓存协调锁下合并可用流字段。
type cachedAvailableStreamsUpdater interface {
	UpdateCachedAvailableStreams(streams []*live.AvailableStreamInfo, updatedAt int64) error
}

func describeStream(s *live.StreamUrlInfo) *live.AvailableStreamInfo {
	// 格式
	format := detectStreamFormat(s.Format, s.Url)

	// 编码
	codec := s.Codec
	if codec == "" && s.Quality != "real_origin" && s.Quality != "ao" {
		codec = "h264"
	}

	// 码率
	bitrate := s.Bitrate
	if bitrate == 0 && s.Vbitrate > 0 {
		bitrate = s.Vbitrate
	}

	return &live.AvailableStreamInfo{
		Format:                    format,
		Quality:                   s.Quality,
		QualityName:               live.GetQualityName(s.Quality),
		Description:               s.Description,
		Width:                     s.Width,
		Height:                    s.Height,
		Bitrate:                   bitrate,
		FrameRate:                 s.FrameRate,
		Codec:                     codec,
		AudioCodec:                s.AudioCodec,
		AttributesForStreamSelect: s.AttributesForStreamSelect,
	}
}

// DescribeStreams 只返回可公开展示的选流参数，不携带播放地址、签名或下载请求头。
func DescribeStreams(streams []*live.StreamUrlInfo) []*live.AvailableStreamInfo {
	available := make([]*live.AvailableStreamInfo, 0, len(streams))
	for _, s := range streams {
		if s != nil {
			available = append(available, describeStream(s))
		}
	}
	return available
}

// updateAvailableStreams 更新缓存中的可用流信息。
func (r *recorder) updateAvailableStreams(ctx context.Context, streamInfos []*live.StreamUrlInfo) {
	availableStreams := DescribeStreams(streamInfos)
	updatedAt := time.Now().Unix()

	// 生产路径中的 Live 是 WrappedLive，由它与 GetInfo、配置热更新串行合并缓存。
	// 回退路径供未包装的测试或调用方使用，也始终从缓存的最新对象复制，避免把本轮早先
	// 读取的 Info 整体写回。
	if updater, ok := r.Live.(cachedAvailableStreamsUpdater); ok {
		_ = updater.UpdateCachedAvailableStreams(availableStreams, updatedAt)
	} else if r.cache != nil {
		if info, err := r.cache.Get(r.Live); err == nil && info != nil {
			updated := *info
			updated.AvailableStreams = availableStreams
			updated.AvailableStreamsUpdatedAt = updatedAt
			r.cache.Set(r.Live, &updated)
		}
	}

	// 保存到数据库（使用 goroutine 避免阻塞录制流程）
	bilisentry.GoWithContext(ctx, func(ctx context.Context) {
		r.saveAvailableStreamsToDatabase(ctx, availableStreams)
	})
}

// AvailableStreamData 可用流数据（用于保存到数据库的接口）
type AvailableStreamData struct {
	Format      string
	Quality     string
	QualityName string
	Description string
	Width       int
	Height      int
	Bitrate     int
	FrameRate   float64
	Codec       string
	AudioCodec  string
}

// AvailableStreamSaver 定义保存可用流的接口（避免循环导入）
type AvailableStreamSaver interface {
	SaveAvailableStreamsGeneric(ctx context.Context, liveID string, streams []AvailableStreamData) error
}

// saveAvailableStreamsToDatabase 保存可用流信息到数据库
func (r *recorder) saveAvailableStreamsToDatabase(ctx context.Context, streams []*live.AvailableStreamInfo) {
	inst := instance.GetInstance(ctx)
	if inst == nil || inst.LiveStateStore == nil {
		return
	}

	// 使用类型断言检查是否有 SaveAvailableStreamsGeneric 方法
	// 使用反射调用，避免循环导入
	storeVal := inst.LiveStateStore
	// 尝试获取 SaveAvailableStreams 方法
	type streamSaver interface {
		SaveAvailableStreamsAny(ctx context.Context, liveID string, streams interface{}) error
	}

	if saver, ok := storeVal.(streamSaver); ok {
		// 转换为通用数据类型
		data := make([]map[string]interface{}, 0, len(streams))
		for _, s := range streams {
			data = append(data, map[string]interface{}{
				"Format":                    s.Format,
				"Quality":                   s.Quality,
				"QualityName":               s.QualityName,
				"Description":               s.Description,
				"Width":                     s.Width,
				"Height":                    s.Height,
				"Bitrate":                   s.Bitrate,
				"FrameRate":                 s.FrameRate,
				"Codec":                     s.Codec,
				"AudioCodec":                s.AudioCodec,
				"AttributesForStreamSelect": s.AttributesForStreamSelect,
			})
		}

		// 使用 context.Background() 而非传入的 ctx，避免因录制 context 被取消
		// 导致数据库写入失败（context canceled）。数据库保存是独立的短暂操作，
		// 不应受录制生命周期影响。
		saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := saver.SaveAvailableStreamsAny(saveCtx, string(r.Live.GetLiveId()), data); err != nil {
			r.getLogger().Warnf("保存可用流信息到数据库失败: %v", err)
		}
	}
}

// sensitiveHeaders 包含需要脱敏的 HTTP header 名称（小写）
var sensitiveHeaders = map[string]bool{
	"cookie":        true,
	"authorization": true,
	"set-cookie":    true,
	"x-api-key":     true,
	"x-auth-token":  true,
}

// sanitizeHeaders 对 HTTP Headers 进行脱敏处理
// 安全的 header（如 Referer、User-Agent）原样返回，
// 敏感的 header（如 Cookie、Authorization）只显示前后各几个字符
func sanitizeHeaders(headers map[string]string) map[string]string {
	result := make(map[string]string, len(headers))
	for k, v := range headers {
		if sensitiveHeaders[strings.ToLower(k)] {
			result[k] = maskValue(v)
		} else {
			result[k] = v
		}
	}
	return result
}

// maskValue 对敏感值进行脱敏：保留前 4 位和后 4 位，中间用 *** 替换
// 如果值太短（<= 12 字符），只显示前 4 位 + ***
func maskValue(v string) string {
	if len(v) <= 8 {
		return "***"
	}
	if len(v) <= 12 {
		return v[:4] + "***"
	}
	return v[:4] + "***" + v[len(v)-4:]
}

// extractRoomIDFromUrl extracts the numeric room ID from a Bilibili live URL path.
// Returns 0 if the URL doesn't contain a valid room ID.
func extractRoomIDFromUrl(rawUrl string) int {
	u, err := url.Parse(rawUrl)
	if err != nil {
		return 0
	}
	paths := strings.Split(u.Path, "/")
	if len(paths) < 2 {
		return 0
	}
	id, err := strconv.Atoi(paths[1])
	if err != nil {
		return 0
	}
	return id
}

// extractCookiesString extracts cookies from the Live's cookie jar as a semicolon-separated string.
func extractCookiesString(l live.Live) string {
	opts := l.GetOptions()
	if opts == nil || opts.Cookies == nil {
		return ""
	}
	u, err := url.Parse(l.GetRawUrl())
	if err != nil {
		return ""
	}
	cookies := opts.Cookies.Cookies(u)
	if len(cookies) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// extractDouyinRoomID 从抖音直播 URL 中提取房间号（字符串）。
// 抖音房间号是数字字符串，直接从 URL 路径中提取。
func extractDouyinRoomID(l live.Live) string {
	u, err := url.Parse(l.GetRawUrl())
	if err != nil {
		return ""
	}
	paths := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(paths) < 1 {
		return ""
	}
	roomID := paths[0]
	if roomID == "" {
		return ""
	}
	return roomID
}

// extractDouyuRoomID 从斗鱼直播 URL 中提取房间号（字符串）。
// 优先使用 Live 中已解析的数字 roomID（fetchRoomID 从页面解析），
// 避免别名 URL（如 /lotterytimer）传入非数字 ID 导致弹幕登录失败。
func extractDouyuRoomID(l live.Live) string {
	type roomIDProvider interface {
		GetRoomID() string
	}
	if provider, ok := l.(roomIDProvider); ok {
		if rid := provider.GetRoomID(); rid != "" {
			return rid
		}
	}
	u, err := url.Parse(l.GetRawUrl())
	if err != nil {
		return ""
	}
	return strings.Trim(u.Path, "/")
}
