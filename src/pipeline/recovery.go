package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/bililive-go/bililive-go/src/tools"
	"github.com/sirupsen/logrus"
)

// 旧任务只保存了 uploaded，文件被修复阶段替换后甚至没有该标记。
// 按任务保存的配置和已完成的阶段重放上传状态，不使用当前全局配置。
func (task *PipelineTask) resumeFiles(files []FileInfo, startStage int) []FileInfo {
	if startStage <= 0 || task.PipelineConfig == nil || len(task.StageResults) < startStage {
		return files
	}
	var previous []FileInfo
	index := 0
	for _, stage := range task.PipelineConfig.Stages {
		if index == startStage {
			break
		}
		if !stage.IsEnabled() {
			continue
		}
		result := task.StageResults[index]
		index++
		if result.Status != StageStatusCompleted || result.StageName != stage.Name {
			continue
		}
		output := cloneFiles(result.OutputFiles)
		restoreLegacyUploadCleanup(stage, result.Commands, output)
		inheritUploadState(previous, output)
		previous = output
	}
	files = cloneFiles(files)
	inheritUploadState(previous, files)
	return files
}

// 旧版并行组汇总所有分支的命令。只有明确启用删除、文件符合筛选条件，
// 且能确认该分支向对应存储上传了这个文件时，才补上删除标记。
func restoreLegacyUploadCleanup(stage StageConfig, commands []string, files []FileInfo) {
	if !stage.IsEnabled() || len(commands) == 0 {
		return
	}
	if stage.IsParallel() {
		for _, branch := range stage.Parallel {
			restoreLegacyUploadCleanup(branch, commands, files)
		}
		return
	}
	storage := stage.GetStringOption(OptionStorage, "")
	if stage.Name != StageNameCloudUpload || storage == "" ||
		!stage.GetBoolOption(OptionDeleteAfter, false) || stage.GetBoolOption(OptionDeleteAllAfter, false) ||
		stage.GetStringOption(OptionUploadTiming, "") == "immediate" {
		return
	}
	for _, f := range files {
		if _, marked := f.Metadata[MetadataDeleteAfterUpload]; marked || f.Metadata["uploaded"] != true || !stage.IncludesUploadFile(f) {
			continue
		}
		prefix := "upload " + f.Path + " to " + storage + "/"
		if slices.ContainsFunc(commands, func(cmd string) bool { return strings.HasPrefix(cmd, prefix) }) {
			f.Metadata[MetadataDeleteAfterUpload] = true
		}
	}
}

// CurrentStage 是已启用阶段中的下标，不能直接索引原始配置。
func (task *PipelineTask) currentStageConfig() *StageConfig {
	if task.PipelineConfig == nil {
		return nil
	}
	index := 0
	for i := range task.PipelineConfig.Stages {
		stage := &task.PipelineConfig.Stages[i]
		if !stage.IsEnabled() {
			continue
		}
		if index == task.CurrentStage {
			return stage
		}
		index++
	}
	return nil
}

func containsFLVRepair(stage *StageConfig) bool {
	if stage == nil || !stage.IsEnabled() {
		return false
	}
	if stage.Name == StageNameFixFlv {
		return true
	}
	for i := range stage.Parallel {
		if containsFLVRepair(&stage.Parallel[i]) {
			return true
		}
	}
	return false
}

// 在分段列表落库与原片清理之间退出时，只清理已核实输出的私有工作目录。
// 重启后无法确认同名原片仍是原来的文件，保留并提示用户检查。
func cleanupCommittedRepair(task *PipelineTask, result *StageResult) {
	batch := tools.NewFLVRepairBatch(task.ID, task.CreatedAt)
	parts := make(map[string][]FileInfo)
	for _, file := range result.OutputFiles {
		if file.SourcePath != "" && file.SourcePath != file.Path {
			parts[file.SourcePath] = append(parts[file.SourcePath], file)
		}
	}
	for path, outputs := range parts {
		if len(outputs) < 2 {
			continue
		}
		complete := true
		for _, file := range outputs {
			if info, err := os.Lstat(file.Path); err != nil || !info.Mode().IsRegular() || info.Size() != file.Size || file.Size == 0 {
				complete = false
				break
			}
		}
		if !complete {
			result.Logs += fmt.Sprintf("分段未通过校验，保留修复工作目录，请检查 %s 的分段。\n", path)
			continue
		}
		if err := batch.CleanupCommitted(path); err != nil {
			result.Logs += fmt.Sprintf("清理修复工作目录失败: %v\n", err)
		}
		if _, err := os.Stat(path); err == nil {
			result.Logs += fmt.Sprintf("分段已保存，重启后仍保留原片，请确认是否需要清理: %s\n", path)
		}
	}
}

