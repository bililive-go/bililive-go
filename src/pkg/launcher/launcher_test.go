package launcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestBinary 在指定路径创建一个模拟的可执行文件占位符
func writeTestBinary(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建模拟二进制目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte("fake-binary"), 0o755); err != nil {
		t.Fatalf("创建模拟二进制文件失败: %v", err)
	}
}

// writeLauncherState 在 appDataDir 下写入 launcher-state.json 并返回状态文件路径
func writeLauncherState(t *testing.T, appDataDir string, state *State) string {
	t.Helper()
	statePath := filepath.Join(appDataDir, "launcher-state.json")
	if err := state.Save(statePath); err != nil {
		t.Fatalf("写入测试状态文件失败: %v", err)
	}
	return statePath
}

func TestCheck_NoStateFile(t *testing.T) {
	appDataDir := t.TempDir()
	currentExe := filepath.Join(t.TempDir(), "bgo")
	writeTestBinary(t, currentExe)

	res, err := Check(appDataDir, "v0.8.0-rc.6", currentExe)
	if err != nil {
		t.Fatalf("无状态文件时不应返回错误: %v", err)
	}
	if res.ShouldBeLauncher {
		t.Fatalf("无状态文件时不应进入 launcher 模式")
	}
	if res.State != nil {
		t.Fatalf("无状态文件时 State 应为 nil，实际为: %+v", res.State)
	}
}

func TestCheck_InvalidStateJSON(t *testing.T) {
	appDataDir := t.TempDir()
	statePath := filepath.Join(appDataDir, "launcher-state.json")
	if err := os.WriteFile(statePath, []byte("{invalid-json"), 0o644); err != nil {
		t.Fatalf("写入损坏状态文件失败: %v", err)
	}

	res, err := Check(appDataDir, "v0.8.0", "/app/bgo")
	if err == nil {
		t.Fatalf("损坏的 JSON 状态文件应返回错误")
	}
	if res != nil {
		t.Fatalf("返回错误时 CheckResult 应为 nil，实际为: %+v", res)
	}
}

func TestCheck_PreferEntryBinary(t *testing.T) {
	appDataDir := t.TempDir()
	activeBin := filepath.Join(appDataDir, "versions", "v0.9.0", "bgo")
	currentExe := filepath.Join(t.TempDir(), "bgo")
	writeTestBinary(t, activeBin)
	writeTestBinary(t, currentExe)

	initial := &State{
		ActiveVersion:     "v0.9.0",
		ActiveBinaryPath:  activeBin,
		BackupVersion:     "v0.8.0",
		BackupBinaryPath:  "/backup/bgo",
		PreferEntryBinary: true,
		StartupTimeout:    90,
		MaxRetries:        5,
		FailureCount:      1,
		LastUpdateTime:    1700000000,
	}
	statePath := writeLauncherState(t, appDataDir, initial)

	res, err := Check(appDataDir, "v1.0.0", currentExe)
	if err != nil {
		t.Fatalf("PreferEntryBinary=true 时不应返回错误: %v", err)
	}
	if res.ShouldBeLauncher {
		t.Fatalf("PreferEntryBinary=true 时不应进入 launcher 模式")
	}

	got, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("重新加载状态失败: %v", err)
	}
	if got.ActiveVersion != initial.ActiveVersion || got.BackupVersion != initial.BackupVersion || !got.PreferEntryBinary {
		t.Fatalf("PreferEntryBinary=true 时不应覆盖状态文件: got=%+v, want=%+v", got, initial)
	}
}

func TestCheck_EmptyActiveFields(t *testing.T) {
	tests := []struct {
		name  string
		state *State
	}{
		{
			name: "ActiveVersion 为空",
			state: &State{
				ActiveVersion:    "",
				ActiveBinaryPath: "/some/path/bgo",
				StartupTimeout:   120,
				MaxRetries:       3,
			},
		},
		{
			name: "ActiveBinaryPath 为空",
			state: &State{
				ActiveVersion:    "v0.8.0",
				ActiveBinaryPath: "",
				StartupTimeout:   120,
				MaxRetries:       3,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDataDir := t.TempDir()
			writeLauncherState(t, appDataDir, tc.state)

			res, err := Check(appDataDir, "v0.9.0", "/app/bgo")
			if err != nil {
				t.Fatalf("空活动字段时不应返回错误: %v", err)
			}
			if res.ShouldBeLauncher {
				t.Fatalf("空活动字段时不应进入 launcher 模式")
			}
		})
	}
}

