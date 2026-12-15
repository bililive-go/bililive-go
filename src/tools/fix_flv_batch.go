package tools

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// FLVRepairBatch 管理一个修复阶段的分段。任务保存输出列表后才能删除已拆分的原片。
// 零值用于没有持久化任务的独立调用。
type FLVRepairBatch struct {
	key    string
	splits []pendingSplit
}

type pendingSplit struct {
	path     string
	original os.FileInfo
	dir      string
	outputs  []string
	infos    []os.FileInfo
}

// 由持久化的任务 ID、创建时间和输入路径定位本任务的临时目录，避免扫描或清理其他录像。
func NewFLVRepairBatch(id int64, created time.Time) *FLVRepairBatch {
	return &FLVRepairBatch{key: fmt.Sprintf("%d-%d", id, created.UnixNano())}
}

func (b *FLVRepairBatch) workDir(path string) string {
	key := sha256.Sum256([]byte(b.key + ":" + path))
	return filepath.Join(filepath.Dir(path), fmt.Sprintf(".fix-flv-%x", key[:16]))
}

func (b *FLVRepairBatch) createDir(path string) (string, error) {
	if b == nil || b.key == "" {
		return os.MkdirTemp(filepath.Dir(path), ".fix-flv-")
	}
	dir := b.workDir(path)
	return dir, os.Mkdir(dir, 0700)
}

func (b *FLVRepairBatch) Repair(ctx context.Context, path string, logger logrus.FieldLogger) (FLVRepairResult, error) {
	return repairFLV(ctx, path, logger, nil, b)
}

func splitName(path string, index int) string {
	ext := filepath.Ext(path)
	return fmt.Sprintf("%s%03d%s", strings.TrimSuffix(path, ext), index, ext)
}

// CleanupCommitted 仅移除已落库分段的工作目录，不删除对外发布的文件。
func (b *FLVRepairBatch) CleanupCommitted(path string) error {
	return os.RemoveAll(b.workDir(path))
}

// DiscardInterrupted 仅清理本任务留下的工作目录。发布时保留硬链接作为归属凭证，
// 即使在发布到一半时崩溃，也不会因同名而删除其他任务的录像。
func (b *FLVRepairBatch) DiscardInterrupted(path string) error {
	dir := b.workDir(path)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("无法确认修复工作目录 %s", dir)
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("找不到原片，保留修复产物 %s: %w", dir, err)
	}
	// 同名避让时分段会被移出工作目录，编号不一定连续。
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		i, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "out.fix_p"), ".flv"))
		if err != nil || i < 1 || i > maxRepairParts || name != fmt.Sprintf("out.fix_p%03d.flv", i) {
			continue
		}
		src, err := entry.Info()
		if err != nil {
			return err
		}
		dest := splitName(path, i)
		if dst, err := os.Lstat(dest); err == nil && os.SameFile(src, dst) {
			if err := os.Remove(dest); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(dir)
}

func (s *pendingSplit) rollback() {
	for i, output := range s.outputs {
		if info, err := os.Lstat(output); err == nil && os.SameFile(info, s.infos[i]) {
			_ = os.Remove(output)
		}
	}
}

func (s *pendingSplit) removeOriginal() error {
	for i, output := range s.outputs {
		if err := checkOriginal(context.Background(), output, s.infos[i]); err != nil {
			return fmt.Errorf("修复产物 %s 已改变: %w", output, err)
		}
	}
	if err := checkOriginal(context.Background(), s.path, s.original); err != nil {
		return err
	}
	return os.Remove(s.path)
}

// Finish 在阶段失败时回滚本次分段，在输出持久化后才移除未被改动的原片。
func (b *FLVRepairBatch) Finish(committed bool) {
	for _, split := range b.splits {
		if committed {
			if err := split.removeOriginal(); err != nil {
				logrus.WithError(err).Warnf("分段已保存，未清理原片 %s", split.path)
			}
		} else {
			split.rollback()
		}
		_ = os.RemoveAll(split.dir)
	}
	b.splits = nil
}
