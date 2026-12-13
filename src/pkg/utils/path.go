package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"
)

const (
	// Windows 传统 MAX_PATH 为 260，其中包含结尾的 NUL。
	windowsMaxFilePathLength = 259
	// 创建目录时需要为 8.3 文件名预留 12 个字符。
	windowsMaxDirPathLength   = 247
	windowsMaxComponentLength = 255
)

// RecordingExt 返回录制文件的扩展名。模板末尾的纯数字是编号或日期的一部分，
// 如 clip.01 和 live.2023.10.01 都没有扩展名，而 clip.01.flv 的扩展名为 .flv。
func RecordingExt(path string) string {
	ext := filepath.Ext(path)
	if len(ext) > 1 && strings.Trim(ext[1:], "0123456789") == "" {
		return ""
	}
	return ext
}

// RecordingBase 去掉录制扩展名，保留目录和编号，供字幕、封面和转封装共用。
func RecordingBase(path string) string {
	return strings.TrimSuffix(path, RecordingExt(path))
}

// BurnedVideoPath 供路径预检和字幕烧录共用。即使文件系统忽略大小写，成品也必须与源文件分开。
func BurnedVideoPath(source string) string {
	base := RecordingBase(source)
	if strings.EqualFold(filepath.Ext(source), ".mkv") {
		return base + ".burned.mkv"
	}
	return base + ".mkv"
}

// RecordingVideoBase 只为可关联弹幕的视频返回基名，排除封面、文本和字幕本身。
func RecordingVideoBase(path string) (string, bool) {
	ext := RecordingExt(path)
	switch strings.ToLower(ext) {
	case ".flv", ".mkv", ".ts", ".mp4", "":
		return strings.TrimSuffix(path, ext), true
	default:
		return "", false
	}
}

// RecordingDirectory 为同一次字幕清理提供目录快照和该目录的文件名匹配规则。
type RecordingDirectory struct {
	Entries    []os.DirEntry
	ignoreCase bool
}

// ReadRecordingDirectory 用现有字幕的另一种后缀大小写探测目录，不创建临时文件。
// 同一系统可能挂载不同的卷，不能按操作系统统一判断。
func ReadRecordingDirectory(dir string) (RecordingDirectory, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return RecordingDirectory{}, err
	}
	d := RecordingDirectory{Entries: entries}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(name), ".ass") {
			continue
		}
		base := RecordingBase(name)
		alternate := base + ".ass"
		if alternate == name {
			alternate = base + ".ASS"
		}
		_, err := os.Lstat(filepath.Join(dir, alternate))
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return RecordingDirectory{}, err
		}
		// 两种写法都出现在目录列表时，它们是不同的目录项。
		d.ignoreCase = !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == alternate })
		break
	}
	return d, nil
}

// Key 只用于匹配。打开和删除文件始终使用原始路径。
func (d RecordingDirectory) Key(name string) string {
	if d.ignoreCase {
		return strings.ToLower(name)
	}
	return name
}

// VideoBases 从已读取的目录中收集可关联弹幕的视频基名。
func (d RecordingDirectory) VideoBases() map[string]bool {
	bases := make(map[string]bool)
	for _, entry := range d.Entries {
		if base, ok := RecordingVideoBase(entry.Name()); ok && !entry.IsDir() {
			bases[d.Key(base)] = true
		}
	}
	return bases
}

// ValidateOutputFilePath 在 Windows 上检查输出文件路径是否能被资源管理器等
// 仍受传统 MAX_PATH 限制的程序可靠处理。其他平台不施加 Windows 路径限制。
func ValidateOutputFilePath(filePath string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	return validateWindowsCompatibleFilePath(filePath)
}

func validateWindowsCompatibleFilePath(filePath string) error {
	if filepath.IsAbs(filePath) {
		return validateWindowsCompatibleAbsoluteFilePath(filePath)
	}
	absolutePath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("无法解析输出文件绝对路径: %w", err)
	}
	return validateWindowsCompatibleAbsoluteFilePath(absolutePath)
}

func validateWindowsCompatibleAbsoluteFilePath(filePath string) error {
	cleanPath := filepath.Clean(filePath)

	for _, component := range strings.FieldsFunc(cleanPath, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if length := windowsUTF16Length(component); length > windowsMaxComponentLength {
			return fmt.Errorf(
				"输出路径中的单个名称过长（%d 个字符，Windows 兼容上限为 %d），请缩短输出模板",
				length,
				windowsMaxComponentLength,
			)
		}
	}

	if length := windowsUTF16Length(cleanPath); length > windowsMaxFilePathLength {
		return fmt.Errorf(
			"输出文件完整路径过长（%d 个字符，Windows 兼容上限为 %d），请缩短输出目录或输出模板",
			length,
			windowsMaxFilePathLength,
		)
	}

	directoryPath := filepath.Dir(cleanPath)
	if length := windowsUTF16Length(directoryPath); length > windowsMaxDirPathLength {
		return fmt.Errorf(
			"输出文件夹路径过长（%d 个字符，Windows 兼容上限为 %d），请缩短输出目录或输出模板",
			length,
			windowsMaxDirPathLength,
		)
	}

	return nil
}

func windowsUTF16Length(value string) int {
	length := 0
	for _, r := range value {
		length += windowsUTF16RuneLength(r)
	}
	return length
}

func windowsUTF16RuneLength(r rune) int {
	runeLength := utf16.RuneLen(r)
	if runeLength < 1 {
		// 非法代理项不能让总长度倒退；按一个 UTF-16 码元保守计数。
		return 1
	}
	return runeLength
}
