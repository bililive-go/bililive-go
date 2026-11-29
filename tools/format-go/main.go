package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// 单批传给 gofmt 的最大文件数量，降低进程创建开销。
	defaultMaxBatchArgs = 200
	// 单批参数总字节上限（16 KiB），避免在 Windows 等平台上触发命令行长度限制。
	defaultMaxBatchBytes = 16 * 1024
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("format-go", flag.ContinueOnError)
	fs.SetOutput(stderr)
	write := fs.Bool("write", false, "直接写入 gofmt 格式化结果")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "不支持额外参数：%s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	files, err := goFiles(".")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	unformatted, err := runGofmt(".", files, *write)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if len(unformatted) == 0 {
		return 0
	}

	fmt.Fprintln(stderr, "以下 Go 文件不符合 gofmt：")
	for _, file := range unformatted {
		fmt.Fprintln(stderr, file)
	}
	fmt.Fprintln(stderr, "请运行 make format 修复格式问题。")
	return 1
}

// goFiles 通过 git ls-files 列出仓库中所有受追踪及未被忽略的普通 Go 源文件。
func goFiles(dir string) ([]string, error) {
	cmd := exec.Command(
		"git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go",
	)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("列出 Go 文件失败：%s（%w）", msg, err)
		}
		return nil, fmt.Errorf("列出 Go 文件失败：%w", err)
	}

	candidates := parseGitLSFiles(stdout.Bytes())
	return filterRegularFiles(dir, candidates)
}

// parseGitLSFiles 解析 git ls-files -z 的 NUL 分隔输出，去重并按字典序排序。
func parseGitLSFiles(output []byte) []string {
	parts := bytes.Split(bytes.TrimSuffix(output, []byte{0}), []byte{0})
	seen := make(map[string]struct{}, len(parts))
	files := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		path := string(part)
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		files = append(files, path)
	}
	sort.Strings(files)
	return files
}

// filterRegularFiles 过滤掉工作区已删除的文件以及目录/符号链接等非普通文件。
func filterRegularFiles(dir string, files []string) ([]string, error) {
	filtered := make([]string, 0, len(files))
	for _, file := range files {
		fullPath := file
		if dir != "" && dir != "." {
			fullPath = filepath.Join(dir, filepath.FromSlash(file))
		}
		info, err := os.Lstat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("检查文件 %s 失败：%w", file, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		filtered = append(filtered, file)
	}
	return filtered, nil
}

// chunkFiles 按最大文件数和最大参数字节数将文件列表分批，确保跨平台安全调用。
func chunkFiles(files []string, maxArgs, maxBytes int) [][]string {
	if len(files) == 0 {
		return nil
	}
	if maxArgs <= 0 {
		maxArgs = defaultMaxBatchArgs
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBatchBytes
	}

	var batches [][]string
	var current []string
	currentBytes := 0

	for _, file := range files {
		// 每个参数预留 1 字节分隔符开销
		argSize := len(file) + 1
		if len(current) > 0 && (len(current) >= maxArgs || currentBytes+argSize > maxBytes) {
			batches = append(batches, current)
			current = nil
			currentBytes = 0
		}
		current = append(current, file)
		currentBytes += argSize
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches
}

// runGofmt 分批执行 gofmt；检查模式下返回所有未格式化的文件列表。
func runGofmt(dir string, files []string, write bool) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}

	flagArg := "-l"
	if write {
		flagArg = "-w"
	}

	var unformatted []string
	for _, batch := range chunkFiles(files, defaultMaxBatchArgs, defaultMaxBatchBytes) {
		args := make([]string, 0, len(batch)+2)
		args = append(args, flagArg, "--")
		args = append(args, batch...)

		cmd := exec.Command("gofmt", args...)
		cmd.Dir = dir
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			if msg != "" {
				return nil, fmt.Errorf("gofmt 执行失败：%s", msg)
			}
			return nil, fmt.Errorf("gofmt 执行失败：%w", err)
		}

		if !write {
			unformatted = append(unformatted, parseGofmtList(stdout.Bytes())...)
		}
	}

	sort.Strings(unformatted)
	return unformatted, nil
}

// parseGofmtList 解析 gofmt -l 按行输出的文件列表，兼容 LF 与 CRLF。
func parseGofmtList(output []byte) []string {
	var files []string
	for _, raw := range bytes.Split(output, []byte{'\n'}) {
		line := strings.TrimRight(string(raw), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		files = append(files, line)
	}
	return files
}
