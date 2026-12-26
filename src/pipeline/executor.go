package pipeline

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/pkg/metadata"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/sirupsen/logrus"
)

// Executor 管道执行器
type Executor struct {
	factories map[string]StageFactory // 已注册的阶段工厂
	mu        sync.RWMutex
	logger    logrus.FieldLogger
}

// NewExecutor 创建管道执行器
func NewExecutor(logger logrus.FieldLogger) *Executor {
	if logger == nil {
		logger = logrus.StandardLogger()
	}
	return &Executor{
		factories: make(map[string]StageFactory),
		logger:    logger,
	}
}

// RegisterStage 注册阶段工厂
func (e *Executor) RegisterStage(name string, factory StageFactory) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.factories[name] = factory
	e.logger.WithField("stage", name).Debug("registered pipeline stage")
}

// getFactory 获取阶段工厂
func (e *Executor) getFactory(name string) (StageFactory, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	f, ok := e.factories[name]
	return f, ok
}

// Execute 执行管道
// startStage: 从第几个启用的阶段开始执行（0=全部执行，用于重试指定阶段）
// onStageComplete: 每个阶段成功完成后的回调，用于持久化进度（崩溃恢复的关键）
func (e *Executor) Execute(
	ctx *PipelineContext,
	config *PipelineConfig,
	initialFiles []FileInfo,
	startStage int,
	onProgress func(stageIndex int, stageName string, status StageStatus),
	onStageComplete func(stageIndex int, result StageResult),
) ([]StageResult, error) {
	if config == nil || len(config.Stages) == 0 {
		e.logger.Debug("pipeline config is empty, skipping")
		return nil, nil
	}

	files := initialFiles
	results := make([]StageResult, 0, len(config.Stages))
	stageIndex := 0

	for i, stageCfg := range config.Stages {
		// 检查上下文是否已取消
		if ctx.Ctx.Err() != nil {
			e.logger.Warnf("pipeline cancelled at stage %s, preserving all files", stageCfg.Name)
			return results, ctx.Ctx.Err()
		}

		// 检查是否启用
		if !stageCfg.IsEnabled() {
			e.logger.WithField("stage", stageCfg.Name).Debug("stage disabled, skipping")
			continue
		}

		// 跳过 startStage 之前的阶段（用于从指定阶段重试）
		if stageIndex < startStage {
			stageIndex++
			continue
		}

		// 记录开始
		if onProgress != nil {
			onProgress(stageIndex, stageCfg.Name, StageStatusRunning)
		}

		var output []FileInfo
		var err error
		var commands []string
		var logs string

		// 记录阶段开始时间
		stageStartTime := getTimeNow()

		// 并行阶段处理
		if stageCfg.IsParallel() {
			e.logger.WithField("stage_index", i).Debug("executing parallel stages")
			output, commands, logs, err = e.executeParallel(ctx, stageCfg.Parallel, files)
		} else {
			e.logger.WithFields(logrus.Fields{
				"stage_index": i,
				"stage_name":  stageCfg.Name,
				"input_count": len(files),
			}).Debug("executing stage")
			output, commands, logs, err = e.executeStage(ctx, stageCfg, files)
		}

		// 回填新产出文件的 Size（阶段内构造 FileInfo 时可能未 stat）
		backfillFileSizes(output)

		// 记录结果
		result := StageResult{
			StageName:  stageCfg.Name,
			StageIndex: stageIndex,
			InputFiles: files,
			Commands:   commands,
			Logs:       logs,
		}
		result.StartedAt = stageStartTime

		if err != nil {
			result.Status = StageStatusFailed
			if len(output) > 0 {
				result.OutputFiles = output
			}
			result.ErrorMessage = err.Error()
			now := getTimeNow()
			result.CompletedAt = &now
			results = append(results, result)

			if onProgress != nil {
				onProgress(stageIndex, stageCfg.Name, StageStatusFailed)
			}

			e.logger.Warnf("pipeline failed at stage %s, preserving all files", stageCfg.Name)
			return results, fmt.Errorf("stage %s failed: %w", stageCfg.Name, err)
		}

		inheritUploadState(files, output)
		result.Status = StageStatusCompleted
		result.OutputFiles = output
		now := getTimeNow()
		result.CompletedAt = &now
		results = append(results, result)

		if onProgress != nil {
			onProgress(stageIndex, stageCfg.Name, StageStatusCompleted)
		}

		// 通知外部持久化阶段完成状态（用于崩溃恢复）
		if onStageComplete != nil {
			onStageComplete(stageIndex, result)
		}

		// 更新文件列表给下一阶段
		files = output
		stageIndex++

		e.logger.WithFields(logrus.Fields{
			"stage_name":   stageCfg.Name,
			"output_count": len(output),
		}).Debug("stage completed")
	}

	files = deduplicateFiles(files)

	// 全部成功：执行延迟删除，并让最终结果反映磁盘上的文件
	// 如果上下文已取消，跳过删除以保留所有文件，返回取消错误让任务标记为 Cancelled
	if ctx.Ctx.Err() != nil {
		e.logger.Warn("pipeline cancelled after completion, skipping file cleanup")
		if len(results) > 0 {
			results[len(results)-1].OutputFiles = files
		}
		return results, ctx.Ctx.Err()
	}
	// 让摘要保留清理前的完整上传信息，与最终文件列表独立。
	ctx.LastStageFiles = cloneFiles(files)
	keptFiles := e.deleteMarkedFiles(files)
	if len(results) > 0 {
		results[len(results)-1].OutputFiles = keptFiles
	}

	return results, nil
}

