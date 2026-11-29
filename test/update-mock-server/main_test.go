package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseConfigPrecedence(t *testing.T) {
	repoRoot := t.TempDir()
	envFile := filepath.Join(repoRoot, "mock.env")
	err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"BGO_UPDATE_BIND_HOST=127.0.0.2",
		"BGO_UPDATE_PORT=9001",
		"BGO_UPDATE_PUBLIC_HOST=file.example",
		"BGO_UPDATE_VERSION=1.0.0-file",
		"BGO_UPDATE_PACKAGE=dist/file.tar.gz",
		"BGO_UPDATE_PRERELEASE=true",
		"BGO_UPDATE_ALWAYS_UPDATE=true",
	}, "\n")), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("BGO_UPDATE_PORT", "9002")
	t.Setenv("BGO_UPDATE_VERSION", "2.0.0-env")
	cfg, err := parseConfig([]string{
		"-env-file", envFile,
		"-port", "9003",
		"-version", "3.0.0-cli",
	}, repoRoot)
	if err != nil {
		t.Fatalf("解析配置失败: %v", err)
	}

	if cfg.Host != "127.0.0.2" {
		t.Fatalf("变量文件中的 host 未生效: %q", cfg.Host)
	}
	if cfg.Port != 9003 || cfg.Version != "3.0.0-cli" {
		t.Fatalf("命令行未覆盖环境配置: port=%d version=%q", cfg.Port, cfg.Version)
	}
	if cfg.PublicHost != "file.example" || cfg.PackageFile != "dist/file.tar.gz" {
		t.Fatalf("变量文件配置不完整: publicHost=%q package=%q", cfg.PublicHost, cfg.PackageFile)
	}
	if !cfg.Prerelease || !cfg.AlwaysUpdate {
		t.Fatalf("布尔配置未正确解析: prerelease=%v alwaysUpdate=%v", cfg.Prerelease, cfg.AlwaysUpdate)
	}
}

func TestParseConfigRejectsInvalidEnvironmentPort(t *testing.T) {
	repoRoot := t.TempDir()
	t.Setenv("BGO_UPDATE_PORT", "not-a-port")
	_, err := parseConfig(nil, repoRoot)
	if err == nil || !strings.Contains(err.Error(), "BGO_UPDATE_PORT") {
		t.Fatalf("无效环境端口应返回清晰错误，实际为 %v", err)
	}
}

func TestParseConfigCLIOverridesInvalidEnvAndFileValues(t *testing.T) {
	repoRoot := t.TempDir()
	envFile := filepath.Join(repoRoot, "invalid.env")
	err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"BGO_UPDATE_PORT=bad-file-port",
		"BGO_UPDATE_PRERELEASE=bad-file-bool",
		"BGO_UPDATE_ALWAYS_UPDATE=bad-file-bool",
	}, "\n")), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("BGO_UPDATE_PORT", "bad-env-port")
	t.Setenv("BGO_UPDATE_PRERELEASE", "bad-env-bool")
	t.Setenv("BGO_UPDATE_ALWAYS_UPDATE", "bad-env-bool")

	cfg, err := parseConfig([]string{
		"-env-file", envFile,
		"-port", "9090",
		"-prerelease=true",
		"-always-update=false",
	}, repoRoot)
	if err != nil {
		t.Fatalf("命令行覆盖无效环境变量与变量文件值时不应失败: %v", err)
	}
	if cfg.Port != 9090 || !cfg.Prerelease || cfg.AlwaysUpdate {
		t.Fatalf("命令行覆盖结果不符合预期: %+v", cfg)
	}

	// 环境变量有效时，也应能覆盖变量文件中的无效端口和布尔值。
	t.Setenv("BGO_UPDATE_PORT", "9091")
	t.Setenv("BGO_UPDATE_PRERELEASE", "false")
	t.Setenv("BGO_UPDATE_ALWAYS_UPDATE", "true")
	cfg, err = parseConfig([]string{"-env-file", envFile}, repoRoot)
	if err != nil {
		t.Fatalf("环境变量覆盖变量文件无效值时不应失败: %v", err)
	}
	if cfg.Port != 9091 || cfg.Prerelease || !cfg.AlwaysUpdate {
		t.Fatalf("环境变量覆盖结果不符合预期: %+v", cfg)
	}

	// 仅覆盖端口时，未被命令行覆盖的无效环境变量布尔值仍应报错。
	t.Setenv("BGO_UPDATE_PRERELEASE", "still-invalid")
	if _, err := parseConfig([]string{"-env-file", envFile, "-port", "9092"}, repoRoot); err == nil || !strings.Contains(err.Error(), "BGO_UPDATE_PRERELEASE") {
		t.Fatalf("未覆盖的无效布尔配置应返回错误，实际为 %v", err)
	}
}

