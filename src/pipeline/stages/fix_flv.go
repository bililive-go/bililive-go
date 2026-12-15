package stages

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/tools"
	"github.com/sirupsen/logrus"
)

// FixFlvStage FLV 修复阶段
type FixFlvStage struct {
	commands []string
	logs     strings.Builder
}

func NewFixFlvStage(pipeline.StageConfig) (pipeline.Stage, error) {
	return &FixFlvStage{}, nil
}

func (s *FixFlvStage) Name() string {
	return pipeline.StageNameFixFlv
}

func (s *FixFlvStage) Execute(ctx *pipeline.PipelineContext, input []pipeline.FileInfo) ([]pipeline.FileInfo, error) {
	var logger logrus.FieldLogger = logrus.StandardLogger()
	if ctx.Logger != nil {
		logger = ctx.Logger
	}
	batch := ctx.FLVRepairBatch
	if batch == nil {
		batch = &tools.FLVRepairBatch{}
	}
	success := false
	defer func() {
		if !success || ctx.FLVRepairBatch == nil {
			batch.Finish(success)
		}
	}()
	var output []pipeline.FileInfo
	for _, file := range input {
		if file.Type != pipeline.FileTypeVideo || !strings.EqualFold(filepath.Ext(file.Path), ".flv") {
			output = append(output, file)
			continue
		}

		start := time.Now()
		logger.Infof("开始修复 FLV 文件: %s", file.Path)
		result, err := batch.Repair(ctx.Ctx, file.Path, logger)
		if result.Command != "" {
			s.commands = append(s.commands, result.Command)
		}
		detail := fmt.Sprintf("内置检查，工作缓冲 %d KiB，视频帧 %d，关键帧 %d，需修正的长度字段 %d，主进程",
			(result.Stats.BufferBytes+1023)/1024, result.Stats.Frames, result.Stats.Keyframes, result.Stats.FixedSizes)
		if result.Stats.TruncatedBytes > 0 {
			detail = fmt.Sprintf("清除末尾不完整标签 %d 字节，", result.Stats.TruncatedBytes) + detail
		}
		if result.PID != 0 {
			detail = fmt.Sprintf("录播姬 PID %d，子进程", result.PID)
		}
		summary := fmt.Sprintf("%s，耗时 %s，%s RSS 采样峰值 %.1f MiB",
			filepath.Base(file.Path), time.Since(start).Round(time.Millisecond), detail, float64(result.PeakRSS)/(1<<20))
		if err != nil {
			fmt.Fprintf(&s.logs, "修复失败，%s，%v\n", summary, err)
			logger.Warnf("FLV 修复失败，%s，%v", summary, err)
			return nil, fmt.Errorf("修复 FLV 失败，未删除原片 %s: %w", file.Path, err)
		}
		fmt.Fprintf(&s.logs, "修复完成，%s，输出 %d 个文件\n", summary, len(result.Files))
		logger.Infof("FLV 修复完成，%s，输出 %d 个文件", summary, len(result.Files))
		for _, path := range result.Files {
			output = append(output, pipeline.FileInfo{
				Path:       path,
				Type:       pipeline.FileTypeVideo,
				SourcePath: file.Path,
			})
		}
	}
	success = true
	return output, nil
}

func (s *FixFlvStage) GetCommands() []string {
	return s.commands
}

func (s *FixFlvStage) GetLogs() string {
	return s.logs.String()
}