// deleteMarkedFiles 仅删除明确标记为待清理的文件，返回保留的文件列表。
func (e *Executor) deleteMarkedFiles(files []FileInfo) []FileInfo {
	var kept []FileInfo
	var uploadCleanup []FileInfo
	cfg := configs.GetCurrentConfig()

	for _, f := range files {
		if f.shouldDelete() {
			if f.Metadata["delete_all"] == true || f.Metadata[MetadataDeleteAfterUpload] == true {
				uploadCleanup = append(uploadCleanup, f)
			}
			if err := os.Remove(f.Path); err != nil {
				if !os.IsNotExist(err) {
					e.logger.Warnf("pipeline cleanup: 删除文件失败 %s: %v", f.Path, err)
					kept = append(kept, f) // 删除失败，文件仍在磁盘，保留记录
				}
			} else {
				e.logger.Infof("pipeline cleanup: 已删除 %s", f.Path)
				// 清除 DB 中的上传标记
				if cfg != nil {
					outPutPath, _ := filepath.Abs(cfg.OutPutPath)
					absFilePath, _ := filepath.Abs(f.Path)
					if relPath, relErr := filepath.Rel(outPutPath, absFilePath); relErr == nil {
						if delErr := metadata.GetStore().Delete(context.Background(), metadata.NamespaceUploaded, filepath.ToSlash(relPath)); delErr != nil {
							e.logger.Warnf("pipeline cleanup: 清除上传标记失败 %s: %v", f.Path, delErr)
						}
					}
				}
			}
		} else {
			kept = append(kept, f)
		}
	}

	// 仅检查上传清理涉及的字幕，避免波及同一任务中要求保留的文件。
	if len(uploadCleanup) > 0 {
		kept = e.cleanupOrphanedAssFiles(uploadCleanup, kept)
	}

	return kept
}

