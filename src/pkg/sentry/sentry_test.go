package sentry

import (
	"errors"
	"sync"
	"testing"
	"time"

	sentrysdk "github.com/getsentry/sentry-go"
)

func TestBeforeSendHookRemovesDeploymentAndRoomPII(t *testing.T) {
	event := &sentrysdk.Event{
		Message:    "failed room https://live.douyin.com/123456?token=secret",
		ServerName: "users-private-hostname",
		User: sentrysdk.User{
			ID:        "anonymous-device-id",
			Email:     "person@example.com",
			IPAddress: "192.0.2.1",
			Username:  "local-user",
			Name:      "Local User",
			Data:      map[string]string{"home": "/home/local-user"},
		},
		Tags: map[string]string{
			"server_name": "users-private-hostname",
			"room":        "https://live.douyin.com/123456",
		},
		Exception: []sentrysdk.Exception{{
			Value: "request https://www.douyu.com/987654 failed",
		}},
		Breadcrumbs: []*sentrysdk.Breadcrumb{{
			Message: "opening https://example.com/private-room",
			Data:    map[string]interface{}{"url": "https://example.com/private-room"},
		}},
		Request: &sentrysdk.Request{
			URL:         "https://localhost/api/room/123?unknown_private_value=yes",
			QueryString: "unknown_private_value=yes",
			Headers: map[string]string{
				"AUTHORIZATION": "Bearer secret",
				"X-Real-IP":     "192.0.2.1",
			},
		},
	}

	result := beforeSendHook(event, nil)
	if result.ServerName != "" {
		t.Errorf("server name 未清除: %q", result.ServerName)
	}
	if result.User.ID != "anonymous-device-id" || result.User.Email != "" || result.User.IPAddress != "" ||
		result.User.Username != "" || result.User.Name != "" || result.User.Data != nil {
		t.Errorf("用户字段未按预期仅保留匿名 ID: %#v", result.User)
	}
	if _, ok := result.Tags["server_name"]; ok {
		t.Error("server_name tag 未清除")
	}
	assertDoesNotContainURL(t, result.Message)
	assertDoesNotContainURL(t, result.Exception[0].Value)
	assertDoesNotContainURL(t, result.Tags["room"])
	assertDoesNotContainURL(t, result.Breadcrumbs[0].Message)
	assertDoesNotContainURL(t, result.Breadcrumbs[0].Data["url"].(string))
	assertDoesNotContainURL(t, result.Request.URL)
	if result.Request.QueryString != "[REDACTED]" {
		t.Errorf("查询字符串未整体清理: %q", result.Request.QueryString)
	}
	if result.Request.Headers["AUTHORIZATION"] != "[REDACTED]" || result.Request.Headers["X-Real-IP"] != "[REDACTED]" {
		t.Errorf("大小写不规则的敏感请求头未清理: %#v", result.Request.Headers)
	}
}

func TestBeforeSendHookMarksRecoveredPanicHandled(t *testing.T) {
	unhandled := false
	event := &sentrysdk.Event{
		Level: sentrysdk.LevelFatal,
		Tags: map[string]string{
			panicScopeTag: panicScopeBackground,
		},
		Exception: []sentrysdk.Exception{{
			Mechanism: &sentrysdk.Mechanism{Type: "generic", Handled: &unhandled},
		}},
	}

	result := beforeSendHook(event, &sentrysdk.EventHint{RecoveredException: "panic"})
	if result.Level != sentrysdk.LevelError {
		t.Errorf("后台 goroutine 已恢复 panic 应标记为 error，实际 %q", result.Level)
	}
	if result.Tags["panic_handled"] != "true" {
		t.Errorf("缺少 panic_handled tag: %#v", result.Tags)
	}
	if result.Exception[0].Mechanism.Handled == nil || !*result.Exception[0].Mechanism.Handled {
		t.Error("后台 goroutine 已恢复 panic 的 mechanism 应标记为 handled")
	}
}