func TestCheck_NewerVersionTakesOver(t *testing.T) {
	tests := []struct {
		name           string
		activeVersion  string
		currentVersion string
	}{
		{
			name:           "主版本升级",
			activeVersion:  "v0.8.0",
			currentVersion: "v0.9.0",
		},
		{
			name:           "预发布版本号递增",
			activeVersion:  "v0.8.0-rc.5",
			currentVersion: "v0.8.0-rc.6",
		},
		{
			name:           "预发布多位数按数值比较",
			activeVersion:  "v0.8.0-rc.2",
			currentVersion: "v0.8.0-rc.10",
		},
		{
			name:           "正式版高于同版本预发布",
			activeVersion:  "v0.8.0-rc.6",
			currentVersion: "v0.8.0",
		},
		{
			name:           "无 v 前缀高于有 v 前缀旧版",
			activeVersion:  "v0.8.0",
			currentVersion: "0.8.1",
		},
		{
			name:           "含首尾空白的新版本",
			activeVersion:  "v0.8.0",
			currentVersion: " v0.8.1 ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDataDir := t.TempDir()
			oldActiveBin := filepath.Join(appDataDir, "versions", "old", "bgo")
			currentExe := filepath.Join(t.TempDir(), "bgo-new")
			writeTestBinary(t, oldActiveBin)
			writeTestBinary(t, currentExe)

			initial := &State{
				ActiveVersion:    tc.activeVersion,
				ActiveBinaryPath: oldActiveBin,
				BackupVersion:    "v0.7.0",
				BackupBinaryPath: currentExe,
				StartupTimeout:   95,
				MaxRetries:       4,
				FailureCount:     2,
				LastUpdateTime:   1700000000,
			}
			statePath := writeLauncherState(t, appDataDir, initial)
			before := time.Now().Unix()

			res, err := Check(appDataDir, tc.currentVersion, currentExe)
			if err != nil {
				t.Fatalf("高版本接管不应返回错误: %v", err)
			}
			if res.ShouldBeLauncher {
				t.Fatalf("高版本接管后不应进入 launcher 模式")
			}

			expectedVersion := strings.TrimSpace(tc.currentVersion)
			if res.State == nil || res.State.ActiveVersion != expectedVersion {
				t.Fatalf("返回状态中的 ActiveVersion 不正确: got=%+v, want=%q", res.State, expectedVersion)
			}
			if res.State.ActiveBinaryPath != currentExe {
				t.Fatalf("返回状态中的 ActiveBinaryPath 不正确: got=%q, want=%q", res.State.ActiveBinaryPath, currentExe)
			}
			if res.State.BackupVersion != "" || res.State.BackupBinaryPath != "" {
				t.Fatalf("高版本接管后应清空旧备份: BackupVersion=%q, BackupBinaryPath=%q",
					res.State.BackupVersion, res.State.BackupBinaryPath)
			}
			if res.State.FailureCount != 0 {
				t.Fatalf("高版本接管后应重置 FailureCount: got=%d", res.State.FailureCount)
			}

			persisted, err := LoadState(statePath)
			if err != nil {
				t.Fatalf("加载持久化状态失败: %v", err)
			}
			if persisted.ActiveVersion != expectedVersion ||
				persisted.ActiveBinaryPath != currentExe ||
				persisted.BackupVersion != "" ||
				persisted.BackupBinaryPath != "" ||
				persisted.FailureCount != 0 {
				t.Fatalf("磁盘状态与预期不一致: got=%+v", persisted)
			}
			if persisted.StartupTimeout != initial.StartupTimeout || persisted.MaxRetries != initial.MaxRetries {
				t.Fatalf("接管不应覆盖已有启动器参数: got=(%d,%d), want=(%d,%d)",
					persisted.StartupTimeout, persisted.MaxRetries, initial.StartupTimeout, initial.MaxRetries)
			}
			if persisted.LastUpdateTime < before {
				t.Fatalf("接管应更新 LastUpdateTime: got=%d, before=%d", persisted.LastUpdateTime, before)
			}
		})
	}
}