// cleanupOrphanedAssFiles 清理无关联视频文件的 .ass 文件
// allFiles: 原始文件列表（含已删除的视频），用于确定扫描目录
// keptFiles: 保留的文件列表，用于检查 Pipeline 内的 .ass 文件
func (e *Executor) cleanupOrphanedAssFiles(allFiles []FileInfo, keptFiles []FileInfo) []FileInfo {
	// 按目录分组。视频可能已经删除，字幕也可能只存在于磁盘上。
	byDirectory := map[string][]string{}
	for _, f := range allFiles {
		if f.Type == FileTypeVideo || strings.EqualFold(filepath.Ext(f.Path), ".ass") {
			dir := filepath.Dir(f.Path)
			byDirectory[dir] = append(byDirectory[dir], filepath.Base(f.Path))
		}
	}

	for dir, names := range byDirectory {
		listing, err := utils.ReadRecordingDirectory(dir)
		if err != nil {
			e.logger.Warnf("pipeline cleanup: 无法读取录制目录 %s，跳过字幕清理: %v", dir, err)
			continue
		}
		videoBaseNames := map[string]bool{}
		knownAssFiles := map[string]bool{}
		for _, name := range names {
			if base, ok := utils.RecordingVideoBase(name); ok {
				videoBaseNames[listing.Key(base)] = true
			} else if strings.EqualFold(filepath.Ext(name), ".ass") {
				knownAssFiles[listing.Key(name)] = true
			}
		}

		// 列表中的字幕和扫描发现的字幕共用一次判断，只有本任务的字幕才允许删除。
		onDisk := listing.VideoBases()
		for _, entry := range listing.Entries {
			name := entry.Name()
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(name), ".ass") {
				continue
			}
			base := listing.Key(utils.RecordingBase(name))
			if !videoBaseNames[base] && !knownAssFiles[listing.Key(name)] {
				continue
			}
			if onDisk[base] {
				continue
			}
			assPath := filepath.Join(dir, name)
			if err := os.Remove(assPath); err != nil {
				if !os.IsNotExist(err) {
					e.logger.Warnf("pipeline cleanup: 删除孤立 .ass 文件失败 %s: %v", assPath, err)
				}
			} else {
				e.logger.Infof("pipeline cleanup: 已删除孤立 .ass 文件 %s（无关联视频）", assPath)
			}
		}
	}

	// 仅从结果中移除确认已删除的字幕。目录读取或文件删除失败时保留记录。
	var kept []FileInfo
	for _, f := range keptFiles {
		if strings.EqualFold(filepath.Ext(f.Path), ".ass") {
			if _, err := os.Stat(f.Path); os.IsNotExist(err) {
				continue
			}
		}
		kept = append(kept, f)
	}
	return kept
}

// executeStage 执行单个阶段
func (e *Executor) executeStage(
	ctx *PipelineContext,
	stageCfg StageConfig,
	input []FileInfo,
) (output []FileInfo, commands []string, logs string, err error) {
	// 获取工厂
	factory, ok := e.getFactory(stageCfg.Name)
	if !ok {
		return nil, nil, "", fmt.Errorf("unknown stage: %s", stageCfg.Name)
	}

	// 创建阶段实例
	stage, err := factory(stageCfg)
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to create stage %s: %w", stageCfg.Name, err)
	}

	// 失败或取消时也要保留诊断信息，尤其是修复工具退出前的内存采样。
	output, err = stage.Execute(ctx, cloneFiles(input))

	// 如果阶段实现了 CommandRecorder 接口，获取命令记录
	if cr, ok := stage.(CommandRecorder); ok {
		commands = cr.GetCommands()
		logs = cr.GetLogs()
	}

	return output, commands, logs, err
}

// executeParallel 并行执行多个阶段
func (e *Executor) executeParallel(
	ctx *PipelineContext,
	stages []StageConfig,
	input []FileInfo,
) (output []FileInfo, commands []string, logs string, err error) {
	if len(stages) == 0 {
		return input, nil, "", nil
	}

	type parallelResult struct {
		index    int
		output   []FileInfo
		commands []string
		logs     string
		err      error
	}

	results := make(chan parallelResult, len(stages))
	var wg sync.WaitGroup

	for i, stageCfg := range stages {
		if !stageCfg.IsEnabled() {
			continue
		}

		wg.Add(1)
		bilisentry.Go(func() {
			defer wg.Done()

			// 每个并行分支使用相同的输入
			out, cmds, lg, err := e.executeStage(ctx, stageCfg, input)
			results <- parallelResult{
				index:    i,
				output:   out,
				commands: cmds,
				logs:     lg,
				err:      err,
			}
		})
	}

	// 等待所有并行阶段完成
	bilisentry.Go(func() {
		wg.Wait()
		close(results)
	})

	// 收集结果
	var allOutputs []FileInfo
	var allCommands []string
	var allLogs string
	var firstErr error

	for result := range results {
		if result.err != nil && firstErr == nil {
			firstErr = result.err
			e.logger.WithError(result.err).WithField("parallel_index", result.index).Error("parallel stage failed")
		}
		allOutputs = append(allOutputs, result.output...)
		allCommands = append(allCommands, result.commands...)
		if result.logs != "" {
			if allLogs != "" {
				allLogs += "\n---\n"
			}
			allLogs += result.logs
		}
	}

	if firstErr != nil {
		return nil, allCommands, allLogs, firstErr
	}

	// 去重输出文件（并行阶段可能输入相同的文件）
	output = deduplicateFiles(allOutputs)

	return output, allCommands, allLogs, nil
}

// CommandRecorder 命令记录接口（可选实现）
type CommandRecorder interface {
	GetCommands() []string
	GetLogs() string
}