func TestBeforeSendHookPreservesFatalForMainOrUnmarkedPanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags map[string]string
	}{
		{name: "main goroutine panic", tags: map[string]string{panicScopeTag: panicScopeMain}},
		{name: "unmarked panic", tags: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unhandled := false
			event := &sentrysdk.Event{
				Level: sentrysdk.LevelFatal,
				Tags:  tc.tags,
				Exception: []sentrysdk.Exception{{
					Mechanism: &sentrysdk.Mechanism{Type: "generic", Handled: &unhandled},
				}},
			}
			result := beforeSendHook(event, &sentrysdk.EventHint{RecoveredException: "fatal panic"})
			if result.Level != sentrysdk.LevelFatal {
				t.Errorf("主入口或未标记 panic 应保留 fatal，实际 %q", result.Level)
			}
			if result.Tags["panic_handled"] != "" {
				t.Errorf("不应设置 panic_handled tag: %#v", result.Tags)
			}
			if result.Exception[0].Mechanism.Handled == nil || *result.Exception[0].Mechanism.Handled {
				t.Error("主入口或未标记 panic 不应标记为 handled")
			}
		})
	}
}

func TestBeforeSendHookEdgeCases(t *testing.T) {
	if got := beforeSendHook(nil, nil); got != nil {
		t.Fatalf("nil event 应返回 nil，实际 %#v", got)
	}

	event := &sentrysdk.Event{
		Breadcrumbs: []*sentrysdk.Breadcrumb{
			nil,
			{
				Message: "cookie=secret_val https://live.bilibili.com/12345",
				Data: map[string]interface{}{
					"nested": map[string]interface{}{
						"access_token": "tok-123",
						"endpoint":     "https://live.bilibili.com/12345?auth=xyz",
					},
				},
			},
		},
		Contexts: map[string]sentrysdk.Context{
			"room": {
				"nested": map[string]interface{}{
					"password": "p1",
					"room_url": "https://www.douyu.com/12345",
				},
				"api_key": "k1",
			},
		},
		Request: &sentrysdk.Request{
			Cookies: "SESSDATA=secret",
			Data:    `{"token":"abc123","url":"https://live.douyin.com/999"}`,
			Headers: map[string]string{
				"Proxy-Authorization": "Basic secret",
				"X-Forwarded-For":     "203.0.113.1",
				"Content-Type":        "application/json",
			},
		},
	}

	result := beforeSendHook(event, nil)
	nestedBreadcrumb := result.Breadcrumbs[1].Data["nested"].(map[string]interface{})
	if nestedBreadcrumb["access_token"] != "[REDACTED]" {
		t.Errorf("嵌套 Breadcrumb 敏感字段未脱敏: %#v", nestedBreadcrumb)
	}
	assertDoesNotContainURL(t, nestedBreadcrumb["endpoint"].(string))

	nestedCtx := result.Contexts["room"]["nested"].(map[string]interface{})
	if nestedCtx["password"] != "[REDACTED]" || result.Contexts["room"]["api_key"] != "[REDACTED]" {
		t.Errorf("嵌套 Contexts 敏感字段未脱敏: %#v", result.Contexts["room"])
	}
	assertDoesNotContainURL(t, nestedCtx["room_url"].(string))

	if result.Request.Cookies != "[REDACTED]" {
		t.Errorf("Request Cookies 未脱敏: %q", result.Request.Cookies)
	}
	assertDoesNotContainURL(t, result.Request.Data)
	if result.Request.Headers["Proxy-Authorization"] != "[REDACTED]" || result.Request.Headers["X-Forwarded-For"] != "[REDACTED]" {
		t.Errorf("敏感请求头未脱敏: %#v", result.Request.Headers)
	}
	if result.Request.Headers["Content-Type"] != "application/json" {
		t.Errorf("非敏感请求头被误改: %q", result.Request.Headers["Content-Type"])
	}
}

