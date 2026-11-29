package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseGitLSFiles(t *testing.T) {
	input := []byte("b.go\x00a.go\x00\x00b.go\x00dir/c.go\x00")
	got := parseGitLSFiles(input)
	want := []string{"a.go", "b.go", "dir/c.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseGitLSFiles() = %v, want %v", got, want)
	}

	if gotEmpty := parseGitLSFiles(nil); len(gotEmpty) != 0 {
		t.Fatalf("parseGitLSFiles(nil) = %v, want empty", gotEmpty)
	}
}

func TestChunkFiles(t *testing.T) {
	if got := chunkFiles(nil, 2, 100); got != nil {
		t.Fatalf("chunkFiles(nil) = %v, want nil", got)
	}

	files := []string{"a.go", "b.go", "c.go", "long_filename.go", "d.go"}
	got := chunkFiles(files, 2, 12)
	want := [][]string{
		{"a.go", "b.go"},
		{"c.go"},
		{"long_filename.go"},
		{"d.go"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chunkFiles() = %v, want %v", got, want)
	}
}

func TestParseGofmtList(t *testing.T) {
	output := []byte("a.go\r\n\nsub/b.go\n  \r\n")
	got := parseGofmtList(output)
	want := []string{"a.go", "sub/b.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseGofmtList() = %v, want %v", got, want)
	}
}

func TestFilterRegularFiles(t *testing.T) {
	dir := t.TempDir()

	regular := filepath.Join(dir, "ok.go")
	if err := os.WriteFile(regular, []byte("package p\n"), 0o644); err != nil {
		t.Fatalf("write ok.go: %v", err)
	}

	dirAsGo := filepath.Join(dir, "dir.go")
	if err := os.Mkdir(dirAsGo, 0o755); err != nil {
		t.Fatalf("mkdir dir.go: %v", err)
	}

	got, err := filterRegularFiles(dir, []string{"missing.go", "dir.go", "ok.go"})
	if err != nil {
		t.Fatalf("filterRegularFiles() error = %v", err)
	}
	want := []string{"ok.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filterRegularFiles() = %v, want %v", got, want)
	}
}

func TestRunGofmtCheckWriteAndSyntaxError(t *testing.T) {
	dir := t.TempDir()

	// 空列表不应阻塞或报错
	got, err := runGofmt(dir, nil, false)
	if err != nil || len(got) != 0 {
		t.Fatalf("runGofmt(empty) = (%v, %v), want (empty, nil)", got, err)
	}

	goodFile := "good.go"
	badFile := "bad.go"
	if err := os.WriteFile(filepath.Join(dir, goodFile), []byte("package p\n\nfunc ok() {}\n"), 0o644); err != nil {
		t.Fatalf("write good.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, badFile), []byte("package p\nfunc   bad( ){\n}\n"), 0o644); err != nil {
		t.Fatalf("write bad.go: %v", err)
	}

	// 检查模式应仅检出 bad.go
	unformatted, err := runGofmt(dir, []string{goodFile, badFile}, false)
	if err != nil {
		t.Fatalf("runGofmt(check) error = %v", err)
	}
	if !reflect.DeepEqual(unformatted, []string{badFile}) {
		t.Fatalf("runGofmt(check) = %v, want [%s]", unformatted, badFile)
	}

	// 写入模式应修复 bad.go，且再次检查无未格式化文件
	if _, err := runGofmt(dir, []string{goodFile, badFile}, true); err != nil {
		t.Fatalf("runGofmt(write) error = %v", err)
	}
	unformatted, err = runGofmt(dir, []string{goodFile, badFile}, false)
	if err != nil {
		t.Fatalf("runGofmt(re-check) error = %v", err)
	}
	if len(unformatted) != 0 {
		t.Fatalf("runGofmt(re-check) = %v, want empty", unformatted)
	}

	// 语法错误文件应返回明确错误
	brokenFile := "broken.go"
	if err := os.WriteFile(filepath.Join(dir, brokenFile), []byte("package p\nfunc (\n"), 0o644); err != nil {
		t.Fatalf("write broken.go: %v", err)
	}
	if _, err := runGofmt(dir, []string{brokenFile}, false); err == nil || !strings.Contains(err.Error(), "gofmt 执行失败") {
		t.Fatalf("runGofmt(broken) error = %v, want gofmt 执行失败", err)
	}
}