func TestCheck_EqualVersionDoesNotOverwriteState(t *testing.T) {
	tests := []struct {
		name           string
		activeVersion  string
		currentVersion string
	}{
		{
			name:           "版本号完全一致",
			activeVersion:  "v0.8.0",
			currentVersion: "v0.8.0",
		},
		{
			name:           "v 前缀不同但 semver 相等",
			activeVersion:  "v0.8.0",
			currentVersion: "0.8.0",
		},
		{
			name:           "预发布版本一致",
			activeVersion:  "v0.8.0-rc.6",
			currentVersion: "v0.8.0-rc.6",
		},
		{
			name:           "构建元数据不同但 semver 优先级相等",
			activeVersion:  "v0.8.0+build1",
			currentVersion: "v0.8.0+build2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDataDir := t.TempDir()
			activeBin := filepath.Join(appDataDir, "versions", "active", "bgo")
			backupBin := filepath.Join(appDataDir, "versions", "backup", "bgo")
			currentExe := filepath.Join(t.TempDir(), "bgo")
			writeTestBinary(t, activeBin)
			writeTestBinary(t, backupBin)
			writeTestBinary(t, currentExe)

			initial := &State{
				ActiveVersion:    tc.activeVersion,
				ActiveBinaryPath: activeBin,
				BackupVersion:    "v0.7.0",
				BackupBinaryPath: backupBin,
				StartupTimeout:   120,
				MaxRetries:       3,
				FailureCount:     1,
				LastUpdateTime:   1700000123,
			}
			statePath := writeLauncherState(t, appDataDir, initial)

			res, err := Check(appDataDir, tc.currentVersion, currentExe)
			if err != nil {
				t.Fatalf("相同版本不应返回错误: %v", err)
			}
			if res.ShouldBeLauncher {
				t.Fatalf("相同版本不应进入 launcher 模式")
			}

			persisted, err := LoadState(statePath)
			if err != nil {
				t.Fatalf("加载持久化状态失败: %v", err)
			}
			if persisted.ActiveVersion != initial.ActiveVersion ||
				persisted.ActiveBinaryPath != initial.ActiveBinaryPath ||
				persisted.BackupVersion != initial.BackupVersion ||
				persisted.BackupBinaryPath != initial.BackupBinaryPath ||
				persisted.FailureCount != initial.FailureCount ||
				persisted.LastUpdateTime != initial.LastUpdateTime {
				t.Fatalf("相同版本不应修改状态文件: got=%+v, want=%+v", persisted, initial)
			}
		})
	}
}

