// Package openlist 提供 OpenList 服务管理和 API 客户端
package openlist

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	bilisentry "github.com/bililive-go/bililive-go/src/pkg/sentry"
	bililiveTools "github.com/bililive-go/bililive-go/src/tools"
	"github.com/kira1928/remotetools/pkg/tools"
	"github.com/kira1928/remotetools/pkg/webui"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const webUIProxyPath = "/tools/tool/openlist/"

var installGroup singleflight.Group

// 全局 OpenList 管理器（供 pipeline 等组件使用）
var (
	globalManager *Manager
	globalMu      sync.RWMutex
)

// SetGlobalManager 设置全局 OpenList 管理器
func SetGlobalManager(m *Manager) {
	globalMu.Lock()
	defer globalMu.Unlock()
	globalManager = m
}

// ClearGlobalManagerIf 仅当全局管理器等于 expected 时才清除（CAS 语义）
// 用于异步清理路径，避免误清已被新实例替换的管理器
// 返回是否成功清除
func ClearGlobalManagerIf(expected *Manager) bool {
	globalMu.Lock()
	defer globalMu.Unlock()
	if globalManager == expected {
		globalManager = nil
		return true
	}
	return false
}

// GetGlobalManager 获取全局 OpenList 管理器
func GetGlobalManager() *Manager {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return globalManager
}

// Manager OpenList 进程管理器
type Manager struct {
	target      configs.OpenListTarget
	apiEndpoint string

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewRemoteManager 创建连接已有 OpenList 服务的管理器。
func NewRemoteManager(endpoint string) *Manager {
	endpoint = strings.TrimRight(endpoint, "/")
	return &Manager{target: configs.OpenListTarget{URL: endpoint}, apiEndpoint: endpoint}
}

// NewManager 创建内置 OpenList 管理器。
func NewManager(dataPath string, port int) *Manager {
	if port == 0 {
		port = configs.DefaultOpenListPort
	}
	return &Manager{
		target:      configs.OpenListTarget{Port: port, DataPath: dataPath},
		apiEndpoint: fmt.Sprintf("http://127.0.0.1:%d", port),
	}
}

// NewManagerFromConfig 创建配置指定的外部或内置 OpenList 管理器。
func NewManagerFromConfig(cfg *configs.Config) *Manager {
	target := cfg.OpenListTarget()
	if target.URL != "" {
		return NewRemoteManager(target.URL)
	}
	return NewManager(target.DataPath, target.Port)
}

// MatchesConfig 判断云上传配置是否仍指向此管理器。匹配只读取创建后不变的字段。
func (m *Manager) MatchesConfig(cfg *configs.Config) bool {
	return m != nil && cfg != nil && cfg.OnRecordFinished.CloudUpload.Enable && m.target == cfg.OpenListTarget()
}

// Start 启动 OpenList 服务，下载和探活期间允许查询状态、取消启动。
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return nil
	}
	ctx, m.cancel = context.WithCancel(ctx)
	m.done = make(chan struct{})
	m.mu.Unlock()

	// 启动成功后由进程监控负责清理，启动中断时也要唤醒等待 Stop 的调用方。
	started := false
	defer func() {
		if !started {
			m.finish()
		}
	}()

	var process *exec.Cmd
	if !m.IsExternal() {
		var err error
		process, err = m.startLocal(ctx)
		if err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		if process != nil {
			_ = process.Wait()
		}
		return err
	}
	if m.GetWebUIPath() == webUIProxyPath {
		if err := webui.RegisterToolWebUI("openlist", m.apiEndpoint); err != nil {
			logrus.WithError(err).Warn("注册 OpenList Web UI 代理失败")
		}
	}
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()

	started = true
	bilisentry.Go(func() {
		defer m.finish()
		if process == nil {
			<-ctx.Done()
			return
		}
		if err := process.Wait(); ctx.Err() == nil {
			logrus.WithError(err).Warn("OpenList 进程异常退出")
		}
	})
	if m.IsExternal() {
		logrus.WithField("url", m.apiEndpoint).Info("已启用外部 OpenList")
	} else {
		logrus.WithField("port", m.target.Port).Info("OpenList 已启动")
	}
	return nil
}

