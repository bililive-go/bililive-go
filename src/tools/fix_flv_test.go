package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	remotetools "github.com/kira1928/remotetools/pkg/tools"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func repairTestFile(t *testing.T, video ...[]byte) (string, []byte) {
	t.Helper()
	data := repairTestData(video...)
	path := filepath.Join(t.TempDir(), "原片.FLV")
	require.NoError(t, os.WriteFile(path, data, 0644))
	return path, data
}

func repairTestData(video ...[]byte) []byte {
	data := []byte{'F', 'L', 'V', 1, 1, 0, 0, 0, 9, 0, 0, 0, 0}
	for _, body := range video {
		data = append(data, 9, byte(len(body)>>16), byte(len(body)>>8), byte(len(body)), 0, 0, 0, 0, 0, 0, 0)
		data = append(data, body...)
		data = binary.BigEndian.AppendUint32(data, uint32(11+len(body)))
	}
	return data
}

func TestRepairFLVEnhanced(t *testing.T) {
	path, data := repairTestFile(t, []byte("\x90hvc1\x01"), []byte("\x93hvc1\x02"))
	require.NoError(t, os.Truncate(path, int64(len(data)-4)))
	result, err := RepairFLV(t.Context(), path, logrus.StandardLogger())
	require.NoError(t, err)
	require.Equal(t, []string{path}, result.Files)
	require.Zero(t, result.PID)
	require.Equal(t, 1, result.Stats.FixedSizes)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)

	// 正常文件无需改写。
	before, err := os.Stat(path)
	require.NoError(t, err)
	result, err = RepairFLV(t.Context(), path, logrus.StandardLogger())
	require.NoError(t, err)
	require.Zero(t, result.Stats.FixedSizes)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))

	// 负载不完整不能当作只缺长度字段处理。
	data = data[:len(data)-5]
	require.NoError(t, os.WriteFile(path, data, 0644))
	_, err = RepairFLV(t.Context(), path, logrus.StandardLogger())
	require.ErrorContains(t, err, "不完整")
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

func TestPublishPartsPreservesOriginal(t *testing.T) {
	path, data := repairTestFile(t, []byte{0x17, 0, 0, 0, 0, 1})
	original, err := os.Stat(path)
	require.NoError(t, err)
	dir := filepath.Join(filepath.Dir(path), ".fix-flv")
	require.NoError(t, os.Mkdir(dir, 0700))
	first := filepath.Join(dir, "out.fix_p001.flv")
	second := filepath.Join(dir, "out.fix_p002.flv")
	require.NoError(t, os.WriteFile(first, []byte{0}, 0644))
	_, err = (*FLVRepairBatch)(nil).publishParts(t.Context(), path, original, dir, 1)
	require.ErrorContains(t, err, "90%")
	_, err = (*FLVRepairBatch)(nil).publishParts(t.Context(), path, original, dir, 2)
	require.ErrorIs(t, err, os.ErrNotExist)

	// 第二段文件名被占用时，第一段也要回滚，不能覆盖原有文件。
	base := filepath.Join(filepath.Dir(path), "原片")
	require.NoError(t, os.WriteFile(second, data, 0644))
	require.NoError(t, os.WriteFile(base+"002.FLV", []byte("其他任务"), 0644))
	_, err = (*FLVRepairBatch)(nil).publishParts(t.Context(), path, original, dir, 2)
	require.ErrorIs(t, err, os.ErrExist)
	require.NoFileExists(t, base+"001.FLV")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)
	got, err = os.ReadFile(base + "002.FLV")
	require.NoError(t, err)
	require.Equal(t, "其他任务", string(got))

	require.NoError(t, os.Remove(base+"002.FLV"))
	require.NoError(t, os.WriteFile(first, data, 0644))
	output, err := (*FLVRepairBatch)(nil).publishParts(t.Context(), path, original, dir, 2)
	require.NoError(t, err)
	require.Equal(t, []string{base + "001.FLV", base + "002.FLV"}, output)
	require.NoFileExists(t, path)
}

