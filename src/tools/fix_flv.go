package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bililive-go/bililive-go/src/pkg/memstats"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	"github.com/bililive-go/bililive-go/src/pkg/streamprobe"
	"github.com/sirupsen/logrus"
)

// FLVRepairResult 即使失败也返回已收集的诊断信息。
type FLVRepairResult struct {
	Files   []string
	Command string
	PID     int
	PeakRSS uint64
	Stats   streamprobe.EnhancedFLVStats
}

// RepairFLV 先用内置修复器检查 Enhanced FLV。传统视频沿用录播姬的去重、时间轴修复和分段。
func RepairFLV(ctx context.Context, path string, logger logrus.FieldLogger) (FLVRepairResult, error) {
	return repairFLV(ctx, path, logger, nil, nil)
}

// 保留原有入口，所有调用方都经过相同的格式分流与资源限制。
func FixFlvByBililiveRecorder(ctx context.Context, path string) ([]string, error) {
	return FixFlvByBililiveRecorderWithPID(ctx, path, nil)
}

func FixFlvByBililiveRecorderWithPID(ctx context.Context, path string, onPID func(int)) ([]string, error) {
	result, err := repairFLV(ctx, path, logrus.StandardLogger(), onPID, nil)
	return result.Files, err
}

func repairFLV(ctx context.Context, path string, logger logrus.FieldLogger, onPID func(int), batch *FLVRepairBatch) (result FLVRepairResult, err error) {
	if !strings.EqualFold(filepath.Ext(path), ".flv") {
		result.Files = []string{path}
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	original, err := os.Stat(path)
	if err != nil {
		return result, err
	}
	if !original.Mode().IsRegular() || original.Size() == 0 {
		return result, errors.New("FLV 输入不是普通文件或内容为空")
	}

	if logger == nil {
		logger = logrus.StandardLogger()
	}
	stop := monitorRepair(os.Getpid(), logger, nil)
	result.Stats, err = processEnhanced(ctx, path, original, batch)
	result.PeakRSS = stop()
	if !errors.Is(err, streamprobe.ErrClassicFLV) {
		if err == nil {
			result.Files = []string{path}
		}
		return result, err
	}

	// 每次运行独占目录，不能误用上次中断留下的分段，也不能清理其他任务的文件。
	dir, err := batch.createDir(path)
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil || batch == nil || len(result.Files) <= 1 {
			_ = os.RemoveAll(dir)
		}
	}()
	result = FLVRepairResult{}
	count, err := result.runRecorder(ctx, path, dir, logger, onPID)
	if err != nil {
		return result, err
	}
	result.Files, err = batch.publishParts(ctx, path, original, dir, count)
	return result, err
}

