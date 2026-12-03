package openlist

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRemoteManager(t *testing.T) {
	mgr := NewRemoteManager("https://openlist.example.com/")

	assert.True(t, mgr.IsExternal())
	assert.Equal(t, "https://openlist.example.com", mgr.GetAPIEndpoint())
	assert.Equal(t, 0, mgr.GetPort())
	assert.Empty(t, mgr.GetDataPath())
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
			mgr.saveInitialCredentials(logFile)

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
			mgr.running = true

			assert.Equal(t, statusCode == http.StatusOK, mgr.IsHealthy(context.Background()))
		})
	}
}

func TestIsHealthyReturnsFalseWhenNotRunning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	mgr := NewRemoteManager(server.URL)
	assert.False(t, mgr.IsHealthy(context.Background()))
}