func TestCheck_OlderVersionEntersLauncherMode(t *testing.T) {
	tests := []struct {
		name           string
		activeVersion  string
		currentVersion string
		relativePath   bool
	}{
		{
			name:           "旧正式版启动新正式版",
			activeVersion:  "v0.8.0",
			currentVersion: "v0.7.0",
		},
		{
			name:           "预发布版启动同版本正式版",
			activeVersion:  "v0.8.0",
			currentVersion: "v0.8.0-rc.6",
		},
		{
			name:           "旧预发布版启动新预发布版",
			activeVersion:  "v0.8.0-rc.10",
			currentVersion: "v0.8.0-rc.2",
		},
		{
			name:           "相对路径目标二进制自动拼接 appDataPath",
			activeVersion:  "v0.8.0",
			currentVersion: "v0.7.0",
			relativePath:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDataDir := t.TempDir()
			relBin := filepath.Join("versions", tc.activeVersion, "bgo")
			absBin := filepath.Join(appDataDir, relBin)
			currentExe := filepath.Join(t.TempDir(), "bgo-old")
			writeTestBinary(t, absBin)
			writeTestBinary(t, currentExe)

			activePath := absBin
			if tc.relativePath {
				activePath = relBin
			}
			initial := &State{
				ActiveVersion:    tc.activeVersion,
				ActiveBinaryPath: activePath,
				BackupVersion:    tc.currentVersion,
				BackupBinaryPath: currentExe,
				StartupTimeout:   120,
				MaxRetries:       3,
				LastUpdateTime:   1700000456,
			}
			statePath := writeLauncherState(t, appDataDir, initial)

			res, err := Check(appDataDir, tc.currentVersion, currentExe)
			if err != nil {
				t.Fatalf("低版本检查不应返回错误: %v", err)
			}
			if !res.ShouldBeLauncher {
				t.Fatalf("低版本应进入 launcher 模式")
			}
			if res.TargetVersion != tc.activeVersion {
				t.Fatalf("TargetVersion 不匹配: got=%q, want=%q", res.TargetVersion, tc.activeVersion)
			}
			if res.TargetBinaryPath != absBin {
				t.Fatalf("TargetBinaryPath 不匹配: got=%q, want=%q", res.TargetBinaryPath, absBin)
			}

			persisted, err := LoadState(statePath)
			if err != nil {
				t.Fatalf("加载持久化状态失败: %v", err)
			}
			if persisted.ActiveVersion != initial.ActiveVersion ||
				persisted.BackupVersion != initial.BackupVersion ||
				persisted.LastUpdateTime != initial.LastUpdateTime {
				t.Fatalf("低版本进入 launcher 模式不应篡改状态文件: got=%+v, want=%+v", persisted, initial)
			}
		})
	}
}

func TestCheck_OlderVersionTargetMissingOrSameFile(t *testing.T) {
	t.Run("目标二进制不存在时正常启动", func(t *testing.T) {
		appDataDir := t.TempDir()
		currentExe := filepath.Join(t.TempDir(), "bgo")
		writeTestBinary(t, currentExe)

		writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.9.0",
			ActiveBinaryPath: filepath.Join(appDataDir, "versions", "missing", "bgo"),
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "v0.8.0", currentExe)
		if err != nil {
			t.Fatalf("目标不存在时不应返回错误: %v", err)
		}
		if res.ShouldBeLauncher {
			t.Fatalf("目标不存在时不应进入 launcher 模式")
		}
	})

	t.Run("目标二进制与当前进程为同一文件时正常启动", func(t *testing.T) {
		appDataDir := t.TempDir()
		currentExe := filepath.Join(t.TempDir(), "bgo")
		writeTestBinary(t, currentExe)

		writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.9.0",
			ActiveBinaryPath: currentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "v0.8.0", currentExe)
		if err != nil {
			t.Fatalf("同一文件时不应返回错误: %v", err)
		}
		if res.ShouldBeLauncher {
			t.Fatalf("同一文件时不应进入 launcher 模式")
		}
	})
}

func TestCheck_NonSemverAndDevFallback(t *testing.T) {
	tests := []struct {
		name           string
		activeVersion  string
		currentVersion string
		wantBeLauncher bool
	}{
		{
			name:           "双方同为 dev 正常启动",
			activeVersion:  "dev",
			currentVersion: "dev",
			wantBeLauncher: false,
		},
		{
			name:           "自定义非 semver 版本字符串相同正常启动",
			activeVersion:  "custom-build-2026",
			currentVersion: "custom-build-2026",
			wantBeLauncher: false,
		},
		{
			name:           "当前为 dev 而活动为正式 semver 时回退原有 launcher 逻辑",
			activeVersion:  "v0.8.0",
			currentVersion: "dev",
			wantBeLauncher: true,
		},
		{
			name:           "当前为正式 semver 而活动为非 semver 时不擅自覆盖状态",
			activeVersion:  "invalid-ver",
			currentVersion: "v0.9.0",
			wantBeLauncher: true,
		},
		{
			name:           "当前版本号为空字符串时不触发接管",
			activeVersion:  "v0.8.0",
			currentVersion: "",
			wantBeLauncher: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appDataDir := t.TempDir()
			activeBin := filepath.Join(appDataDir, "versions", "active", "bgo")
			currentExe := filepath.Join(t.TempDir(), "bgo")
			writeTestBinary(t, activeBin)
			writeTestBinary(t, currentExe)

			initial := &State{
				ActiveVersion:    tc.activeVersion,
				ActiveBinaryPath: activeBin,
				BackupVersion:    "v0.7.0",
				BackupBinaryPath: "/backup/bgo",
				StartupTimeout:   120,
				MaxRetries:       3,
				LastUpdateTime:   1700000789,
			}
			statePath := writeLauncherState(t, appDataDir, initial)

			res, err := Check(appDataDir, tc.currentVersion, currentExe)
			if err != nil {
				t.Fatalf("非 semver 兜底路径不应返回错误: %v", err)
			}
			if res.ShouldBeLauncher != tc.wantBeLauncher {
				t.Fatalf("ShouldBeLauncher 不匹配: got=%v, want=%v", res.ShouldBeLauncher, tc.wantBeLauncher)
			}

			persisted, err := LoadState(statePath)
			if err != nil {
				t.Fatalf("加载持久化状态失败: %v", err)
			}
			if persisted.ActiveVersion != initial.ActiveVersion ||
				persisted.BackupVersion != initial.BackupVersion ||
				persisted.LastUpdateTime != initial.LastUpdateTime {
				t.Fatalf("非 semver 兜底路径不应覆盖状态文件: got=%+v, want=%+v", persisted, initial)
			}
		})
	}
}