func (m *Manager) startLocal(ctx context.Context) (*exec.Cmd, error) {
	// 等待 remotetools 初始化完成
	if err := bililiveTools.WaitForToolsInit(ctx); err != nil {
		return nil, fmt.Errorf("等待 remotetools 初始化失败: %w", err)
	}

	api := tools.Get()
	if api == nil {
		return nil, fmt.Errorf("remotetools API 未初始化")
	}

	openlistTool, err := api.GetTool("openlist")
	if err != nil {
		return nil, fmt.Errorf("OpenList 工具未配置: %w", err)
	}

	// Install 不支持取消。切换实例时只取消等待，后续启动可复用正在进行的下载。
	installed := installGroup.DoChan(openlistTool.GetVersion(), func() (any, error) {
		if openlistTool.DoesToolExist() {
			return nil, nil
		}
		logrus.Info("正在下载 OpenList...")
		return nil, openlistTool.Install()
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-installed:
		if result.Err != nil {
			return nil, fmt.Errorf("下载 OpenList 失败: %w", result.Err)
		}
	}

	toolPath := openlistTool.GetToolPath()
	if toolPath == "" {
		return nil, fmt.Errorf("无法获取 OpenList 可执行文件路径")
	}

	// 转换为绝对路径（remotetools 返回的可能是相对路径）
	if !filepath.IsAbs(toolPath) {
		absPath, err := filepath.Abs(toolPath)
		if err != nil {
			return nil, fmt.Errorf("转换绝对路径失败: %w", err)
		}
		toolPath = absPath
	}

	if err := os.MkdirAll(m.target.DataPath, 0755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}

	// 启动 OpenList 进程
	process := exec.CommandContext(ctx, toolPath, "server",
		"--data", m.target.DataPath,
		"--no-prefix",
	)
	process.Dir = m.target.DataPath
	process.Env = append(os.Environ(), fmt.Sprintf("ALIST_PORT=%d", m.target.Port))

	// 子进程启动后持有独立的日志句柄。
	logFile := filepath.Join(m.target.DataPath, "openlist.log")
	if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		defer f.Close()
		process.Stdout = f
		process.Stderr = f
	} else {
		logrus.WithError(err).Warn("无法打开 OpenList 日志文件")
	}

	if err := process.Start(); err != nil {
		return nil, fmt.Errorf("启动 OpenList 失败: %w", err)
	}
	if err := m.waitForReady(ctx, 30*time.Second); err != nil {
		_ = process.Process.Kill()
		_ = process.Wait()
		return nil, err
	}
	m.saveInitialCredentials(ctx, logFile)
	return process, nil
}

// waitForReady 等待 OpenList 服务就绪，配置变更时中断请求或重试间隔。
func (m *Manager) waitForReady(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		if m.serviceReady(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待 OpenList 服务就绪: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

var errStaleCredentials = errors.New("OpenList 实例或凭据配置已变更")

// updateCredentials 在写入事务内检查登录时的配置，避免旧请求覆盖新实例或用户刚修改的凭据。
func (m *Manager) updateCredentials(original configs.OpenListConfig, update func(*configs.OpenListConfig)) error {
	_, err := configs.UpdateWithRetry(func(c *configs.Config) error {
		current := &c.OpenList
		if !m.MatchesConfig(c) || current.Username != original.Username ||
			current.Password != original.Password || current.Token != original.Token {
			return errStaleCredentials
		}
		update(current)
		return nil
	}, 3, 10*time.Millisecond)
	return err
}

// SaveToken 保存登录获得的令牌。配置已变更时跳过写入。
func (m *Manager) SaveToken(original configs.OpenListConfig, token string) (bool, error) {
	err := m.updateCredentials(original, func(current *configs.OpenListConfig) {
		current.Token = token
	})
	if errors.Is(err, errStaleCredentials) {
		return false, nil
	}
	return err == nil, err
}

// saveInitialCredentials 从日志中读取首次启动的初始密码并保存到配置
func (m *Manager) saveInitialCredentials(ctx context.Context, logFile string) {
	config := configs.GetCurrentConfig()
	if m.IsExternal() || !m.MatchesConfig(config) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// 如果已经配置了用户名密码，验证有效性
	if config.OpenList.Username != "" && config.OpenList.Password != "" {
		// 用现有凭据尝试登录，验证是否有效
		testClient := NewClient(m.apiEndpoint, "")
		if _, err := testClient.GetToken(ctx, config.OpenList.Username, config.OpenList.Password); err == nil {
			return // 凭据有效，无需更新
		}
		// 凭据无效（如占位值 root/root），继续从日志读取真实密码
	}

	// 读取日志文件查找初始密码
	file, err := os.Open(logFile)
	if err != nil {
		return
	}
	defer file.Close()

	var initialPassword string
	scanner := bufio.NewScanner(file)
	for ctx.Err() == nil && scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "initial password is:") {
			// 格式: "Successfully created the admin user and the initial password is: xxx"
			parts := strings.Split(line, "initial password is:")
			if len(parts) == 2 {
				initialPassword = strings.TrimSpace(parts[1])
			}
		}
	}

	if ctx.Err() != nil || initialPassword == "" {
		return
	}

	// 验证密码有效性：日志是追加模式，旧密码可能已被用户修改
	// 只有实际能登录时才保存
	client := NewClient(m.apiEndpoint, "")
	if _, err := client.GetToken(ctx, "admin", initialPassword); err != nil {
		logrus.WithError(err).Debug("初始密码验证失败，跳过保存（可能已被修改）")
		return
	}

	err = m.updateCredentials(config.OpenList, func(current *configs.OpenListConfig) {
		current.Username = "admin"
		current.Password = initialPassword
	})
	if err != nil {
		if !errors.Is(err, errStaleCredentials) {
			logrus.WithError(err).Warn("保存 OpenList 初始密码到配置文件失败")
		}
		return
	}
	logrus.Info("OpenList 首次启动，初始密码已保存到配置文件")
}