// 只在启动调度器之前调用。按旧任务保存的阶段恢复，不用当前配置改写历史任务。
func resetRunningTasks(ctx context.Context, store Store) error {
	running := PipelineStatusRunning
	tasks, err := store.ListTasks(ctx, TaskFilter{Status: &running})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		stage := task.currentStageConfig()
		if containsFLVRepair(stage) {
			i := task.CurrentStage
			if i < len(task.StageResults) && task.StageResults[i].Status == StageStatusCompleted {
				// 修复结果已落库，下一阶段还没来得及开始。CurrentFiles 已经是修复产物。
				if stage.Name == StageNameFixFlv && !stage.IsParallel() {
					cleanupCommittedRepair(task, &task.StageResults[i])
				}
				task.CurrentStage++
				task.UpdateProgress()
			} else {
				batch := tools.NewFLVRepairBatch(task.ID, task.CreatedAt)
				for _, file := range task.CurrentFiles {
					if err := batch.DiscardInterrupted(file.Path); err != nil {
						logrus.WithError(err).WithField("task_id", task.ID).Warn("清理中断修复的临时文件失败")
					}
				}
				reason := errors.New("上次运行在修复 FLV 时中断，已停止自动重试。请检查输入文件后决定是否重试或跳过。")
				task.MarkFailed(reason)
				result := StageResult{
					StageName: stage.Name, StageIndex: i, Status: StageStatusFailed,
					InputFiles: task.CurrentFiles, ErrorMessage: reason.Error(),
				}
				if i == 0 && task.StartedAt != nil {
					result.StartedAt = *task.StartedAt
				}
				if i < len(task.StageResults) {
					task.StageResults = task.StageResults[:i]
				}
				task.AddStageResult(result)
				logrus.WithField("task_id", task.ID).Warn(reason)
			}
		}
		if task.Status == PipelineStatusRunning {
			task.Status = PipelineStatusPending
			task.StartedAt = nil
		}
		if err := store.UpdateTask(ctx, task); err != nil {
			return err
		}
	}
	return nil
}

// SkipFailedFLVRepair 仅允许用户显式跳过失败的独立修复阶段，保留其他阶段及原始配置。
func (m *Manager) SkipFailedFLVRepair(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.runningTasks[id] != nil {
		return errors.New("管理器已关闭或任务正在运行")
	}
	task, err := m.store.GetTask(m.ctx, id)
	if err != nil {
		return err
	}
	stage := task.currentStageConfig()
	i := task.CurrentStage
	if !task.CanRetry || task.Status != PipelineStatusFailed || stage == nil ||
		stage.IsParallel() || stage.Name != StageNameFixFlv || i+1 >= task.TotalStages ||
		len(task.StageResults) != i+1 || task.StageResults[i].Status != StageStatusFailed ||
		task.StageResults[i].StageName != StageNameFixFlv {
		return errors.New("只允许跳过失败且有后续阶段的 FLV 修复")
	}
	if len(task.CurrentFiles) == 0 {
		return errors.New("没有可继续处理的文件")
	}
	for _, file := range task.CurrentFiles {
		if info, err := os.Stat(file.Path); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("输入文件不可用，无法跳过修复: %s", file.Path)
		}
	}
	result := &task.StageResults[i]
	result.Status = StageStatusSkipped
	result.OutputFiles = task.CurrentFiles
	now := time.Now()
	result.CompletedAt = &now
	if result.ErrorMessage != "" {
		result.Logs += result.ErrorMessage + "\n"
		result.ErrorMessage = ""
	}
	result.Logs += "用户选择跳过 FLV 修复，直接使用原文件继续处理。"
	task.CurrentStage++
	task.UpdateProgress()
	task.Status = PipelineStatusPending
	task.StartedAt, task.CompletedAt = nil, nil
	task.ErrorMessage = ""
	if err := m.store.UpdateTask(m.ctx, task); err != nil {
		return err
	}
	m.broadcastTaskUpdate(task)
	m.wg.Add(1)
	bilisentry.Go(func() {
		defer m.wg.Done()
		m.scheduleNextTasks()
	})
	return nil
}