func TestCheck_SaveFailureReturnsErrorWithoutCorruptingState(t *testing.T) {
	appDataDir := t.TempDir()
	oldActiveBin := filepath.Join(t.TempDir(), "bgo-old")
	currentExe := filepath.Join(t.TempDir(), "bgo-new")
	writeTestBinary(t, oldActiveBin)
	writeTestBinary(t, currentExe)

	initial := &State{
		ActiveVersion:    "v0.8.0-rc.5",
		ActiveBinaryPath: oldActiveBin,
		BackupVersion:    "v0.7.0",
		BackupBinaryPath: currentExe,
		StartupTimeout:   120,
		MaxRetries:       3,
		FailureCount:     2,
		LastUpdateTime:   1700000999,
	}
	statePath := writeLauncherState(t, appDataDir, initial)

	// 将 appDataDir 设为只读，模拟只读挂载或权限不足导致 Save 失败
	if err := os.Chmod(appDataDir, 0o555); err != nil {
		t.Fatalf("设置只读目录失败: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(appDataDir, 0o755)
	})

	// 探测当前运行权限（例如 root 用户或特殊文件系统）是否仍可在 0555 目录创建文件
	if probe, probeErr := os.CreateTemp(appDataDir, ".perm-probe-*"); probeErr == nil {
		name := probe.Name()
		_ = probe.Close()
		_ = os.Remove(name)
		t.Skip("当前运行环境忽略 0555 目录只读权限（如 root），跳过只读目录权限测试")
	}

	res, err := Check(appDataDir, "v0.8.0-rc.6", currentExe)
	if err == nil {
		t.Fatalf("Save 失败时 Check 应返回错误而非静默吞错")
	}
	if res != nil {
		t.Fatalf("Check 返回错误时 CheckResult 应为 nil，实际为: %+v", res)
	}

	// 恢复目录权限并验证原状态文件完好无损、无临时文件残留
	if err := os.Chmod(appDataDir, 0o755); err != nil {
		t.Fatalf("恢复目录权限失败: %v", err)
	}
	persisted, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("Save 失败后原状态文件应保持可读: %v", err)
	}
	if persisted.ActiveVersion != initial.ActiveVersion ||
		persisted.ActiveBinaryPath != initial.ActiveBinaryPath ||
		persisted.BackupVersion != initial.BackupVersion ||
		persisted.BackupBinaryPath != initial.BackupBinaryPath ||
		persisted.FailureCount != initial.FailureCount ||
		persisted.LastUpdateTime != initial.LastUpdateTime {
		t.Fatalf("Save 失败后磁盘原状态被意外篡改: got=%+v, want=%+v", persisted, initial)
	}

	entries, err := os.ReadDir(appDataDir)
	if err != nil {
		t.Fatalf("读取目录项失败: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".launcher-state-") {
			t.Fatalf("Save 失败后不应残留临时文件: %s", entry.Name())
		}
	}
}