// 阶段可能原地修改文件和 Metadata，不能污染重试用的输入或其他并行分支。
func cloneFiles(files []FileInfo) []FileInfo {
	cloned := slices.Clone(files)
	for i := range cloned {
		cloned[i].Metadata = maps.Clone(files[i].Metadata)
	}
	return cloned
}

// 在每个阶段落库前传递上传状态，使连续修复和中途重试都能沿用上一阶段的结果。
func inheritUploadState(input, output []FileInfo) {
	old := make(map[string]FileInfo, len(input))
	for _, f := range input {
		old[f.Path] = f
	}
	kept := make(map[string]bool, len(output))
	for _, f := range output {
		kept[f.Path] = true
	}
	for i, f := range output {
		if src, ok := old[f.Path]; ok {
			// 已存在的文件只继承自己的标记，包括重试时过滤已清理的原片后留下的副本。
			output[i].mergeUploadState(src)
			continue
		}
		// 只接受原文件不再输出、有明确来源的同名替换，排除分段和转码产物。
		if f.SourcePath != "" && !kept[f.SourcePath] && filepath.Base(f.Path) == filepath.Base(f.SourcePath) {
			output[i].mergeUploadState(old[f.SourcePath])
		}
	}
}

func (f *FileInfo) mergeUploadState(src FileInfo) {
	for _, key := range []string{"uploaded", MetadataDeleteAfterUpload, "delete_all"} {
		if src.Metadata[key] == true && f.Metadata[key] != true {
			if f.Metadata == nil {
				f.Metadata = make(map[string]any)
			}
			f.Metadata[key] = true
			if key == "delete_all" {
				f.Deletable = f.Deletable || src.Deletable
			}
		}
	}
}

// 并行分支和后续阶段可能返回同一路径的不同副本，清理与上传状态不能依赖完成顺序。
func deduplicateFiles(files []FileInfo) []FileInfo {
	seen := make(map[string]int)
	result := make([]FileInfo, 0, len(files))
	for _, f := range files {
		if i, ok := seen[f.Path]; ok {
			result[i].Deletable = result[i].Deletable || f.Deletable
			result[i].mergeUploadState(f)
			continue
		}
		seen[f.Path] = len(result)
		result = append(result, f)
	}
	return result
}

// backfillFileSizes 对 Size 为 0 的文件执行 os.Stat 回填大小
// 阶段内构造 FileInfo 时可能未 stat，导致摘要通知漏掉这些文件
func backfillFileSizes(files []FileInfo) {
	for i := range files {
		if files[i].Size == 0 {
			if fi, err := os.Stat(files[i].Path); err == nil {
				files[i].Size = fi.Size()
			}
		}
	}
}

// getTimeNow 获取当前时间（可用于测试时 mock）
var getTimeNow = func() time.Time {
	return time.Now()
}

// ExecuteAsync 异步执行管道（返回立即，结果通过回调获取）
func (e *Executor) ExecuteAsync(
	ctx *PipelineContext,
	config *PipelineConfig,
	initialFiles []FileInfo,
	onProgress func(stageIndex int, stageName string, status StageStatus),
	onComplete func(results []StageResult, err error),
) {
	bilisentry.GoWithContext(ctx.Ctx, func(goCtx context.Context) {
		// 更新上下文
		ctx.Ctx = goCtx
		results, err := e.Execute(ctx, config, initialFiles, 0, onProgress, nil)
		if onComplete != nil {
			onComplete(results, err)
		}
	})
}

// ValidateConfig 验证管道配置
func (e *Executor) ValidateConfig(config *PipelineConfig) error {
	if config == nil {
		return nil
	}

	for i, stage := range config.Stages {
		if stage.IsParallel() {
			// 验证并行阶段
			for j, ps := range stage.Parallel {
				if ps.Name == "" {
					return fmt.Errorf("parallel stage[%d][%d] has no name", i, j)
				}
				if _, ok := e.getFactory(ps.Name); !ok {
					return fmt.Errorf("unknown parallel stage[%d][%d]: %s", i, j, ps.Name)
				}
			}
		} else {
			if stage.Name == "" {
				return fmt.Errorf("stage[%d] has no name", i)
			}
			if _, ok := e.getFactory(stage.Name); !ok {
				return fmt.Errorf("unknown stage[%d]: %s", i, stage.Name)
			}
		}
	}

	return nil
}
