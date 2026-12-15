package stages

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/openlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudUploadTokenDuringLogin(t *testing.T) {
	previous, previousManager := configs.GetCurrentConfig(), openlist.GetGlobalManager()
	t.Cleanup(func() {
		configs.SetCurrentConfig(previous)
		openlist.SetGlobalManager(previousManager)
	})
	for _, tc := range []struct {
		name   string
		update func(*configs.Config)
		want   string
	}{
		{"正常登录", nil, "login-token"},
		{"登录期间改地址", func(c *configs.Config) {
			c.OpenList.URL = "https://second.example.com"
		}, ""},
		{"登录期间改密码", func(c *configs.Config) {
			c.OpenList.Password = "updated"
		}, ""},
		{"登录期间改令牌", func(c *configs.Config) {
			c.OpenList.Token = "configured"
		}, "configured"},
		{"登录期间关闭云上传", func(c *configs.Config) {
			c.OnRecordFinished.CloudUpload.Enable = false
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/auth/login", r.URL.Path)
				if tc.update != nil {
					_, err := configs.Update(func(c *configs.Config) error {
						tc.update(c)
						return nil
					})
					assert.NoError(t, err)
				}
				_, _ = io.WriteString(w, `{"code":200,"data":{"token":"login-token"}}`)
			}))
			defer server.Close()

			cfg := configs.NewConfig()
			cfg.File = filepath.Join(t.TempDir(), "config.yml")
			cfg.OnRecordFinished.CloudUpload.Enable = true
			cfg.OpenList = configs.OpenListConfig{URL: server.URL, Username: "user", Password: "password"}
			configs.SetCurrentConfig(cfg)
			openlist.SetGlobalManager(openlist.NewManagerFromConfig(cfg))

			stage := CloudUploadStage{storageName: "test"}
			ctx := &pipeline.PipelineContext{Ctx: context.Background(), Logger: livelogger.New(0, nil)}
			// 中间文件经过登录流程，但无需执行真实上传。
			_, err := stage.Execute(ctx, []pipeline.FileInfo{{Deletable: true}})
			require.NoError(t, err)
			current := configs.GetCurrentConfig()
			assert.Equal(t, cfg.Version+1, current.Version)
			assert.Equal(t, tc.want, current.OpenList.Token)
			data, err := os.ReadFile(cfg.File)
			require.NoError(t, err)
			saved, err := configs.NewConfigWithBytes(data)
			require.NoError(t, err)
			assert.Equal(t, current.OpenList, saved.OpenList)
		})
	}
}
