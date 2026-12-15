package openlist

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/kira1928/remotetools/pkg/webui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRemoteManager(t *testing.T) {
	mgr := NewRemoteManager("https://openlist.example.com/")

	assert.True(t, mgr.IsExternal())
	assert.Equal(t, "https://openlist.example.com", mgr.GetAPIEndpoint())
	assert.Equal(t, 0, mgr.GetPort())
	assert.Empty(t, mgr.GetDataPath())
	assert.Equal(t, "/tools/tool/openlist/", mgr.GetWebUIPath())
	withPath := NewRemoteManager("https://nas.example.com/openlist/")
	assert.Equal(t, "https://nas.example.com/openlist/", withPath.GetWebUIPath())
}

func TestNewManagerUsesLocalEndpoint(t *testing.T) {
	mgr := NewManager("data", 5244)

	assert.False(t, mgr.IsExternal())
	assert.Equal(t, "http://127.0.0.1:5244", mgr.GetAPIEndpoint())
}

func TestSaveInitialCredentials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update func(*configs.Config)
		want   configs.OpenListConfig
	}{
		{
			name: "内置实例配置未变",
			want: configs.OpenListConfig{Username: "admin", Password: "initial-password"},
		},
		{
			name: "登录探测期间切换到外部实例",
			update: func(cfg *configs.Config) {
				cfg.OpenList.URL = "https://openlist.example.com"
				cfg.OpenList.Username = "external-user"
				cfg.OpenList.Password = "external-password"
			},
			want: configs.OpenListConfig{URL: "https://openlist.example.com", Username: "external-user", Password: "external-password"},
		},
		{
			name: "登录探测期间修改内置实例凭据",
			update: func(cfg *configs.Config) {
				cfg.OpenList.Username = "configured-user"
				cfg.OpenList.Password = "configured-password"
			},
			want: configs.OpenListConfig{Username: "configured-user", Password: "configured-password"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldCfg := configs.GetCurrentConfig()
			t.Cleanup(func() { configs.SetCurrentConfig(oldCfg) })
			cfg := configs.NewConfig()
			cfg.AppDataPath = t.TempDir()
			cfg.File = filepath.Join(cfg.AppDataPath, "config.yml")
			cfg.OnRecordFinished.CloudUpload.Enable = true
			cfg.OpenList = configs.OpenListConfig{}
			configs.SetCurrentConfig(cfg)

			logFile := filepath.Join(cfg.AppDataPath, "openlist.log")
			require.NoError(t, os.WriteFile(logFile, []byte("initial password is: initial-password\n"), 0600))
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/auth/login", r.URL.Path)
				// 在返回内置实例的登录结果前写入新配置，固定两个操作的顺序。
				if tc.update != nil {
					_, err := configs.Update(func(current *configs.Config) error {
						tc.update(current)
						return nil
					})
					if !assert.NoError(t, err) {
						writer.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				_, _ = io.WriteString(writer, "{\"code\":200,\"data\":{\"token\":\"local-token\"}}")
			}))
			defer server.Close()

			mgr := NewManager(filepath.Join(cfg.AppDataPath, "openlist"), cfg.OpenList.Port)
			mgr.apiEndpoint = server.URL
			mgr.saveInitialCredentials(context.Background(), logFile)

			current := configs.GetCurrentConfig()
			assert.Equal(t, tc.want, current.OpenList)
			assert.Equal(t, cfg.Version+1, current.Version)
			content, err := os.ReadFile(cfg.File)
			require.NoError(t, err)
			saved, err := configs.NewConfigWithBytes(content)
			require.NoError(t, err)
			assert.Equal(t, tc.want, saved.OpenList)
		})
	}
}

func TestIsHealthyChecksService(t *testing.T) {
	for _, statusCode := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(statusCode)
			}))
			defer server.Close()

			mgr := NewRemoteManager(server.URL)
			require.NoError(t, mgr.Start(t.Context()))
			defer mgr.Stop()

			assert.Equal(t, statusCode == http.StatusOK, mgr.IsHealthy(context.Background()))
		})
	}
}

func TestOpenListCancelReadinessRequest(t *testing.T) {
	requested := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	mgr := NewRemoteManager(server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- mgr.waitForReady(ctx, 30*time.Second) }()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("未收到就绪探测")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("取消后仍在等待就绪探测")
	}
}

func TestOpenListSwitchAndShutdown(t *testing.T) {
	previous := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previous) })
	ctx, cancel := context.WithCancel(t.Context())
	updates := make(chan struct{}, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		Run(ctx, updates)
	}()
	defer func() {
		cancel()
		select {
		case <-stopped:
			assert.Nil(t, GetGlobalManager())
			assert.Nil(t, webui.GetToolProxy("openlist"))
		case <-time.After(time.Second):
			t.Error("OpenList 未及时退出")
		}
	}()

	// 外部实例在启用时无需等待网络请求。
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("启用外部实例时发生了同步探活")
	}))
	defer server.Close()
	switchTo := func(address string) {
		cfg := configs.NewConfig()
		cfg.OnRecordFinished.CloudUpload.Enable = true
		cfg.OpenList.URL = address
		configs.SetCurrentConfig(cfg)
		updates <- struct{}{}
		require.Eventually(t, func() bool {
			return GetGlobalManager().MatchesConfig(cfg)
		}, 2*time.Second, 5*time.Millisecond)
	}
	switchTo(server.URL)
	first := GetGlobalManager()
	assert.NotNil(t, webui.GetToolProxy("openlist"))
	switchTo(server.URL + "/openlist")
	assert.False(t, first.IsRunning())
	assert.Nil(t, webui.GetToolProxy("openlist"))

	// 连续更新时不等待每个实例启动，让最后一次配置决定最终状态。
	for i := 0; i < 10; i++ {
		cfg := configs.NewConfig()
		cfg.OnRecordFinished.CloudUpload.Enable = i%2 == 0
		cfg.OpenList.URL = server.URL
		configs.SetCurrentConfig(cfg)
		select {
		case updates <- struct{}{}:
		default:
		}
	}
	require.Eventually(t, func() bool { return GetGlobalManager() == nil }, 2*time.Second, 5*time.Millisecond)
	switchTo(server.URL)
	assert.NotNil(t, webui.GetToolProxy("openlist"))
}

func TestIsHealthyReturnsFalseWhenNotRunning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	mgr := NewRemoteManager(server.URL)
	assert.False(t, mgr.IsHealthy(context.Background()))
}