// 正常的长录像仅顺序读取一遍。需要改写时，在原目录生成临时文件，
// 关闭所有文件句柄并确认原片未变后再替换，兼容 Windows。
func processEnhanced(ctx context.Context, path string, original os.FileInfo, batch *FLVRepairBatch) (streamprobe.EnhancedFLVStats, error) {
	scan := func(dst io.Writer) (streamprobe.EnhancedFLVStats, error) {
		src, err := os.Open(path)
		if err != nil {
			return streamprobe.EnhancedFLVStats{}, err
		}
		defer src.Close()
		return streamprobe.RepairEnhancedFLV(ctx, src, dst)
	}
	stats, err := scan(nil)
	if err != nil {
		return stats, err
	}
	if stats.FixedSizes == 0 && stats.TruncatedBytes == 0 {
		return stats, checkOriginal(ctx, path, original)
	}
	dir, err := batch.createDir(path)
	if err != nil {
		return stats, err
	}
	defer os.RemoveAll(dir)
	tmp, err := os.CreateTemp(dir, "enhanced-*")
	if err != nil {
		return stats, err
	}
	stats, err = scan(tmp)
	if err == nil {
		err = tmp.Chmod(original.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return stats, err
	}
	if err := checkOriginal(ctx, path, original); err != nil {
		return stats, err
	}
	return stats, os.Rename(tmp.Name(), path)
}

const (
	// 限制托管堆，并给运行时、原生库和文件映射留出额外空间。
	maxRepairParts    = 10000
	recorderHeapLimit = 256 << 20
	recorderRSSLimit  = 384 << 20
)

// monitorRepair 采样进程常驻内存。只有外部进程有独立的 RSS 限额。
// 停止函数等待采样退出，以免进程结束后继续跟踪复用的 PID。
func monitorRepair(pid int, logger logrus.FieldLogger, cancel context.CancelCauseFunc) func() uint64 {
	start := time.Now()
	done := make(chan struct{})
	stopped := make(chan struct{})
	var peak uint64
	bilisentry.Go(func() {
		defer close(stopped)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		lastLog := time.Time{}
		for {
			if mem, err := memstats.GetProcessMemory(pid); err == nil {
				peak = max(peak, mem.RSS)
				if time.Since(lastLog) >= 10*time.Second {
					logger.Infof("FLV 修复中，PID %d，RSS %.1f MiB，耗时 %s", pid, float64(mem.RSS)/(1<<20), time.Since(start).Round(time.Millisecond))
					lastLog = time.Now()
				}
				if cancel != nil && mem.RSS > recorderRSSLimit {
					cancel(fmt.Errorf("录播姬修复进程 RSS 超过 %d MiB，已停止修复", recorderRSSLimit>>20))
					return
				}
			}
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	})
	return func() uint64 {
		close(done)
		<-stopped
		return peak
	}
}

// 继续排空管道，但不把整份工具输出放入主进程内存或任务日志。
type limitedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	n := min(len(p), o.limit-o.buf.Len())
	o.buf.Write(p[:n])
	o.overflow = o.overflow || n < len(p)
	return len(p), nil
}

func (result *FLVRepairResult) runRecorder(ctx context.Context, path, dir string, logger logrus.FieldLogger, onPID func(int)) (int, error) {
	api := Get()
	if api == nil {
		return 0, errors.New("外部工具尚未初始化")
	}
	dotnet, err := api.GetTool("dotnet")
	if err != nil || !dotnet.DoesToolExist() {
		return 0, errors.New("未安装 .NET 运行时，无法修复普通 FLV")
	}
	recorder, err := api.GetTool("bililive-recorder")
	if err != nil || !recorder.DoesToolExist() {
		return 0, errors.New("未安装录播姬，无法修复普通 FLV")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, dotnet.GetToolPath(), recorder.GetToolPath(), "tool", "fix", path, filepath.Join(dir, "out.flv"), "--json")
	result.Command = cmd.String()
	// .NET 通过环境变量接收十六进制字节数。只修改本次修复的子进程。
	cmd.Env = append(cmd.Environ(), fmt.Sprintf("DOTNET_GCHeapHardLimit=%X", recorderHeapLimit))
	stdout, stderr := &limitedOutput{limit: 1 << 20}, &limitedOutput{limit: 4096}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Windows 下由 Job Object 保证主进程异常退出时修复进程也随之退出。
	var stop func() uint64
	name := ""
	err = runWithKillOnCloseAndGetPID(cmd, func(pid int) {
		result.PID = pid
		name = fmt.Sprintf("fix-flv-%d", pid)
		RegisterProcess(name, pid, ProcessCategoryRecorder)
		stop = monitorRepair(pid, logger, cancel)
		if onPID != nil {
			onPID(pid)
		}
	})
	if stop != nil {
		UnregisterProcess(name)
		result.PeakRSS = stop()
	}
	if cause := context.Cause(ctx); cause != nil {
		return 0, cause
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return 0, fmt.Errorf("运行录播姬失败: %w", err)
	}
	if stdout.overflow {
		return 0, errors.New("录播姬修复报告超过 1 MiB，无法校验结果")
	}
	var report struct {
		Status, ErrorMessage string
		Data                 struct {
			OutputFileCount int
			Unrepairable    bool
		}
	}
	decodeErr := json.Unmarshal(stdout.buf.Bytes(), &report)
	if strings.Contains(report.ErrorMessage, "OutOfMemory") || strings.Contains(stderr.buf.String(), "Out of memory") {
		return 0, fmt.Errorf("录播姬修复时内存不足（托管堆上限 %d MiB）", recorderHeapLimit>>20)
	}
	if decodeErr != nil {
		return 0, fmt.Errorf("录播姬修复报告无效（退出码 %d）: %w %.1024s", cmd.ProcessState.ExitCode(), decodeErr, stderr.buf.String())
	}
	if report.Data.Unrepairable {
		return 0, errors.New("录播姬报告此文件不可修复")
	}
	if err != nil || !strings.EqualFold(report.Status, "OK") {
		return 0, fmt.Errorf("录播姬修复失败（退出码 %d，状态 %.64s）: %.1024s %.1024s",
			cmd.ProcessState.ExitCode(), report.Status, report.ErrorMessage, stderr.buf.String())
	}
	return report.Data.OutputFileCount, nil
}

func checkOriginal(ctx context.Context, path string, original os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, original) || info.Size() != original.Size() || !info.ModTime().Equal(original.ModTime()) {
		return errors.New("修复期间原文件发生变化，放弃替换")
	}
	return nil
}

