// Package flvproxy 提供 FLV 流透明代理功能
// 用于在 FFmpeg 录制时检测分段条件并主动断开连接
package flvproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	blog "github.com/bililive-go/bililive-go/src/log"
	"github.com/bililive-go/bililive-go/src/pkg/proxy"
)

// ErrSegmentRequired 表示已经到达分段位置，当前响应应正常结束。
var ErrSegmentRequired = errors.New("需要分段")

const (
	flvHeaderSize   = 9
	tagHeaderSize   = 11
	previousTagSize = 4
	videoTag        = 9
	codecAVC        = 7
	codecHEVC       = 12
	enhancedFlag    = 0x80
	frameCommand    = 5
)

// 默认最小分段间隔
const DefaultMinSegmentInterval = 10 * time.Second

// FLVProxy FLV 透明代理服务器
type FLVProxy struct {
	server      *http.Server
	listener    net.Listener
	port        int
	localURL    string
	upstreamURL string
	headers     map[string]string

	// GOP 边缘分段支持
	mu                 sync.Mutex
	pendingSegment     atomic.Bool // 待分段标志（等待下一个关键帧）
	lastSegmentAt      time.Time   // 上次分段时间
	minSegmentInterval time.Duration
}

// NewFLVProxy 创建新的 FLV 代理
func NewFLVProxy(upstreamURL string, headers map[string]string) (*FLVProxy, error) {
	// 在随机端口上监听
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to create listener: %w", err)
	}

	addr := listener.Addr().(*net.TCPAddr)
	p := &FLVProxy{
		listener:           listener,
		port:               addr.Port,
		localURL:           fmt.Sprintf("http://127.0.0.1:%d/stream.flv", addr.Port),
		upstreamURL:        upstreamURL,
		headers:            headers,
		minSegmentInterval: DefaultMinSegmentInterval,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stream.flv", p.handleStream)
	p.server = &http.Server{Handler: mux, ReadTimeout: 30 * time.Second}
	return p, nil
}

// RequestSegment 请求在下一个关键帧处分段
// 返回 true 表示请求已接受，false 表示距离上次分段时间过短
func (p *FLVProxy) RequestSegment() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	// 检查最小分段间隔
	if time.Since(p.lastSegmentAt) < p.minSegmentInterval {
		blog.GetLogger().Warnf("FLV 代理：分段请求被拒绝，距离上次分段仅 %.1f 秒（最小间隔 %.0f 秒）",
			time.Since(p.lastSegmentAt).Seconds(), p.minSegmentInterval.Seconds())
		return false
	}

	p.pendingSegment.Store(true)
	blog.GetLogger().Info("FLV 代理：已标记待分段，将在下一个关键帧处分段")
	return true
}

// IsPendingSegment 检查是否有待处理的分段请求
func (p *FLVProxy) IsPendingSegment() bool {
	return p.pendingSegment.Load()
}

// LocalURL 返回本地代理 URL（供 FFmpeg 使用）
func (p *FLVProxy) LocalURL() string {
	return p.localURL
}

// Port 返回代理端口
func (p *FLVProxy) Port() int {
	return p.port
}

// Serve 启动代理服务（阻塞）
func (p *FLVProxy) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer stop()
	err := p.server.Serve(p.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close 同时关闭监听和活动连接，取消正在等待上游数据的请求。
func (p *FLVProxy) Close() error {
	err := p.server.Close()
	// Close 可能早于 Serve，此时 server 还未接管监听器。
	_ = p.listener.Close()
	return err
}

// handleStream 处理来自 FFmpeg 的流请求
func (p *FLVProxy) handleStream(w http.ResponseWriter, r *http.Request) {
	// 连接上游
	req, err := http.NewRequestWithContext(r.Context(), "GET", p.upstreamURL, nil)
	if err != nil {
		http.Error(w, "Failed to create request", http.StatusInternalServerError)
		return
	}

	req.Header.Set("User-Agent", "Chrome/59.0.3071.115")
	for k, v := range p.headers {
		req.Header.Set(k, v)
	}

	// 通常上游是本机 StreamProbe，它已为外部请求应用下载代理。
	// 仅在回退到远端直播源时应用同一设置，避免把回环地址交给外部代理。
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	host := req.URL.Hostname()
	ip := net.ParseIP(host)
	isLocal := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
	if !isLocal {
		proxy.ApplyDownloadProxyToTransport(transport)
	}
	client := &http.Client{Transport: transport}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "Failed to connect upstream", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, resp.Status, resp.StatusCode)
		return
	}

	// 由 net/http 管理连接。分段时直接结束响应，让 FFmpeg 收到正常的 EOF 并写完文件。
	w.Header().Set("Content-Type", "video/x-flv")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "close")
	err = p.parseAndForward(resp.Body, w)
	if errors.Is(err, ErrSegmentRequired) {
		p.mu.Lock()
		p.lastSegmentAt = time.Now()
		p.pendingSegment.Store(false)
		p.mu.Unlock()
		blog.GetLogger().Info("FLV 代理检测到分段条件，结束当前录制文件")
	} else if err != nil && r.Context().Err() == nil {
		blog.GetLogger().Warnf("FLV 代理转发中断: %v", err)
	}
}

