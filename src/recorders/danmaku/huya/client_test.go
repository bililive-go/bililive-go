package huya

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestReconnectAfterRejectedSubscription(t *testing.T) {
	var attempts atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	chat := decodeHex(t, chatFrame)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		if attempts.Add(1) == 1 {
			conn.WriteMessage(websocket.BinaryMessage, command(cmdRegisterRsp, []byte{0, 1}))
		} else {
			conn.WriteMessage(websocket.BinaryMessage, command(cmdRegisterRsp, []byte{12}))
			conn.WriteMessage(websocket.BinaryMessage, chat)
		}
		conn.ReadMessage()
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	c := NewClient("123", logrus.NewEntry(logrus.New()))
	c.ServerURL = "ws" + strings.TrimPrefix(server.URL, "http")
	c.OnDanmaku = func(_, _ string, _ int) { cancel() }
	c.Run(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, int32(2), attempts.Load())
}

func TestCancelDuringWebSocketHandshake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// TCP 已连通，服务器迟迟没有返回 HTTP 101。停录时不能让字幕后处理一直等到握手超时。
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		cancel()
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	c := NewClient("123", logrus.NewEntry(logrus.New()))
	c.ServerURL = "ws" + strings.TrimPrefix(server.URL, "http")
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("取消录制未打断 WebSocket 握手")
	}
}
