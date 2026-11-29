package gotify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSendMessageSuccess 验证成功发送消息时的请求头、路径、查询参数与 JSON 载荷
func TestSendMessageSuccess(t *testing.T) {
	tests := []struct {
		name       string
		urlSuffix  string
		expectPath string
		priority   int
		statusCode int
	}{
		{
			name:       "基础地址与默认优先级",
			urlSuffix:  "",
			expectPath: "/message",
			priority:   5,
			statusCode: http.StatusOK,
		},
		{
			name:       "带单个尾部斜杠",
			urlSuffix:  "/",
			expectPath: "/message",
			priority:   0,
			statusCode: http.StatusOK,
		},
		{
			name:       "带子路径与多个尾部斜杠且返回 201",
			urlSuffix:  "/gotify///",
			expectPath: "/gotify/message",
			priority:   10,
			statusCode: http.StatusCreated,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath, gotRawQuery, gotToken, gotContentType string
			var gotMsg GotifyMessage

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotRawQuery = r.URL.RawQuery
				gotToken = r.Header.Get("X-Gotify-Key")
				gotContentType = r.Header.Get("Content-Type")

				if err := json.NewDecoder(r.Body).Decode(&gotMsg); err != nil {
					t.Errorf("解码请求体失败: %v", err)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(`{"id":1}`))
			}))
			defer srv.Close()

			err := SendMessage(srv.URL+tc.urlSuffix, "secret-app-token", "测试标题", "测试内容", tc.priority)
			if err != nil {
				t.Fatalf("期望发送成功，实际报错: %v", err)
			}

			if gotMethod != http.MethodPost {
				t.Errorf("期望方法 POST，实际: %s", gotMethod)
			}
			if gotPath != tc.expectPath {
				t.Errorf("期望路径 %s，实际: %s", tc.expectPath, gotPath)
			}
			if gotRawQuery != "" {
				t.Errorf("不应在 URL 查询参数中拼接 token 或其他参数，实际 query: %q", gotRawQuery)
			}
			if gotToken != "secret-app-token" {
				t.Errorf("期望 X-Gotify-Key 为 secret-app-token，实际: %q", gotToken)
			}
			if gotContentType != "application/json" {
				t.Errorf("期望 Content-Type 为 application/json，实际: %q", gotContentType)
			}
			if gotMsg.Title != "测试标题" || gotMsg.Message != "测试内容" || gotMsg.Priority != tc.priority {
				t.Errorf("载荷不符合预期: %+v", gotMsg)
			}
		})
	}
}

// TestSendMessageNon2xxResponse 验证非 2xx 响应错误处理及响应体读取上限
func TestSendMessageNon2xxResponse(t *testing.T) {
	t.Run("401 未授权错误", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Unauthorized","errorCode":401}`))
		}))
		defer srv.Close()

		err := SendMessage(srv.URL, "bad-token", "标题", "内容", 5)
		if err == nil {
			t.Fatal("期望 401 返回错误，实际为 nil")
		}
		if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Unauthorized") {
			t.Errorf("错误信息应包含状态码与响应内容，实际: %v", err)
		}
		if strings.Contains(err.Error(), "bad-token") {
			t.Errorf("错误信息不应泄露 token，实际: %v", err)
		}
	})

	t.Run("500 超大响应体受上限保护", func(t *testing.T) {
		hugeBody := strings.Repeat("A", maxResponseBodySize*3)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(hugeBody))
		}))
		defer srv.Close()

		err := SendMessage(srv.URL, "app-token", "标题", "内容", 5)
		if err == nil {
			t.Fatal("期望 500 返回错误，实际为 nil")
		}
		if len(err.Error()) > maxResponseBodySize+200 {
			t.Errorf("错误响应未被限长截断，长度: %d", len(err.Error()))
		}
	})
}

// TestSendMessageValidationErrors 验证非法 URL、缺失配置与非法优先级边界
func TestSendMessageValidationErrors(t *testing.T) {
	tests := []struct {
		name      string
		serverURL string
		token     string
		priority  int
		wantSub   string
	}{
		{
			name:      "空服务器地址",
			serverURL: "",
			token:     "valid-token",
			priority:  5,
			wantSub:   "server URL is empty",
		},
		{
			name:      "纯空白服务器地址",
			serverURL: "   ",
			token:     "valid-token",
			priority:  5,
			wantSub:   "server URL is empty",
		},
		{
			name:      "畸形 URL",
			serverURL: "://invalid",
			token:     "valid-token",
			priority:  5,
			wantSub:   "invalid server URL",
		},
		{
			name:      "非 HTTP/HTTPS 协议",
			serverURL: "ftp://example.com",
			token:     "valid-token",
			priority:  5,
			wantSub:   "invalid URL scheme",
		},
		{
			name:      "缺少主机名",
			serverURL: "http:///message",
			token:     "valid-token",
			priority:  5,
			wantSub:   "missing host",
		},
		{
			name:      "空 Token",
			serverURL: "https://gotify.example.com",
			token:     "",
			priority:  5,
			wantSub:   "gotify token is empty",
		},
		{
			name:      "优先级小于 0",
			serverURL: "https://gotify.example.com",
			token:     "valid-token",
			priority:  -1,
			wantSub:   "invalid priority",
		},
		{
			name:      "优先级大于 10",
			serverURL: "https://gotify.example.com",
			token:     "valid-token",
			priority:  11,
			wantSub:   "invalid priority",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := SendMessage(tc.serverURL, tc.token, "标题", "内容", tc.priority)
			if err == nil {
				t.Fatalf("期望返回错误（包含 %q），实际为 nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("期望错误信息包含 %q，实际: %v", tc.wantSub, err)
			}
		})
	}
}

// TestSendMessageTimeout 验证请求超时控制及错误信息不泄露 Token
func TestSendMessageTimeout(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	origClient := httpClient
	httpClient = &http.Client{Timeout: 50 * time.Millisecond}
	t.Cleanup(func() {
		httpClient = origClient
	})

	secretToken := "super-secret-gotify-token"
	err := SendMessage(srv.URL, secretToken, "超时测试", "内容", 5)
	if err == nil {
		t.Fatal("期望超时返回错误，实际为 nil")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Errorf("超时错误中泄露了 token: %v", err)
	}
}