// 仅接受本次私有目录里的标准分段。全部校验、发布成功前不删除原片。
func (b *FLVRepairBatch) publishParts(ctx context.Context, path string, original os.FileInfo, dir string, count int) ([]string, error) {
	if count <= 0 || count > maxRepairParts {
		return nil, fmt.Errorf("录播姬返回的分段数量异常: %d", count)
	}
	parts := make([]string, count)
	infos := make([]os.FileInfo, count)
	var total int64
	for i := range parts {
		parts[i] = filepath.Join(dir, fmt.Sprintf("out.fix_p%03d.flv", i+1))
		info, err := os.Lstat(parts[i])
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, fmt.Errorf("修复分段 %d 无效或为空", i+1)
		}
		infos[i] = info
		total += info.Size()
	}
	if total < original.Size()-original.Size()/10 {
		// CBR 编码的填充 NAL 可能占原片数成。只有音视频内容核对一致时，
		// 才从原片大小中扣除录播姬实际移除的填充，仍对剩余部分执行 90% 检查。
		removed, err := streamprobe.VerifyAVCFillerRemoval(ctx, path, parts)
		if err != nil {
			return nil, fmt.Errorf("修复后总大小 %d 不足原文件 %d 的 90%%，%w", total, original.Size(), err)
		}
		expected := original.Size() - removed
		if total < expected-expected/10 {
			return nil, fmt.Errorf("修复后总大小 %d 不足原文件扣除 %d 字节填充后的 90%%", total, removed)
		}
		for i, part := range parts {
			if err := checkOriginal(ctx, part, infos[i]); err != nil {
				return nil, fmt.Errorf("核对修复分段 %d 时文件发生变化: %w", i+1, err)
			}
		}
	}
	if err := checkOriginal(ctx, path, original); err != nil {
		return nil, err
	}
	if count == 1 {
		if err := os.Rename(parts[0], path); err != nil {
			return nil, err
		}
		return []string{path}, nil
	}
	split := pendingSplit{path: path, original: original, dir: dir, infos: infos}
	// 发布多段期间取消、文件冲突或原片发生变化时，撤销本次创建的文件。
	published := false
	defer func() {
		if !published {
			split.rollback()
		}
	}()
	for i, part := range parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest := splitName(path, i+1)
		// 优先保留工作目录中的同一份文件，直到分段列表持久化。
		if err := os.Link(part, dest); err == nil {
			split.outputs = append(split.outputs, dest)
			continue
		}
		// 不支持硬链接的文件系统使用独占创建和重命名。
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) && b != nil {
			// 无硬链接的磁盘在崩溃后可能留下无法确认归属的产物。保留它，另选空闲名称。
			ext := filepath.Ext(dest)
			f, err = os.CreateTemp(filepath.Dir(dest), strings.TrimSuffix(filepath.Base(dest), ext)+"-*"+ext)
			if err == nil {
				dest = f.Name()
			}
		}
		if err != nil {
			return nil, err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(dest)
			return nil, err
		}
		if err := os.Rename(part, dest); err != nil {
			_ = os.Remove(dest)
			return nil, err
		}
		// exFAT 等文件系统重命名后 inode 可能变化。
		infos[i], err = os.Lstat(dest)
		if err != nil {
			return nil, err
		}
		split.outputs = append(split.outputs, dest)
	}
	if err := checkOriginal(ctx, path, original); err != nil {
		return nil, err
	}
	if b != nil {
		b.splits = append(b.splits, split)
	} else if err := os.Remove(path); err != nil {
		return nil, err
	}
	published = true
	return split.outputs, nil
}