func TestStateSave_FailureCleansUpTempFile(t *testing.T) {
	parentDir := t.TempDir()
	// 将目标路径设为一个已存在的目录，在所有平台（含 root）下 os.Rename 都会稳定失败
	targetAsDir := filepath.Join(parentDir, "launcher-state.json")
	if err := os.Mkdir(targetAsDir, 0o755); err != nil {
		t.Fatalf("创建占位目录失败: %v", err)
	}

	state := DefaultState()
	state.ActiveVersion = "v0.9.0"
	if err := state.Save(targetAsDir); err == nil {
		t.Fatalf("目标路径为目录时 Save 应返回错误")
	}

	entries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatalf("读取目录项失败: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".launcher-state-") {
			t.Fatalf("Save 失败后不应残留临时文件: %s", entry.Name())
		}
	}
}

func TestCheck_ExplicitRollbackDoesNotTakeOver(t *testing.T) {
	t.Run("用户从当前高版本主动回滚时应进入 launcher 模式启动旧版并保留状态", func(t *testing.T) {
		appDataDir := t.TempDir()
		oldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		currentExe := filepath.Join(t.TempDir(), "bgo-v0.8.0")
		writeTestBinary(t, oldBin)
		writeTestBinary(t, currentExe)

		// 模拟 doRollback 交换 Active 与 Backup 后的状态：当前高版本位于 Backup 字段
		initial := &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: oldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: currentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
			LastUpdateTime:   1700001234,
		}
		statePath := writeLauncherState(t, appDataDir, initial)

		res, err := Check(appDataDir, "v0.8.0", currentExe)
		if err != nil {
			t.Fatalf("主动回滚场景不应返回错误: %v", err)
		}
		if !res.ShouldBeLauncher {
			t.Fatalf("主动回滚场景应进入 launcher 模式以启动旧版，不应被当前高版本重新接管")
		}
		if res.TargetVersion != "v0.7.0" || res.TargetBinaryPath != oldBin {
			t.Fatalf("回滚目标不匹配: version=%q, path=%q", res.TargetVersion, res.TargetBinaryPath)
		}

		persisted, err := LoadState(statePath)
		if err != nil {
			t.Fatalf("加载持久化状态失败: %v", err)
		}
		if persisted.ActiveVersion != initial.ActiveVersion ||
			persisted.ActiveBinaryPath != initial.ActiveBinaryPath ||
			persisted.BackupVersion != initial.BackupVersion ||
			persisted.BackupBinaryPath != initial.BackupBinaryPath ||
			persisted.LastUpdateTime != initial.LastUpdateTime {
			t.Fatalf("主动回滚场景不应覆盖状态文件: got=%+v, want=%+v", persisted, initial)
		}
	})

	t.Run("相对路径 BackupBinaryPath 与无 v 前缀版本号的主动回滚也能正确识别", func(t *testing.T) {
		appDataDir := t.TempDir()
		oldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		relCurrentExe := filepath.Join("versions", "v0.8.0", "bgo")
		absCurrentExe := filepath.Join(appDataDir, relCurrentExe)
		writeTestBinary(t, oldBin)
		writeTestBinary(t, absCurrentExe)

		writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: oldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: relCurrentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "0.8.0", absCurrentExe)
		if err != nil {
			t.Fatalf("主动回滚场景不应返回错误: %v", err)
		}
		if !res.ShouldBeLauncher {
			t.Fatalf("相对路径备份的主动回滚应进入 launcher 模式")
		}
	})

	t.Run("回滚后若用户将入口升级为更高版本则正常接管并清理备份", func(t *testing.T) {
		appDataDir := t.TempDir()
		oldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		currentExe := filepath.Join(t.TempDir(), "bgo")
		writeTestBinary(t, oldBin)
		writeTestBinary(t, currentExe)

		// 此前从 v0.8.0 回滚到 v0.7.0，现在用户把同一入口路径升级成了 v0.9.0
		statePath := writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: oldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: currentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "v0.9.0", currentExe)
		if err != nil {
			t.Fatalf("升级更高版本接管不应返回错误: %v", err)
		}
		if res.ShouldBeLauncher {
			t.Fatalf("入口升级至更高版本 v0.9.0 后应直接接管，不应再启动旧版")
		}

		persisted, err := LoadState(statePath)
		if err != nil {
			t.Fatalf("加载持久化状态失败: %v", err)
		}
		if persisted.ActiveVersion != "v0.9.0" || persisted.ActiveBinaryPath != currentExe ||
			persisted.BackupVersion != "" || persisted.BackupBinaryPath != "" {
			t.Fatalf("升级接管后状态不正确: got=%+v", persisted)
		}
	})

	t.Run("主动回滚但旧版二进制丢失时安全降级为正常启动且不破坏状态", func(t *testing.T) {
		appDataDir := t.TempDir()
		missingOldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		currentExe := filepath.Join(t.TempDir(), "bgo-v0.8.0")
		writeTestBinary(t, currentExe)

		initial := &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: missingOldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: currentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
		}
		statePath := writeLauncherState(t, appDataDir, initial)

		res, err := Check(appDataDir, "v0.8.0", currentExe)
		if err != nil {
			t.Fatalf("旧版目标丢失时不应返回错误: %v", err)
		}
		if res.ShouldBeLauncher {
			t.Fatalf("旧版目标丢失时应降级为正常启动")
		}

		persisted, err := LoadState(statePath)
		if err != nil {
			t.Fatalf("加载持久化状态失败: %v", err)
		}
		if persisted.ActiveVersion != initial.ActiveVersion || persisted.BackupVersion != initial.BackupVersion {
			t.Fatalf("旧版目标丢失降级时不应覆盖原状态: got=%+v", persisted)
		}
	})

	t.Run("通过符号链接运行的主动回滚也能正确识别为同一文件", func(t *testing.T) {
		appDataDir := t.TempDir()
		oldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		realCurrentExe := filepath.Join(t.TempDir(), "bgo-v0.8.0-real")
		symlinkExe := filepath.Join(t.TempDir(), "bgo-link")
		writeTestBinary(t, oldBin)
		writeTestBinary(t, realCurrentExe)
		if err := os.Symlink(realCurrentExe, symlinkExe); err != nil {
			t.Skipf("当前环境不支持创建符号链接，跳过测试: %v", err)
		}

		writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: oldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: realCurrentExe,
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "v0.8.0", symlinkExe)
		if err != nil {
			t.Fatalf("符号链接主动回滚不应返回错误: %v", err)
		}
		if !res.ShouldBeLauncher {
			t.Fatalf("符号链接指向同一回滚备份文件时应进入 launcher 模式")
		}
	})

	t.Run("备份路径指向另一已删除文件时同版本号新入口应正常接管", func(t *testing.T) {
		appDataDir := t.TempDir()
		oldBin := filepath.Join(appDataDir, "versions", "v0.7.0", "bgo")
		deletedBackupBin := filepath.Join(t.TempDir(), "deleted-v0.8.0")
		currentExe := filepath.Join(t.TempDir(), "new-install-v0.8.0")
		writeTestBinary(t, oldBin)
		writeTestBinary(t, currentExe)

		statePath := writeLauncherState(t, appDataDir, &State{
			ActiveVersion:    "v0.7.0",
			ActiveBinaryPath: oldBin,
			BackupVersion:    "v0.8.0",
			BackupBinaryPath: deletedBackupBin,
			StartupTimeout:   120,
			MaxRetries:       3,
		})

		res, err := Check(appDataDir, "v0.8.0", currentExe)
		if err != nil {
			t.Fatalf("新路径高版本接管不应返回错误: %v", err)
		}
		if res.ShouldBeLauncher {
			t.Fatalf("备份文件已删除且与当前可执行路径不同时应正常接管")
		}

		persisted, err := LoadState(statePath)
		if err != nil {
			t.Fatalf("加载持久化状态失败: %v", err)
		}
		if persisted.ActiveVersion != "v0.8.0" || persisted.ActiveBinaryPath != currentExe ||
			persisted.BackupVersion != "" || persisted.BackupBinaryPath != "" {
			t.Fatalf("接管后状态不正确: got=%+v", persisted)
		}
	})
}