type captureTransport struct {
	mu     sync.Mutex
	events []*sentrysdk.Event
}

func (c *captureTransport) Configure(sentrysdk.ClientOptions) {}
func (c *captureTransport) SendEvent(event *sentrysdk.Event) {
	c.mu.Lock()
	c.events = append(c.events, event)
	c.mu.Unlock()
}
func (c *captureTransport) Flush(time.Duration) bool { return true }
func (c *captureTransport) Close()                   {}

// TestRecoverAndRecoverMainUseIsolatedClonedHubs 验证主入口与后台 goroutine 并发恢复 panic 时，
// 各自克隆 Hub 独立设置 panic_scope，不会通过共享 CurrentHub scope 栈互相污染严重级别。
func TestRecoverAndRecoverMainUseIsolatedClonedHubs(t *testing.T) {
	transport := &captureTransport{}
	client, err := sentrysdk.NewClient(sentrysdk.ClientOptions{
		Transport:  transport,
		BeforeSend: beforeSendHook,
	})
	if err != nil {
		t.Fatalf("创建测试 Sentry client 失败: %v", err)
	}

	prevClient := sentrysdk.CurrentHub().Client()
	initMu.Lock()
	prevInitialized := initialized
	initialized = true
	initMu.Unlock()
	sentrysdk.CurrentHub().BindClient(client)
	t.Cleanup(func() {
		sentrysdk.CurrentHub().BindClient(prevClient)
		initMu.Lock()
		initialized = prevInitialized
		initMu.Unlock()
	})

	const pairs = 20
	var wg sync.WaitGroup
	wg.Add(pairs * 2)
	for i := 0; i < pairs; i++ {
		go func() {
			defer wg.Done()
			defer Recover()
			panic(errors.New("bg-panic"))
		}()
		go func() {
			defer wg.Done()
			defer RecoverMain()
			panic(errors.New("main-panic"))
		}()
	}
	wg.Wait()

	transport.mu.Lock()
	events := append([]*sentrysdk.Event(nil), transport.events...)
	transport.mu.Unlock()

	if len(events) != pairs*2 {
		t.Fatalf("期望捕获 %d 条事件，实际 %d 条", pairs*2, len(events))
	}
	bgCount, mainCount := 0, 0
	for _, ev := range events {
		if len(ev.Exception) == 0 {
			t.Fatalf("事件缺少 Exception: %#v", ev)
		}
		val := ev.Exception[0].Value
		mech := ev.Exception[0].Mechanism
		switch val {
		case "bg-panic":
			bgCount++
			if ev.Level != sentrysdk.LevelError || ev.Tags[panicScopeTag] != panicScopeBackground || ev.Tags["panic_handled"] != "true" {
				t.Errorf("后台 panic 被串染或未降级: level=%q tags=%#v", ev.Level, ev.Tags)
			}
			if mech == nil || mech.Handled == nil || !*mech.Handled {
				t.Errorf("后台 panic 的 Mechanism.Handled 应为 true: %#v", mech)
			}
		case "main-panic":
			mainCount++
			if ev.Level != sentrysdk.LevelFatal || ev.Tags[panicScopeTag] != panicScopeMain || ev.Tags["panic_handled"] != "" {
				t.Errorf("主入口 panic 被串染或被误降级: level=%q tags=%#v", ev.Level, ev.Tags)
			}
			if mech != nil && mech.Handled != nil && *mech.Handled {
				t.Errorf("主入口 panic 不应标记为 handled: %#v", mech)
			}
		default:
			t.Errorf("意外的 panic 值: %q", val)
		}
	}
	if bgCount != pairs || mainCount != pairs {
		t.Fatalf("计数不符: bg=%d main=%d", bgCount, mainCount)
	}
}

func assertDoesNotContainURL(t *testing.T, value string) {
	t.Helper()
	if fullURLPattern.MatchString(value) {
		t.Errorf("字符串仍包含完整 URL: %q", value)
	}
}
