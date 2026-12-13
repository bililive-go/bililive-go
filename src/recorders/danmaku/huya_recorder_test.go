package danmaku

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
)

func TestHuyaRecording(t *testing.T) {
	// 模拟虎牙订阅成功后推送一次礼物和一条弹幕，再保持静默，验证停止可以打断读操作。
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		return r.Header.Get("Origin") == "https://www.huya.com"
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, register, err := conn.ReadMessage()
		if err != nil || !strings.Contains(string(register), "chat:123") {
			t.Errorf("订阅请求错误: %x, %v", register, err)
			return
		}
		for _, s := range []string{
			"00111d0000010c",
			"00071d00002100051119652d000018000420033c4c56006603426f629012f61406e8998ee7b2ae",
			// 飘屏颜色显式为黑色，验证广播和字幕都保留零值。
			"00071d00002000051105782d0000170a0c1c2605416c6963650b1c2c360568656c6c6f6a0c0b",
		} {
			frame, _ := hex.DecodeString(s)
			if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				t.Error(err)
				return
			}
		}
		conn.ReadMessage()
	}))
	defer server.Close()

	for _, enabled := range []bool{true, false} {
		cfg := configs.GetDefaultDanmakuConfig()
		cfg.RecordHuyaGift = configs.BoolPtr(enabled)
		cfg.ShowUsername = configs.BoolPtr(enabled)
		output := filepath.Join(t.TempDir(), "虎牙.ass")
		rec := NewHuyaDanmakuRecorder("123", output, cfg, logrus.NewEntry(logrus.New()))
		rec.client.ServerURL = "ws" + strings.TrimPrefix(server.URL, "http")
		received := make(chan struct{})
		var events []string
		var color any
		rec.SetBroadcastCallback(func(kind, name, text string, extra map[string]interface{}) {
			events = append(events, kind+"/"+name+"/"+text)
			if kind == "danmaku" {
				color = extra["color"]
				close(received)
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		require.NoError(t, rec.Start(ctx))
		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatal("未收到虎牙弹幕")
		}

		var wg sync.WaitGroup
		wg.Go(rec.Stop)
		wg.Go(rec.Stop)
		cancel()
		wg.Wait()
		require.False(t, rec.IsRunning())
		require.Equal(t, len(events), rec.GetCount())
		data, err := os.ReadFile(output)
		require.NoError(t, err)
		require.Equal(t, 0, color)
		require.Contains(t, string(data), `{\c&H00000000&\3c&HFFFFFF&}`)
		if enabled {
			require.Equal(t, []string{"gift/Bob/虎粮", "danmaku/Alice/hello"}, events)
			require.Contains(t, string(data), "Bob 赠送 虎粮 x3")
			require.Contains(t, string(data), "Alice: hello")
		} else {
			require.Equal(t, []string{"danmaku//hello"}, events)
			require.NotContains(t, string(data), "虎粮")
			require.NotContains(t, string(data), "Alice")
		}
	}
}
