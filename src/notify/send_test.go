package notify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/consts"
	"github.com/bililive-go/bililive-go/src/notify/gotify"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
)

// newTestLogger 创建一个用于测试的 LiveLogger 实例
func newTestLogger() *livelogger.LiveLogger {
	return livelogger.New(0, logrus.Fields{"test": true})
}

// TestSendTestNotification 测试SendTestNotification函数
func TestSendTestNotification(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("SendTestNotification panicked: %v", r)
		}
	}()

	SendTestNotification(newTestLogger())
}

// TestSendNotificationStart 测试SendNotification函数发送开始直播通知
func TestSendNotificationStart(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("SendNotification with LiveStatusStart panicked: %v", r)
		}
	}()

	_ = SendNotification(newTestLogger(), "测试主播", "测试平台", "https://example.com/live", consts.LiveStatusStart)
}

// TestSendNotificationStop 测试SendNotification函数发送结束直播通知
func TestSendNotificationStop(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("SendNotification with LiveStatusStop panicked: %v", r)
		}
	}()

	_ = SendNotification(newTestLogger(), "测试主播", "测试平台", "https://example.com/live", consts.LiveStatusStop)
}

// TestSendNotificationUnknown 测试SendNotification函数处理未知状态
func TestSendNotificationUnknown(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("SendNotification with unknown status panicked: %v", r)
		}
	}()

	_ = SendNotification(newTestLogger(), "测试主播", "测试平台", "https://example.com/live", "unknown_status")
}

// TestSendNotificationAndSummaryWithGotify 验证开播/下播通知、录制摘要及系统告警均能通过 Gotify 渠道推送
func TestSendNotificationAndSummaryWithGotify(t *testing.T) {
	var mu sync.Mutex
	var received []gotify.GotifyMessage
	var receivedTokens []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/message" {
			t.Errorf("期望路径 /message，实际: %s", r.URL.Path)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("不应在查询参数中携带 token，实际: %q", r.URL.RawQuery)
		}
		var msg gotify.GotifyMessage
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Errorf("解码请求失败: %v", err)
		}
		mu.Lock()
		received = append(received, msg)
		receivedTokens = append(receivedTokens, r.Header.Get("X-Gotify-Key"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	origCfg := configs.GetCurrentConfig()
	cfg := configs.NewConfig()
	cfg.Notify.SendRecordingSummary = true
	cfg.Notify.Gotify = configs.Gotify{
		Enable:    true,
		ServerURL: srv.URL,
		Token:     "test-gotify-key",
		Priority:  6,
	}
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() {
		configs.SetCurrentConfig(origCfg)
	})

	logger := newTestLogger()
	if err := SendNotification(logger, "测试主播", "哔哩哔哩", "https://live.bilibili.com/123", consts.LiveStatusStart); err != nil {
		t.Fatalf("SendNotification 返回错误: %v", err)
	}
	SendRecordingSummary(logger, "测试主播", "哔哩哔哩", []RecordingFileDetail{
		{Name: "test.flv", Size: 2048},
	}, "")
	SendSystemAlert("系统告警标题", "系统告警内容")

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("期望收到 3 条 Gotify 通知，实际收到 %d 条", len(received))
	}
	for i, tok := range receivedTokens {
		if tok != "test-gotify-key" {
			t.Errorf("第 %d 条通知 X-Gotify-Key 不匹配: %q", i, tok)
		}
		if received[i].Priority != 6 {
			t.Errorf("第 %d 条通知优先级不匹配: %d", i, received[i].Priority)
		}
	}
	if !strings.Contains(received[0].Title, "测试主播") || !strings.Contains(received[0].Message, "https://live.bilibili.com/123") {
		t.Errorf("开播通知内容异常: %+v", received[0])
	}
	if !strings.Contains(received[1].Title, "录制完成") || !strings.Contains(received[1].Message, "test.flv") {
		t.Errorf("录制摘要内容异常: %+v", received[1])
	}
	if received[2].Title != "系统告警标题" || received[2].Message != "系统告警内容" {
		t.Errorf("系统告警内容异常: %+v", received[2])
	}
}