func TestParseConfigSourceAndPackagePrecedence(t *testing.T) {
	repoRoot := t.TempDir()
	envFile := filepath.Join(repoRoot, "pkg.env")
	if err := os.WriteFile(envFile, []byte("BGO_UPDATE_PACKAGE=dist/file.tar.gz\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 命令行 -source 应覆盖变量文件中的 BGO_UPDATE_PACKAGE，而不是报互斥冲突。
	cfg, err := parseConfig([]string{"-env-file", envFile, "-source", "bin/bililive-dev"}, repoRoot)
	if err != nil {
		t.Fatalf("命令行 -source 覆盖变量文件 package 时不应报错: %v", err)
	}
	if cfg.SourceFile != "bin/bililive-dev" || cfg.PackageFile != "" {
		t.Fatalf("命令行 -source 覆盖结果错误: source=%q package=%q", cfg.SourceFile, cfg.PackageFile)
	}

	// 环境变量 BGO_UPDATE_SOURCE 应覆盖变量文件中的 BGO_UPDATE_PACKAGE。
	t.Setenv("BGO_UPDATE_SOURCE", "bin/env-dev")
	cfg, err = parseConfig([]string{"-env-file", envFile}, repoRoot)
	if err != nil {
		t.Fatalf("环境变量 BGO_UPDATE_SOURCE 覆盖变量文件 package 时不应报错: %v", err)
	}
	if cfg.SourceFile != "bin/env-dev" || cfg.PackageFile != "" {
		t.Fatalf("环境变量覆盖结果错误: source=%q package=%q", cfg.SourceFile, cfg.PackageFile)
	}

	// 命令行 -package 应覆盖环境变量中的 BGO_UPDATE_SOURCE。
	cfg, err = parseConfig([]string{"-env-file", envFile, "-package", "dist/cli.zip"}, repoRoot)
	if err != nil {
		t.Fatalf("命令行 -package 覆盖环境变量 source 时不应报错: %v", err)
	}
	if cfg.SourceFile != "" || cfg.PackageFile != "dist/cli.zip" {
		t.Fatalf("命令行 -package 覆盖结果错误: source=%q package=%q", cfg.SourceFile, cfg.PackageFile)
	}

	// 同一层级（命令行）同时指定 -source 与 -package 应报错。
	if _, err := parseConfig([]string{"-env-file", envFile, "-source", "bin/a", "-package", "dist/b.zip"}, repoRoot); err == nil || !strings.Contains(err.Error(), "不能同时设置") {
		t.Fatalf("命令行同时设置 source 与 package 应报错，实际为 %v", err)
	}

	// 同一层级（环境变量）同时指定 BGO_UPDATE_SOURCE 与 BGO_UPDATE_PACKAGE 且命令行未覆盖时应报错。
	t.Setenv("BGO_UPDATE_PACKAGE", "dist/env.zip")
	if _, err := parseConfig([]string{"-env-file", envFile}, repoRoot); err == nil || !strings.Contains(err.Error(), "不能同时设置") {
		t.Fatalf("环境变量同时设置 source 与 package 应报错，实际为 %v", err)
	}

	// 命令行显式传入 -package="" 时应清空变量文件/环境变量中的 package，且保留未冲突的来源语义。
	t.Setenv("BGO_UPDATE_SOURCE", "")
	t.Setenv("BGO_UPDATE_PACKAGE", "dist/env.zip")
	cfg, err = parseConfig([]string{"-env-file", envFile, "-package="}, repoRoot)
	if err != nil {
		t.Fatalf("命令行显式清空 package 不应报错: %v", err)
	}
	if cfg.SourceFile != "" || cfg.PackageFile != "" {
		t.Fatalf("显式清空 package 后应回退默认自动打包，实际: source=%q package=%q", cfg.SourceFile, cfg.PackageFile)
	}

	// 同一层级（变量文件）同时设置两者且无更高优先级覆盖时应报错。
	bothFile := filepath.Join(repoRoot, "both.env")
	if err := os.WriteFile(bothFile, []byte("BGO_UPDATE_SOURCE=bin/a\nBGO_UPDATE_PACKAGE=dist/b.zip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BGO_UPDATE_PACKAGE", "")
	if _, err := parseConfig([]string{"-env-file", bothFile}, repoRoot); err != nil {
		t.Fatalf("环境变量将两者显式置空时应覆盖变量文件冲突，实际为 %v", err)
	}
	// 使用无环境变量干扰的子测试验证变量文件同层冲突。
	t.Run("变量文件同层冲突", func(t *testing.T) {
		os.Unsetenv("BGO_UPDATE_SOURCE")
		os.Unsetenv("BGO_UPDATE_PACKAGE")
		if _, err := parseConfig([]string{"-env-file", bothFile}, repoRoot); err == nil || !strings.Contains(err.Error(), "不能同时设置") {
			t.Fatalf("变量文件同时设置 source 与 package 应报错，实际为 %v", err)
		}
	})
}

func TestPrepareExistingPackageUsesRepoRelativePath(t *testing.T) {
	repoRoot := t.TempDir()
	relativePath := filepath.Join("dist", "升级包 #1?.tar.gz")
	absolutePath := filepath.Join(repoRoot, relativePath)
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("0123456789")
	if err := os.WriteFile(absolutePath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	packageInfo, cleanup, err := prepareUpdatePackage(serverConfig{PackageFile: relativePath}, repoRoot)
	if err != nil {
		t.Fatalf("准备已有升级包失败: %v", err)
	}
	defer cleanup()

	expectedHash := sha256.Sum256(content)
	if packageInfo.Path != absolutePath {
		t.Fatalf("升级包路径未相对仓库根目录解析: %q", packageInfo.Path)
	}
	if packageInfo.Filename != filepath.Base(relativePath) || packageInfo.Size != int64(len(content)) {
		t.Fatalf("升级包元信息错误: %+v", packageInfo)
	}
	if packageInfo.SHA256 != hex.EncodeToString(expectedHash[:]) {
		t.Fatalf("SHA256 错误: %s", packageInfo.SHA256)
	}
}

func TestMockServerSupportsIPv6URLSpecialFilenameHeadAndRange(t *testing.T) {
	tempDir := t.TempDir()
	filename := "升级包 #1?.tar.gz"
	packagePath := filepath.Join(tempDir, filename)
	content := []byte("0123456789")
	if err := os.WriteFile(packagePath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	mock := &mockServer{
		config: serverConfig{
			PublicHost:   "2001:db8::1",
			Version:      "1.2.3-local",
			Changelog:    "测试",
			Prerelease:   true,
			AlwaysUpdate: true,
		},
		packageInfo: updatePackage{
			Path:     packagePath,
			Filename: filename,
			SHA256:   strings.Repeat("a", 64),
			Size:     int64(len(content)),
		},
		publicPort: 8099,
	}
	server := httptest.NewServer(mock.routes())
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/versions?current=1.2.3-local&prerelease=true")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var versionResponse VersionResponse
	if err := json.NewDecoder(resp.Body).Decode(&versionResponse); err != nil {
		t.Fatal(err)
	}
	expectedURL := "http://[2001:db8::1]:8099/download/" + url.PathEscape(filename)
	if len(versionResponse.Download.URLs) != 1 || versionResponse.Download.URLs[0] != expectedURL {
		t.Fatalf("下载 URL 未正确处理 IPv6 或特殊文件名: %#v", versionResponse.Download.URLs)
	}
	if !versionResponse.UpdateAvailable || !versionResponse.Prerelease {
		t.Fatalf("版本响应标志错误: %+v", versionResponse)
	}

	downloadURL := server.URL + "/download/" + url.PathEscape(filename)
	req, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-999")
	downloadResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer downloadResp.Body.Close()
	downloaded, err := io.ReadAll(downloadResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if downloadResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("超出末尾的有效 Range 应返回 206，实际为 %d", downloadResp.StatusCode)
	}
	if contentType := downloadResp.Header.Get("Content-Type"); contentType != "application/gzip" {
		t.Fatalf("tar.gz 应使用 application/gzip，实际为 %q", contentType)
	}
	if got := downloadResp.Header.Get("Content-Range"); got != "bytes 0-9/10" {
		t.Fatalf("Content-Range 错误: %q", got)
	}
	if string(downloaded) != string(content) {
		t.Fatalf("Range 下载内容错误: %q", downloaded)
	}

	headReq, err := http.NewRequest(http.MethodHead, server.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	headResp, err := http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	defer headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD / 应与 GET / 一致，实际为 %d", headResp.StatusCode)
	}
	body, err := io.ReadAll(headResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 {
		t.Fatalf("HEAD 响应不应包含 body: %q", body)
	}

	zipFilename := "bililive-linux-amd64.zip"
	zipPath := filepath.Join(tempDir, zipFilename)
	if err := os.WriteFile(zipPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	mock.packageInfo.Path = zipPath
	mock.packageInfo.Filename = zipFilename
	zipResp, err := http.Get(server.URL + "/download/" + zipFilename)
	if err != nil {
		t.Fatal(err)
	}
	defer zipResp.Body.Close()
	if contentType := zipResp.Header.Get("Content-Type"); contentType != "application/zip" {
		t.Fatalf("zip 应使用 application/zip，实际为 %q", contentType)
	}
}

func TestPrepareSourceCreatesZip(t *testing.T) {
	repoRoot := t.TempDir()
	sourcePath := filepath.Join(repoRoot, "bin", "bililive-dev")
	if err := os.MkdirAll(filepath.Dir(sourcePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourcePath, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	packageInfo, cleanup, err := prepareUpdatePackage(serverConfig{SourceFile: sourcePath}, repoRoot)
	if err != nil {
		t.Fatalf("自动打包失败: %v", err)
	}
	defer cleanup()
	if filepath.Ext(packageInfo.Path) != ".zip" || packageInfo.Size == 0 {
		t.Fatalf("自动打包结果错误: %+v", packageInfo)
	}

	reader, err := zip.OpenReader(packageInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(reader.File) != 1 {
		t.Fatalf("zip 内文件数错误: %d", len(reader.File))
	}
	expectedName := "bililive-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		expectedName += ".exe"
	}
	if reader.File[0].Name != expectedName {
		t.Fatalf("zip 内二进制文件名错误: %q", reader.File[0].Name)
	}
}

func TestLoopbackHostDetection(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "::1", "[::1]"} {
		if !isLoopbackHost(host) {
			t.Fatalf("应识别为环回地址: %s", host)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.0.2.10", "dev.example"} {
		if isLoopbackHost(host) {
			t.Fatalf("不应识别为环回地址: %s", host)
		}
	}
}

func TestHandleVersionsPrereleaseGate(t *testing.T) {
	tests := []struct {
		name            string
		prerelease      bool
		alwaysUpdate    bool
		query           string
		wantUpdateAvail bool
	}{
		{
			name:            "预发布版本_客户端未传prerelease参数应拦截",
			prerelease:      true,
			alwaysUpdate:    false,
			query:           "current=0.8.0",
			wantUpdateAvail: false,
		},
		{
			name:            "预发布版本_客户端显式关闭prerelease应拦截",
			prerelease:      true,
			alwaysUpdate:    false,
			query:           "current=0.8.0&prerelease=false",
			wantUpdateAvail: false,
		},
		{
			name:            "预发布版本_开启alwaysUpdate但客户端未允许预发布仍应拦截",
			prerelease:      true,
			alwaysUpdate:    true,
			query:           "current=99.0.0-rc.1&prerelease=false",
			wantUpdateAvail: false,
		},
		{
			name:            "预发布版本_客户端开启prerelease且版本不同应允许",
			prerelease:      true,
			alwaysUpdate:    false,
			query:           "current=0.8.0&prerelease=true",
			wantUpdateAvail: true,
		},
		{
			name:            "预发布版本_客户端开启prerelease但版本相同应返回无更新",
			prerelease:      true,
			alwaysUpdate:    false,
			query:           "current=99.0.0-rc.1&prerelease=true",
			wantUpdateAvail: false,
		},
		{
			name:            "预发布版本_开启alwaysUpdate且客户端允许预发布应返回有更新",
			prerelease:      true,
			alwaysUpdate:    true,
			query:           "current=99.0.0-rc.1&prerelease=true",
			wantUpdateAvail: true,
		},
		{
			name:            "稳定版本_客户端关闭prerelease仍应正常提示更新",
			prerelease:      false,
			alwaysUpdate:    false,
			query:           "current=0.8.0&prerelease=false",
			wantUpdateAvail: true,
		},
		{
			name:            "预发布版本_非法的prerelease参数值应按false处理",
			prerelease:      true,
			alwaysUpdate:    true,
			query:           "current=0.8.0&prerelease=invalid",
			wantUpdateAvail: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockServer{
				config: serverConfig{
					PublicHost:   "localhost",
					Version:      "99.0.0-rc.1",
					Changelog:    "测试预发布门控",
					Prerelease:   tt.prerelease,
					AlwaysUpdate: tt.alwaysUpdate,
				},
				packageInfo: updatePackage{
					Filename: "bililive-linux-amd64.tar.gz",
					SHA256:   "shortsha", // 同时验证短 SHA256 在日志输出时不会 panic
					Size:     10,
				},
				publicPort: 8888,
			}
			req := httptest.NewRequest(http.MethodGet, "/api/versions?"+tt.query, nil)
			rec := httptest.NewRecorder()
			mock.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d", rec.Code)
			}
			var got VersionResponse
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("解码 JSON 失败: %v", err)
			}
			if got.UpdateAvailable != tt.wantUpdateAvail {
				t.Fatalf("UpdateAvailable = %v，期望 %v（响应: %+v）", got.UpdateAvailable, tt.wantUpdateAvail, got)
			}
		})
	}
}

func TestDownloadContentTypeDeterministic(t *testing.T) {
	tempDir := t.TempDir()
	// 故意写入纯文本内容，验证不会因缺少宿主机 /etc/mime.types 而退化为 text/plain 嗅探。
	content := []byte("plain text payload 0123456789")

	cases := []struct {
		filename string
		wantType string
	}{
		{filename: "bililive-linux-amd64.tar.gz", wantType: "application/gzip"},
		{filename: "bililive-linux-amd64.tgz", wantType: "application/gzip"},
		{filename: "bililive-linux-amd64.gz", wantType: "application/gzip"},
		{filename: "bililive-windows-amd64.zip", wantType: "application/zip"},
		{filename: "BILILIVE-WINDOWS-AMD64.ZIP", wantType: "application/zip"},
		{filename: "bililive-linux-amd64.bin", wantType: "application/octet-stream"},
		{filename: "bililive-no-ext", wantType: "application/octet-stream"},
	}

	for _, tc := range cases {
		t.Run(tc.filename, func(t *testing.T) {
			pkgPath := filepath.Join(tempDir, tc.filename)
			if err := os.WriteFile(pkgPath, content, 0o600); err != nil {
				t.Fatal(err)
			}
			mock := &mockServer{
				config: serverConfig{PublicHost: "localhost", Version: "99.0.0"},
				packageInfo: updatePackage{
					Path:     pkgPath,
					Filename: tc.filename,
					SHA256:   strings.Repeat("b", 64),
					Size:     int64(len(content)),
				},
				publicPort: 8888,
			}
			req := httptest.NewRequest(http.MethodGet, "/download/"+url.PathEscape(tc.filename), nil)
			rec := httptest.NewRecorder()
			mock.routes().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantType {
				t.Fatalf("%s 的 Content-Type = %q，期望 %q", tc.filename, got, tc.wantType)
			}
		})
	}
}