func TestPublishPartsAVCFiller(t *testing.T) {
	config := []byte{0x17, 0, 0, 0, 0, 1, 0x64, 0, 31, 0xff, 0xe1, 0, 2, 0x67, 1, 1, 0, 2, 0x68, 1}
	key := []byte{0x17, 1, 0, 0, 0, 0, 0, 0, 2, 0x65, 1}
	frame := []byte{0x27, 1, 0, 0, 0, 0, 0, 0, 2, 0x41, 2}
	padded := append(bytes.Clone(key), 0, 0, 0, 102, 0x0c)
	padded = append(padded, bytes.Repeat([]byte{0xff}, 100)...)
	padded = append(padded, 0x80)
	changed := bytes.Clone(frame)
	changed[len(changed)-1]++
	end := []byte{0x17, 2, 0, 0, 0}
	source := [][]byte{config, padded, frame}
	for _, tc := range []struct {
		name   string
		input  [][]byte
		output [][]byte
		ok     bool
	}{
		{"只移除填充", source, [][]byte{config, key, frame}, true},
		{"少一帧", source, [][]byte{config, key}, false},
		{"同样帧数但内容改变", source, [][]byte{config, key, changed}, false},
		{"扣除填充仍不足九成", append(source, end), [][]byte{config, key, frame}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, original := repairTestFile(t, tc.input...)
			output := repairTestData(tc.output...)
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Less(t, len(output)*10, len(original)*9)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "out.fix_p001.flv"), output, 0644))
			files, err := (*FLVRepairBatch)(nil).publishParts(t.Context(), path, info, dir, 1)
			want := original
			if tc.ok {
				require.NoError(t, err)
				require.Equal(t, []string{path}, files)
				want = output
			} else {
				require.ErrorContains(t, err, "90%")
				require.Empty(t, files)
			}
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestRecorderFixProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("模拟外部工具使用 POSIX shell")
	}
	path, data := repairTestFile(t, []byte{0x17, 0, 0, 0, 0, 1})
	script := filepath.Join(t.TempDir(), "dotnet")
	for _, name := range []string{"dotnet", "bililive-recorder"} {
		prev := remotetools.GetDevToolOverride(name)
		t.Cleanup(func() {
			remotetools.ClearDevToolOverride(name)
			if prev != "" {
				remotetools.SetDevToolOverride(name, prev)
			}
		})
		remotetools.SetDevToolOverride(name, script)
	}

	for _, tc := range []struct {
		name, script, want string
	}{
		{"成功", `test "$DOTNET_GCHeapHardLimit" = 10000000 || exit 1
cp "$4" "${5%.flv}.fix_p001.flv"
echo '{"Status":"OK","Data":{"OutputFileCount":1}}'`, ""},
		{"内存错误", `echo '{"Status":"Error","ErrorMessage":"System.OutOfMemoryException"}'; exit 1`, "内存不足"},
		{"不可修复", `echo '{"Status":"OK","Data":{"Unrepairable":true,"OutputFileCount":1}}'`, "不可修复"},
		{"报告过长", "head -c 1200000 /dev/zero", "报告超过"},
		{"取消", "exec sleep 20", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+tc.script+"\n"), 0755))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var registered int
			_, err := FixFlvByBililiveRecorderWithPID(ctx, path, func(pid int) {
				for _, p := range GetProcessesByCategory(ProcessCategoryRecorder) {
					if p.PID == pid {
						registered = pid
					}
				}
				if tc.name == "取消" {
					cancel()
				}
			})
			require.Positive(t, registered)
			require.NotContains(t, GetPIDsByCategory(ProcessCategoryRecorder), registered)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.True(t, bytes.Equal(data, got))
			files, err := os.ReadDir(filepath.Dir(path))
			require.NoError(t, err)
			require.Len(t, files, 1)
		})
	}
}

func TestRepairBatchLifecycle(t *testing.T) {
	for _, op := range []string{"后续文件失败", "提交", "异常退出", "同名文件被替换"} {
		t.Run(op, func(t *testing.T) {
			path, data := repairTestFile(t, []byte{0x17, 0, 0, 0, 0, 1})
			original, err := os.Stat(path)
			require.NoError(t, err)
			batch := NewFLVRepairBatch(397, original.ModTime())
			dir, err := batch.createDir(path)
			require.NoError(t, err)
			first := filepath.Join(dir, "out.fix_p001.flv")
			require.NoError(t, os.WriteFile(first, data, 0644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "out.fix_p002.flv"), data, 0644))
			outputs, err := batch.publishParts(t.Context(), path, original, dir, 2)
			require.NoError(t, err)
			require.FileExists(t, path)
			require.Len(t, outputs, 2)
			switch op {
			case "后续文件失败":
				batch.Finish(false)
			case "提交":
				batch.Finish(true)
				require.NoFileExists(t, path)
				for _, output := range outputs {
					require.FileExists(t, output)
				}
				require.NoDirExists(t, dir)
				return
			default:
				if _, err := os.Stat(first); os.IsNotExist(err) {
					t.Skip("工作盘不支持硬链接")
				}
				if op == "同名文件被替换" {
					require.NoError(t, os.Remove(outputs[0]))
					require.NoError(t, os.WriteFile(outputs[0], []byte("其他任务"), 0644))
				}
				restarted := NewFLVRepairBatch(397, original.ModTime())
				require.NoError(t, restarted.DiscardInterrupted(path))
			}
			require.NoDirExists(t, dir)
			require.FileExists(t, path)
			if op == "同名文件被替换" {
				require.FileExists(t, outputs[0])
			} else {
				require.NoFileExists(t, outputs[0])
			}
			require.NoFileExists(t, outputs[1])
		})
	}
}

func TestRepairBatchRecoveryWithMissingPart(t *testing.T) {
	for _, committed := range []bool{false, true} {
		path, data := repairTestFile(t, []byte{0x17, 0, 0, 0, 0, 1})
		original, err := os.Stat(path)
		require.NoError(t, err)
		batch := NewFLVRepairBatch(397, original.ModTime())
		dir, err := batch.createDir(path)
		require.NoError(t, err)
		// 第二个分段已改名移出工作目录，只剩第一和第三个硬链接。
		for _, i := range []int{1, 3} {
			name := filepath.Join(dir, fmt.Sprintf("out.fix_p%03d.flv", i))
			require.NoError(t, os.WriteFile(name, data, 0644))
			if err := os.Link(name, splitName(path, i)); err != nil {
				t.Skipf("工作盘不支持硬链接: %v", err)
			}
		}
		require.NoError(t, os.WriteFile(splitName(path, 2), []byte("同名录像"), 0644))
		if committed {
			require.NoError(t, batch.CleanupCommitted(path))
			require.FileExists(t, splitName(path, 1))
			require.FileExists(t, splitName(path, 3))
		} else {
			require.NoError(t, batch.DiscardInterrupted(path))
			require.NoFileExists(t, splitName(path, 1))
			require.NoFileExists(t, splitName(path, 3))
		}
		require.NoDirExists(t, dir)
		require.FileExists(t, splitName(path, 2))
		require.FileExists(t, path)
	}
}
