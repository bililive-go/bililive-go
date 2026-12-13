package huya

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

const (
	heartbeatInterval = 20 * time.Second
	readTimeout       = 60 * time.Second
	connectTimeout    = 10 * time.Second
)

// Client 在录制期间保持虎牙弹幕订阅，回调在读取消息的协程中串行执行。
type Client struct {
	presenterUID string
	ServerURL    string
	logger       *logrus.Entry
	OnDanmaku    func(username, content string, color int)
	OnGift       func(username, giftName string, num int)
}

func NewClient(presenterUID string, logger *logrus.Entry) *Client {
	return &Client{
		presenterUID: presenterUID,
		ServerURL:    "wss://cdnws.api.huya.com/",
		logger:       logger,
	}
}

// Run 在首次连接失败或中途掉线后退避重试，直到录制结束。
func (c *Client) Run(ctx context.Context) {
	const initialDelay = 3 * time.Second
	delay := initialDelay
	for ctx.Err() == nil {
		start := time.Now()
		err := c.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) >= readTimeout {
			delay = initialDelay
		}
		c.logger.WithError(err).Warnf("虎牙弹幕连接中断，%s 后重试", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(delay*2, time.Minute)
		}
	}
}

func (c *Client) connect(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = connectTimeout
	// gorilla 在 TCP 建连后会同步等待 HTTP 升级响应。用本轮连接的上下文
	// 关闭底层连接，确保停录也能中断握手、注册写入和后续的阻塞读取。
	dialer.NetDialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(dialCtx, network, addr)
		if err == nil {
			context.AfterFunc(ctx, func() { conn.Close() })
		}
		return conn, err
	}
	conn, _, err := dialer.DialContext(ctx, c.ServerURL, http.Header{"Origin": {"https://www.huya.com"}})
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetReadLimit(1 << 20)
	if err := writeFrame(conn, registerGroup(c.presenterUID)); err != nil {
		return err
	}

	go heartbeat(ctx, conn)

	deadline := time.Now().Add(connectTimeout)
	registered := false
	for ctx.Err() == nil {
		if registered {
			deadline = time.Now().Add(readTimeout)
		}
		conn.SetReadDeadline(deadline)
		typ, frame, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if typ != websocket.BinaryMessage {
			continue
		}
		kind, data, err := readCommand(frame)
		if err != nil {
			c.logger.WithError(err).Debug("忽略无效的虎牙弹幕帧")
			continue
		}
		if kind == cmdRegisterRsp {
			var code int32
			if err := codec.NewReader(data).ReadInt32(&code, 0, true); err != nil {
				return err
			}
			if code != 0 {
				return fmt.Errorf("虎牙弹幕订阅失败，返回码 %d", code)
			}
			registered = true
			c.logger.Info("虎牙弹幕订阅成功")
			continue
		}
		c.handlePush(kind, data)
	}
	return ctx.Err()
}

func writeFrame(conn *websocket.Conn, data []byte) error {
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteMessage(websocket.BinaryMessage, data)
}

func heartbeat(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	frame := command(cmdHeartbeat, nil)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if writeFrame(conn, frame) != nil {
				conn.Close()
				return
			}
		}
	}
}