// parseAndForward 每次转发一个完整标签，包含末尾的 PreviousTagSize。
// 手动分段保留下一关键帧，编码参数变化则在新配置写入旧文件之前结束。
func (p *FLVProxy) parseAndForward(src io.Reader, dst http.ResponseWriter) error {
	r := bufio.NewReaderSize(src, 64<<10)
	var head [flvHeaderSize + previousTagSize]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	if string(head[:3]) != "FLV" || binary.BigEndian.Uint32(head[5:flvHeaderSize]) != flvHeaderSize {
		return errors.New("不支持的 FLV 文件头")
	}
	if _, err := dst.Write(head[:]); err != nil {
		return err
	}
	flusher := http.NewResponseController(dst)
	var configFormat byte
	var config, tag []byte
	var header [tagHeaderSize]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		size := int(header[1])<<16 | int(header[2])<<8 | int(header[3])
		total := len(header) + size + previousTagSize
		if cap(tag) < total {
			tag = make([]byte, total)
		}
		tag = tag[:total]
		copy(tag, header[:])
		body := tag[len(header) : len(header)+size]
		if _, err := io.ReadFull(r, body); err != nil {
			return err
		}
		// 标签体完整时，可重建尾部缺失或只读到一部分的 PreviousTagSize。
		_, tailErr := io.ReadFull(r, tag[total-previousTagSize:])
		if tailErr != nil {
			if !errors.Is(tailErr, io.EOF) && !errors.Is(tailErr, io.ErrUnexpectedEOF) {
				return tailErr
			}
			binary.BigEndian.PutUint32(tag[total-previousTagSize:], uint32(len(header)+size))
		}

		var split bool
		if header[0]&0x1f == videoTag {
			// 重连重发相同序列头时继续录制，编码、封装或解码配置变化时分段。
			if format := sequenceHeaderFormat(body); format != 0 {
				if config == nil {
					configFormat = format
					config = bytes.Clone(body[5:])
				} else if format != configFormat || !bytes.Equal(config, body[5:]) {
					return ErrSegmentRequired
				}
			}
			split = p.pendingSegment.Load() && isKeyframe(body)
		}
		if _, err := dst.Write(tag); err != nil {
			return err
		}
		if err := flusher.Flush(); err != nil {
			return err
		}
		if split {
			return ErrSegmentRequired
		}
		if tailErr != nil {
			return nil
		}
	}
}

// sequenceHeaderFormat 返回编码 ID 和增强型封装标志，用于区分解码配置相同的不同封装。
// 两种封装的配置都从第 6 字节开始，非序列头或无配置时返回 0。
func sequenceHeaderFormat(body []byte) byte {
	if len(body) <= 5 || (body[0]>>4)&7 == frameCommand {
		return 0
	}
	if body[0]&enhancedFlag != 0 {
		// Enhanced FLV 通过 SequenceStart 和 FourCC 标识 HEVC 配置。
		if body[0]&0x0f == 0 && string(body[1:5]) == "hvc1" {
			return enhancedFlag | codecHEVC
		}
		return 0
	}
	codec := body[0] & 0x0f
	if (codec == codecAVC || codec == codecHEVC) && body[1] == 0 {
		return codec
	}
	return 0
}

// isKeyframe 排除标为关键帧的解码配置和序列结束标签。
func isKeyframe(body []byte) bool {
	if len(body) <= 5 || (body[0]>>4)&7 != 1 {
		return false
	}
	if body[0]&enhancedFlag != 0 {
		// Enhanced FLV 的 CodedFrames 和 CodedFramesX。
		packet := body[0] & 0x0f
		return (packet == 1 && len(body) > 8) || packet == 3
	}
	codec := body[0] & 0x0f
	return (codec == codecAVC || codec == codecHEVC) && body[1] == 1
}