// finish 在启动失败、进程退出或外部实例停用时统一清理。
func (m *Manager) finish() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running && m.GetWebUIPath() == webUIProxyPath {
		webui.UnregisterToolWebUI("openlist")
	}
	m.running = false
	m.cancel()
	m.cancel = nil
	close(m.done)
}

// Stop 取消启动或运行中的实例，等待子进程退出并释放代理。
func (m *Manager) Stop() error {
	m.mu.Lock()
	cancel, done := m.cancel, m.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	return nil
}

// IsRunning 检查是否运行中
func (m *Manager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// IsHealthy 检查管理器对应的 OpenList 服务是否可访问。
func (m *Manager) IsHealthy(ctx context.Context) bool {
	return m.IsRunning() && m.serviceReady(ctx)
}

func (m *Manager) serviceReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return NewClient(m.apiEndpoint, "").IsServiceReady(ctx)
}

// GetAPIEndpoint 获取 API 地址
func (m *Manager) GetAPIEndpoint() string {
	return m.apiEndpoint
}

// GetWebUIPath 返回管理入口。工具代理无法剥离带子路径地址的路由前缀，改为直连。
func (m *Manager) GetWebUIPath() string {
	if m.IsExternal() {
		if endpoint, err := url.Parse(m.apiEndpoint); err == nil && endpoint.EscapedPath() != "" {
			return m.apiEndpoint + "/"
		}
	}
	return webUIProxyPath
}

// GetPort 获取端口
func (m *Manager) GetPort() int {
	return m.target.Port
}

// GetDataPath 获取数据目录
func (m *Manager) GetDataPath() string {
	return m.target.DataPath
}

// IsExternal 返回是否连接已有的外部 OpenList。
func (m *Manager) IsExternal() bool {
	return m.target.URL != ""
}

// GetClient 获取已认证的 API 客户端
// 如果提供了 token，直接使用；否则使用用户名密码登录获取 token
// token 有效性由 withRetry 在实际 API 调用时自动处理（401/403 时自动刷新）
func (m *Manager) GetClient(ctx context.Context, token, username, password string) (*Client, error) {
	client := NewClient(m.apiEndpoint, "")

	// 设置凭据（用于 token 自动刷新）
	if username != "" && password != "" {
		client.SetCredentials(username, password)
	}

	// 有 token 时直接使用，不预验证（避免需要管理员权限的 API 调用）
	// withRetry 会在实际调用遇到 401/403 时自动用密码刷新 token
	if token != "" {
		client.SetToken(token)
		return client, nil
	}

	// 无 token，使用用户名密码登录
	if username != "" && password != "" {
		newToken, err := client.GetToken(ctx, username, password)
		if err != nil {
			return nil, fmt.Errorf("OpenList 登录失败: %w", err)
		}
		client.SetToken(newToken)
		return client, nil
	}

	// 无凭据，返回无 token 的客户端（部分 API 可能不需要认证）
	return client, nil
}
