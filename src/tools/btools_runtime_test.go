package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	remotetools "github.com/kira1928/remotetools/pkg/tools"
)

func TestBToolsNodeVersion(t *testing.T) {
	for _, tt := range []struct {
		name, tool, pin, want string
		wantErr               bool
	}{
		{"旧版本一", "3.1.2-bgo.1", "", "v20.10.0", false},
		{"旧版本二", "3.1.2-bgo.2", "", "v20.10.0", false},
		{"4.1旧版", "4.1.0-bgo.1", "", "v22.23.4", false},
		{"4.1 旧版二", "4.1.0-bgo.2", "", "v22.23.4", false},
		{"4.1 旧版三", "4.1.0-bgo.3", "", "v22.23.4", false},
		{"4.1 旧版四", "4.1.0-bgo.4", "", "v22.23.4", false},
		{"新版本", "4.1.0-bgo.5", "", "v22.23.4", false},
		{"匹配固定版本", defaultBToolsVersion, "v22.23.4", "v22.23.4", false},
		{"拒绝旧运行时", defaultBToolsVersion, "v20.10.0", "", true},
		{"拒绝旧包配新运行时", "3.1.2-bgo.2", "v22.23.4", "", true},
		{"未知版本保持选择", "custom", "", "", false},
		{"开发版本保持选择", "dev", "v24.0.0", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := btoolsNodeVersion(tt.tool, tt.pin)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("运行时=%q, 错误=%v; 期望=%q, 错误=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// 节点缓存选择与精确版本选择必须分开，避免旧安装或较新缓存抢占匹配的 ABI。
type fakeBToolsNodeAPI struct {
	pinned, selected, selectedVersion string
	tool                              remotetools.Tool
	err                               error
	returnNil                         bool
}

type fakeBToolsRuntimeTool struct {
	remotetools.Tool
	version string
}

func (t *fakeBToolsRuntimeTool) GetVersion() string { return t.version }

func (a *fakeBToolsNodeAPI) GetTool(name string) (remotetools.Tool, error) {
	a.selected = name
	if a.returnNil || a.err != nil {
		return nil, a.err
	}
	if a.tool != nil {
		return a.tool, nil
	}
	return &fakeBToolsRuntimeTool{}, nil
}
func (a *fakeBToolsNodeAPI) GetToolWithVersion(name, version string) (remotetools.Tool, error) {
	a.selected, a.selectedVersion = name, version
	if a.returnNil || a.err != nil {
		return nil, a.err
	}
	return &fakeBToolsRuntimeTool{}, nil
}
func (a *fakeBToolsNodeAPI) GetToolGroupPinnedVersion(string) string { return a.pinned }

func TestGetBToolsNodeSelection(t *testing.T) {
	for _, tt := range []struct {
		tool, pin, expected string
		wantErr             bool
	}{
		{"4.1.0-bgo.1", "", "v22.23.4", false},
		{"4.1.0-bgo.2", "", "v22.23.4", false},
		{defaultBToolsVersion, "", "v22.23.4", false},
		{"3.1.2-bgo.2", "", "v20.10.0", false},
		{defaultBToolsVersion, "v20.10.0", "", true},
		{"3.1.2-bgo.2", "v22.23.4", "", true},
		{"dev", "", "", false},
	} {
		api := &fakeBToolsNodeAPI{pinned: tt.pin}
		_, err := getBToolsNode(api, tt.tool)
		if (err != nil) != tt.wantErr {
			t.Fatalf("%s: %v", tt.tool, err)
		}
		if tt.wantErr {
			if api.selected != "" {
				t.Fatal("固定版本冲突时不应选择其他 Node")
			}
		} else if api.selected != "node" || api.selectedVersion != tt.expected {
			t.Fatalf("%s 选择了 %s@%s，期望 node@%s", tt.tool, api.selected, api.selectedVersion, tt.expected)
		}
	}
}

func TestGetBToolsNodeRejectsDevelopmentOverride(t *testing.T) {
	previous := remotetools.GetDevToolOverride("node")
	remotetools.SetDevToolOverride("node", "/custom/node")
	t.Cleanup(func() {
		remotetools.ClearDevToolOverride("node")
		if previous != "" {
			remotetools.SetDevToolOverride("node", previous)
		}
	})
	api := &fakeBToolsNodeAPI{}
	if _, err := getBToolsNode(api, "4.1.0-bgo.1"); err == nil || api.selected != "" {
		t.Fatal("发布包不应静默忽略显式 Node 开发覆盖")
	}
	if _, err := getBToolsNode(api, "dev"); err != nil || api.selected != "node" {
		t.Fatalf("自定义工具应保留 Node 开发覆盖选择：%v", err)
	}
}

func TestBToolsReleaseConfiguration(t *testing.T) {
	data, err := os.ReadFile("remote-tools-config.json")
	if err != nil {
		t.Fatal(err)
	}
	type toolConfig struct {
		DownloadURL map[string]map[string]json.RawMessage `json:"downloadUrl"`
		PathToEntry json.RawMessage                       `json:"pathToEntry"`
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	config := make(map[string]map[string]toolConfig)
	for _, name := range []string{"node", "biliLive-tools"} {
		var versions map[string]toolConfig
		if err := json.Unmarshal(raw[name], &versions); err != nil {
			t.Fatal(err)
		}
		config[name] = versions
	}
	assets := map[string]map[string]string{
		"darwin":  {"amd64": "macos-x64", "arm64": "macos-arm64"},
		"linux":   {"amd64": "ubuntu-x64", "arm64": "ubuntu-arm64", "arm": "ubuntu-armv7"},
		"windows": {"amd64": "windows-x64"},
	}
	for _, version := range []string{"4.1.0-bgo.1", "4.1.0-bgo.2", "4.1.0-bgo.3", "4.1.0-bgo.4", defaultBToolsVersion} {
		btools := config["biliLive-tools"][version]
		if string(btools.PathToEntry) != `"index.cjs"` {
			t.Fatalf("%s 工具包入口应保持 index.cjs", version)
		}
		for platform, arches := range assets {
			for arch, asset := range arches {
				var urls []string
				if err := json.Unmarshal(btools.DownloadURL[platform][arch], &urls); err != nil {
					t.Fatal(err)
				}
				want := "https://github.com/kira1928/biliLive-tools/releases/download/" + version + "/bililive-cli-lib-" + asset + ".zip"
				if len(urls) != 2 || urls[0] != want || urls[1] != "https://bililive-go.com/remotetools/download?downloadurl="+want {
					t.Fatalf("%s %s/%s 下载地址不匹配：%v", version, platform, arch, urls)
				}
				for _, nodeVersion := range []string{"v20.10.0", "v22.23.4"} {
					var nodeURL string
					if err := json.Unmarshal(config["node"][nodeVersion].DownloadURL[platform][arch], &nodeURL); err != nil || !strings.Contains(nodeURL, nodeVersion) {
						t.Fatalf("%s/%s 缺少 Node %s：%v", platform, arch, nodeVersion, err)
					}
				}
			}
		}
	}
}

// 使用真实 remotetools 选择器，验证已安装的 Node20 不会抢占新版工具需要的 Node22。
func TestGetBToolsNodeWithInstalledNode20(t *testing.T) {
	api := remotetools.Get()
	previousRoot := remotetools.GetRootFolder()
	remotetools.SetRootFolder(t.TempDir())
	t.Cleanup(func() { remotetools.SetRootFolder(previousRoot) })
	data, err := os.ReadFile("remote-tools-config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.LoadConfigFromBytes(data); err != nil {
		t.Fatal(err)
	}
	oldNode, err := api.GetToolWithVersion("node", "v20.10.0")
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(oldNode.(*remotetools.DownloadedTool).GetWritableToolFolder(), api.GetConfig().ToolConfigs["node@v20.10.0"].PathToEntry.Primary())
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("测试用已安装工具"), 0o755); err != nil {
		t.Fatal(err)
	}
	selected, err := api.GetTool("node")
	if err != nil || selected.GetVersion() != "v20.10.0" {
		t.Fatalf("测试前置条件应选中已有 Node20：%v", err)
	}
	for _, version := range []string{defaultBToolsVersion, "4.1.0-bgo.4", "4.1.0-bgo.3", "4.1.0-bgo.2", "4.1.0-bgo.1", "3.1.2-bgo.2"} {
		node, err := getBToolsNode(api, version)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := btoolsNodeVersion(version, "")
		if node.GetVersion() != want {
			t.Fatalf("%s 应选择 %s，实际 %s", version, want, node.GetVersion())
		}
		if want == "v22.23.4" && node.DoesToolExist() {
			t.Fatal("新 Node 应进入下载分支，不应误用已安装 Node20")
		}
	}
}

func setupBToolsSelectionTest(t *testing.T) *remotetools.API {
	t.Helper()
	api := remotetools.Get()
	previousRoot := remotetools.GetRootFolder()
	previousReadOnly := remotetools.GetReadOnlyRootFolders()
	previousBToolsPin := api.GetToolGroupPinnedVersion("biliLive-tools")
	previousNodePin := api.GetToolGroupPinnedVersion("node")
	remotetools.SetRootFolder(t.TempDir())
	remotetools.SetReadOnlyRootFolders(nil)
	t.Cleanup(func() {
		_ = api.SetToolGroupPinnedVersion("biliLive-tools", previousBToolsPin)
		_ = api.SetToolGroupPinnedVersion("node", previousNodePin)
		remotetools.SetRootFolder(previousRoot)
		remotetools.SetReadOnlyRootFolders(previousReadOnly)
	})
	for _, name := range []string{"biliLive-tools", "node"} {
		if err := api.SetToolGroupPinnedVersion(name, ""); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile("remote-tools-config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.LoadConfigFromBytes(data); err != nil {
		t.Fatal(err)
	}
	return api
}

func installBToolsTestEntry(t *testing.T, api *remotetools.API, root, name, version string) {
	t.Helper()
	config := api.GetConfig().ToolConfigs[name+"@"+version]
	if config == nil {
		t.Fatalf("缺少测试配置 %s@%s", name, version)
	}
	entry := filepath.Join(root, runtime.GOOS, runtime.GOARCH, name, version, config.PathToEntry.Primary())
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("测试用已安装工具"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// 旧工具包与 Node20 都存在时，不能只验证 Node 配对而漏掉工具包本身的升级。
func TestBToolsUpgradeFromInstalledOldRelease(t *testing.T) {
	for _, tt := range []struct {
		name, oldVersion, pin, wantTool, wantNode string
		readOnly                                  bool
		nodePin                                   string
	}{
		{"旧版本一自动升级", "3.1.2-bgo.1", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"旧版本二自动升级", "3.1.2-bgo.2", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"4.1.0-bgo.1自动升级", "4.1.0-bgo.1", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"4.1.0-bgo.2自动升级", "4.1.0-bgo.2", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"4.1.0-bgo.3自动升级", "4.1.0-bgo.3", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"4.1.0-bgo.4自动升级", "4.1.0-bgo.4", "", defaultBToolsVersion, "v22.23.4", false, ""},
		{"容器只读4.1.0-bgo.4自动升级", "4.1.0-bgo.4", "", defaultBToolsVersion, "v22.23.4", true, ""},
		{"固定4.1.0-bgo.4允许回退", "4.1.0-bgo.4", "4.1.0-bgo.4", "4.1.0-bgo.4", "v22.23.4", false, ""},
		{"固定4.1.0-bgo.3允许回退", "4.1.0-bgo.3", "4.1.0-bgo.3", "4.1.0-bgo.3", "v22.23.4", false, ""},
		{"固定4.1.0-bgo.2允许回退", "4.1.0-bgo.2", "4.1.0-bgo.2", "4.1.0-bgo.2", "v22.23.4", false, ""},
		{"只读旧包自动升级", "3.1.2-bgo.2", "", defaultBToolsVersion, "v22.23.4", true, ""},
		{"固定旧版允许回退", "3.1.2-bgo.2", "3.1.2-bgo.2", "3.1.2-bgo.2", "v20.10.0", false, ""},
		{"固定4.1.0-bgo.1允许回退", "4.1.0-bgo.1", "4.1.0-bgo.1", "4.1.0-bgo.1", "v22.23.4", false, ""},
		{"固定新版忽略旧安装", "3.1.2-bgo.2", defaultBToolsVersion, defaultBToolsVersion, "v22.23.4", false, ""},
		{"不存在的固定版本保留原行为", "3.1.2-bgo.2", "missing-version", "3.1.2-bgo.2", "v20.10.0", false, ""},
		{"旧Node固定冲突应报错", "3.1.2-bgo.2", "", defaultBToolsVersion, "", false, "v20.10.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := setupBToolsSelectionTest(t)
			if api.GetConfig().ToolConfigs["biliLive-tools@"+tt.oldVersion] == nil {
				t.Skipf("当前平台 %s/%s 不提供旧版本 %s", runtime.GOOS, runtime.GOARCH, tt.oldVersion)
			}
			root := remotetools.GetRootFolder()
			if tt.readOnly {
				root = t.TempDir()
				remotetools.SetReadOnlyRootFolders([]string{root})
			}
			installBToolsTestEntry(t, api, root, "biliLive-tools", tt.oldVersion)
			installBToolsTestEntry(t, api, root, "node", "v20.10.0")
			// 先走真实默认选择器并填充缓存，复现升级前仍选择旧包的条件。
			old, err := api.GetTool("biliLive-tools")
			if err != nil || old.GetVersion() != tt.oldVersion {
				t.Fatalf("测试前置条件应选择已安装旧包：%v", err)
			}
			if err := api.SetToolGroupPinnedVersion("biliLive-tools", tt.pin); err != nil {
				t.Fatal(err)
			}
			if err := api.SetToolGroupPinnedVersion("node", tt.nodePin); err != nil {
				t.Fatal(err)
			}
			btools, err := getBTools(api)
			if err != nil || btools.GetVersion() != tt.wantTool {
				t.Fatalf("工具版本选择不符合预期 %s：%v，%v", tt.wantTool, btools, err)
			}
			node, err := getBToolsNode(api, btools.GetVersion())
			if tt.wantNode == "" {
				if err == nil || node != nil || api.GetToolGroupPinnedVersion("node") != tt.nodePin {
					t.Fatal("Node 固定版本冲突时应报错，不应静默改写设置")
				}
				return
			}
			if err != nil || node.GetVersion() != tt.wantNode {
				t.Fatalf("Node 版本选择不符合预期 %s：%v，%v", tt.wantNode, node, err)
			}
			if tt.wantTool == defaultBToolsVersion && (btools.DoesToolExist() || node.DoesToolExist()) {
				t.Fatal("新版工具包和 Node22 应进入下载分支，不能复用旧安装")
			}
			if !old.DoesToolExist() {
				t.Fatal("选择新版不应删除旧安装")
			}
			if api.GetToolGroupPinnedVersion("biliLive-tools") != tt.pin {
				t.Fatal("版本选择不应改写用户的固定版本设置")
			}
		})
	}
}

func TestBToolsSelectionPreservesCustomAndDevelopmentVersions(t *testing.T) {
	t.Run("自定义已安装包", func(t *testing.T) {
		api := setupBToolsSelectionTest(t)
		custom := *api.GetConfig().ToolConfigs["biliLive-tools@"+defaultBToolsVersion]
		custom.Version = "custom-bgo"
		api.AddToolConfig(&custom)
		installBToolsTestEntry(t, api, remotetools.GetRootFolder(), "biliLive-tools", custom.Version)
		btools, err := getBTools(api)
		if err != nil || btools.GetVersion() != custom.Version {
			t.Fatalf("不应覆盖自定义已安装包：%v，%v", btools, err)
		}
	})
	t.Run("开发覆盖", func(t *testing.T) {
		api := setupBToolsSelectionTest(t)
		previous := remotetools.GetDevToolOverride("biliLive-tools")
		entry := filepath.Join(t.TempDir(), "index.cjs")
		if err := os.WriteFile(entry, []byte("测试用开发入口"), 0o644); err != nil {
			t.Fatal(err)
		}
		remotetools.SetDevToolOverride("biliLive-tools", entry)
		t.Cleanup(func() {
			remotetools.ClearDevToolOverride("biliLive-tools")
			if previous != "" {
				remotetools.SetDevToolOverride("biliLive-tools", previous)
			}
		})
		btools, err := getBTools(api)
		if err != nil || btools.GetVersion() != "dev" || btools.GetToolPath() != entry {
			t.Fatalf("不应覆盖开发工具入口：%v，%v", btools, err)
		}
	})
	// 还原自定义配置，避免影响同一进程中的后续测试。
	api := remotetools.Get()
	data, err := os.ReadFile("remote-tools-config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.LoadConfigFromBytes(data); err != nil {
		t.Fatal(err)
	}
}

// 异常 API 返回值必须在选择器边界转成错误，不能传给调用方触发空指针。
func TestBToolsRuntimeRejectsNil(t *testing.T) {
	for _, version := range []string{defaultBToolsVersion, "custom"} {
		api := &fakeBToolsNodeAPI{returnNil: true}
		if tool, err := getBToolsNode(api, version); tool != nil || err == nil {
			t.Fatalf("%s: 空 Node 应返回错误，实际 %v, %v", version, tool, err)
		}
	}
	if tool, err := getBTools(&fakeBToolsNodeAPI{returnNil: true}); tool != nil || err == nil {
		t.Fatalf("空工具应返回错误，实际 %v, %v", tool, err)
	}
	for _, version := range []string{"3.1.2-bgo.1", "3.1.2-bgo.2", "4.1.0-bgo.1", "4.1.0-bgo.2", "4.1.0-bgo.3", "4.1.0-bgo.4"} {
		api := &nilUpgradeBToolsAPI{fakeBToolsNodeAPI: fakeBToolsNodeAPI{tool: &fakeBToolsRuntimeTool{version: version}}}
		if tool, err := getBTools(api); tool != nil || err == nil {
			t.Fatalf("%s: 空升级工具应返回错误，实际 %v, %v", version, tool, err)
		}
	}
}

type nilUpgradeBToolsAPI struct {
	fakeBToolsNodeAPI
	upgradeErr error
}

func (a *nilUpgradeBToolsAPI) GetToolWithVersion(string, string) (remotetools.Tool, error) {
	return nil, a.upgradeErr
}

func TestBToolsRuntimePreservesAPIErrors(t *testing.T) {
	want := errors.New("测试 API 错误")
	api := &nilUpgradeBToolsAPI{fakeBToolsNodeAPI: fakeBToolsNodeAPI{tool: &fakeBToolsRuntimeTool{version: "3.1.2-bgo.2"}}, upgradeErr: want}
	if tool, err := getBTools(api); tool != nil || !errors.Is(err, want) {
		t.Fatalf("升级应保留 API 错误，实际 %v, %v", tool, err)
	}
	for _, version := range []string{"4.1.0-bgo.1", "custom"} {
		if tool, err := getBToolsNode(&fakeBToolsNodeAPI{err: want}, version); tool != nil || !errors.Is(err, want) {
			t.Fatalf("Node 应保留 API 错误，实际 %v, %v", tool, err)
		}
	}
	if tool, err := getBTools(&fakeBToolsNodeAPI{err: want}); tool != nil || !errors.Is(err, want) {
		t.Fatalf("工具应保留 API 错误，实际 %v, %v", tool, err)
	}
}
