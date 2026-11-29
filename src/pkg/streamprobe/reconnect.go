package streamprobe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// flvTagHeaderSize FLV tag 头长度：TagType(1) + DataSize(3) + Timestamp(3) + TimestampExtended(1) + StreamID(3)
	flvTagHeaderSize = 11
	// flvPrevTagSizeLen 每个 tag 之后的 PreviousTagSize 字段长度
	flvPrevTagSizeLen = 4

	// audioFormatExHeader Enhanced FLV 音频的 SoundFormat 取值，此时低 4 位为 AudioPacketType
	audioFormatExHeader uint8 = 9
	// aacSeqHeader AACPacketType：AAC sequence header
	aacSeqHeader uint8 = 0

	// defaultDownloaderTimeout 下载器读超时未配置（<= 0）时用于推导重连参数的基准
	defaultDownloaderTimeout = 60 * time.Second
	// reconnectRetryInterval 两次重连尝试之间的最小间隔；连续失败时按次数线性增加
	reconnectRetryInterval = time.Second
	// maxReconnectRetryInterval 重连间隔的上限：网络恢复后最迟这么久就能接上
	maxReconnectRetryInterval = 5 * time.Second
	// reconnectAttemptTimeout 单次重连尝试（建立连接并收到响应头）的最长耗时
	reconnectAttemptTimeout = 10 * time.Second
)

// ReconnectConfig 上游断线重连配置。
//
// 启用后，探测代理以 FLV tag 为单位转发数据；上游连接异常中断（读取出错，或长时间读不到数据）时，
// 代理重新连接上游，并把新连接的数据接续在已转发内容之后：丢弃新连接的 FLV 文件头与脚本数据、
// 改写时间戳。下载器看到的始终是同一条连续的 FLV 流，因此不会结束当前文件。
//
// 不能把重连交给下载器自己做（如 FFmpeg 的 -reconnect）：
//   - 下载器连接的是本地代理，它的重连到不了真正的直播源；
//   - 即使直连，重连后读到的是带新文件头、时间戳另起的 FLV。FFmpeg 8.x 的 FLV 解复用器遇到这种
//     拼接流会把时间戳算坏（libavformat/flvdec.c 的 last_ts 恒为 AV_NOPTS_VALUE），随后封装报错退出。
type ReconnectConfig struct {
	// StallTimeout 上游连续这么久读不到任何数据即判定为断流，主动断开并重连。
	StallTimeout time.Duration
	// GiveUpAfter 自最后一次转发音视频数据起，超过这么久仍未恢复就放弃重连，按上游结束处理。
	// 应小于下载器自身的读超时（FFmpeg 的 -rw_timeout），否则下载器会先于代理放弃。
	GiveUpAfter time.Duration
}

// NewReconnectConfig 按下载器的读超时推导重连参数。
//
// downloaderTimeout 是下载器等待数据的最长时间（FFmpeg 的 -rw_timeout），<= 0 时按 60 秒处理。
// 前一半时间留给上游连接自行恢复（短暂抖动时 TCP 重传即可续上，不丢数据，也避免主播短暂断流时
// 过早放弃一条仍被 CDN 保持着的连接），之后到下载器超时之前的时间用于重连。
func NewReconnectConfig(downloaderTimeout time.Duration) *ReconnectConfig {
	if downloaderTimeout <= 0 {
		downloaderTimeout = defaultDownloaderTimeout
	}
	return &ReconnectConfig{
		StallTimeout: downloaderTimeout / 2,
		GiveUpAfter:  downloaderTimeout / 10 * 9,
	}
}

// normalized 返回补全了缺省值的配置副本
func (c ReconnectConfig) normalized() ReconnectConfig {
	def := NewReconnectConfig(0)
	if c.StallTimeout <= 0 {
		c.StallTimeout = def.StallTimeout
	}
	if c.GiveUpAfter <= 0 {
		c.GiveUpAfter = def.GiveUpAfter
	}
	return c
}

// UpstreamStatusError 上游返回了非 200 的 HTTP 状态码
type UpstreamStatusError struct {
	StatusCode int
}

func (e *UpstreamStatusError) Error() string {
	return fmt.Sprintf("上游返回 HTTP %d", e.StatusCode)
}

// downstreamError 标记写入下载器失败（下载器已断开），与上游读取错误区分开：前者不应触发重连
type downstreamError struct {
	err error
}

func (e *downstreamError) Error() string { return "写入下载器失败: " + e.err.Error() }
func (e *downstreamError) Unwrap() error { return e.err }

// flvSplicer 把先后多条上游连接的 FLV 数据拼接成一条连续的 FLV 流。
//
// 首条连接原样转发（逐字节一致）；之后的每条连接：
//   - 丢弃 FLV 文件头和开头的 script tag（onMetaData 描述的是新连接自己的时间轴，
//     对已在录制的下载器无意义）；
//   - 改写时间戳，使其接在已转发内容之后，并保留断流期间流逝的真实时长，
//     这样录像时间轴与弹幕等按墙上时钟记录的内容仍然对得上。
//
// 只转发完整的 tag，连接中断时不完整的那个 tag 被直接丢弃，下游永远停在 tag 边界上。
type flvSplicer struct {
	out io.Writer
	now func() time.Time

	headerSent bool // 是否已向下游发送过 FLV 文件头

	lastTS      int64     // 已转发音视频数据的最大时间戳（毫秒）
	hasMedia    bool      // 是否已转发过音视频数据
	lastMediaAt time.Time // 最近一次转发音视频数据的时刻；尚未转发过时为创建时刻

	// 当前连接的时间戳换算，仅接续的连接使用
	splicing    bool
	offsetKnown bool
	offset      int64
	floor       int64 // 接续点：改写后的时间戳不得早于它

	buf []byte
}

func newFLVSplicer(out io.Writer) *flvSplicer {
	return &flvSplicer{out: out, now: time.Now, lastMediaAt: time.Now()}
}

// relay 转发一条上游连接的全部数据。
//
// 返回 nil 表示上游恰好在 tag 边界正常关闭（直播结束）；返回 *downstreamError 表示下载器已断开；
// 其余错误均表示上游异常中断（包括在 tag 中途遇到 EOF），调用方可据此重连。
func (s *flvSplicer) relay(src io.Reader) error {
	br := bufio.NewReaderSize(src, 64*1024)

	// FLV 文件头（9 字节）+ PreviousTagSize0（4 字节）
	var head [flvHeaderSize + flvPrevTagSizeLen]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return noEOF(err)
	}
	if head[0] != 'F' || head[1] != 'L' || head[2] != 'V' {
		return ErrNotFLV
	}
	if !s.headerSent {
		if err := s.write(head[:]); err != nil {
			return err
		}
		s.headerSent = true
	} else {
		s.splicing = true
		s.offsetKnown = false
		s.floor = s.lastTS
	}

	for {
		var th [flvTagHeaderSize]byte
		if _, err := io.ReadFull(br, th[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		dataSize := int(th[1])<<16 | int(th[2])<<8 | int(th[3])
		total := flvTagHeaderSize + dataSize + flvPrevTagSizeLen
		if cap(s.buf) < total {
			s.buf = make([]byte, total)
		}
		tag := s.buf[:total]
		copy(tag, th[:])
		trailer := tag[flvTagHeaderSize+dataSize:]
		if _, err := io.ReadFull(br, tag[flvTagHeaderSize:flvTagHeaderSize+dataSize]); err != nil {
			return noEOF(err)
		}
		ended := false
		if n, err := io.ReadFull(br, trailer); err != nil {
			if n != 0 || !errors.Is(err, io.EOF) {
				return noEOF(err)
			}
			// 流恰好结束在 tag 数据之后、缺少末尾的 PreviousTagSize（探测阶段读到流尾时就会把它消耗掉）：
			// 这个 tag 本身是完整的，补上长度字段后按正常结束处理
			binary.BigEndian.PutUint32(trailer, uint32(flvTagHeaderSize+dataSize))
			ended = true
		}
		if err := s.forward(tag, dataSize); err != nil {
			return err
		}
		if ended {
			return nil
		}
	}
}

// forward 转发一个完整的 tag（tag 头 + 数据 + PreviousTagSize）
func (s *flvSplicer) forward(tag []byte, dataSize int) error {
	tagType := tag[0] & 0x1F
	body := tag[flvTagHeaderSize : flvTagHeaderSize+dataSize]
	isMedia := (tagType == flvTagAudio || tagType == flvTagVideo) && len(body) > 0 && !isFLVConfigTag(tagType, body)

	ts := flvTagTimestamp(tag)
	if s.splicing {
		if tagType == flvTagScript && !s.offsetKnown {
			return nil
		}
		if isMedia {
			if !s.offsetKnown {
				// 首条连接一个音视频 tag 都没转发出去就断了时，没有可接续的时间轴，保持原时间戳即可
				if s.hasMedia {
					gap := s.now().Sub(s.lastMediaAt).Milliseconds()
					if gap < 1 {
						gap = 1
					}
					s.offset = s.lastTS + gap - ts
				}
				s.offsetKnown = true
			}
			ts += s.offset
			if ts < s.floor {
				ts = s.floor
			}
		} else {
			// 编解码配置等非媒体 tag 的时间戳通常恒为 0，不参与时间轴推算，直接落在当前进度上
			ts = s.lastTS
		}
		putFLVTagTimestamp(tag, ts)
	}

	if err := s.write(tag); err != nil {
		return err
	}
	if isMedia {
		if !s.hasMedia || ts > s.lastTS {
			s.lastTS = ts
		}
		s.hasMedia = true
		s.lastMediaAt = s.now()
	}
	return nil
}

func (s *flvSplicer) write(b []byte) error {
	if _, err := s.out.Write(b); err != nil {
		return &downstreamError{err: err}
	}
	return nil
}

// noEOF 把"读到一半遇到 EOF"统一成 io.ErrUnexpectedEOF，避免被当成正常结束
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// isFLVConfigTag 判断音视频 tag 是否为编解码配置（sequence header）。
// 这类 tag 的时间戳通常恒为 0（即使媒体数据用的是很大的绝对时间戳），不能用来推算时间轴。
func isFLVConfigTag(tagType uint8, body []byte) bool {
	if len(body) < 2 {
		return false
	}
	switch tagType {
	case flvTagVideo:
		if body[0]&0x80 != 0 {
			// Enhanced FLV：低 4 位为 PacketType
			return body[0]&0x0F == enhancedPacketTypeSequenceStart
		}
		codecID := body[0] & 0x0F
		return (codecID == codecAVC || codecID == codecHEVC) && body[1] == avcSeqHeader
	case flvTagAudio:
		soundFormat := body[0] >> 4
		if soundFormat == audioFormatExHeader {
			return body[0]&0x0F == enhancedPacketTypeSequenceStart
		}
		return soundFormat == audioCodecAAC && body[1] == aacSeqHeader
	}
	return false
}

// flvTagTimestamp 读取 tag 头中的时间戳（毫秒）：低 24 位在前，扩展的高 8 位在后
func flvTagTimestamp(tag []byte) int64 {
	return int64(uint32(tag[4])<<16 | uint32(tag[5])<<8 | uint32(tag[6]) | uint32(tag[7])<<24)
}

// putFLVTagTimestamp 改写 tag 头中的时间戳
func putFLVTagTimestamp(tag []byte, ts int64) {
	v := uint32(ts)
	tag[4] = byte(v >> 16)
	tag[5] = byte(v >> 8)
	tag[6] = byte(v)
	tag[7] = byte(v >> 24)
}

// upstreamConn 一条上游连接
type upstreamConn struct {
	body      io.ReadCloser
	cancel    context.CancelFunc // 首条连接由 Start 建立、绑定在代理的生命周期上，没有独立的 cancel
	closeOnce sync.Once
}

// close 中止连接；可被多个 goroutine 重复调用，正在阻塞的 Read 会立即返回错误
func (c *upstreamConn) close() {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.body.Close()
	})
}

// stallReader 只在"等待上游数据"期间计时。
// 不能用一个贯穿始终的定时器：向下载器写数据被背压阻塞（如 FFmpeg 以 -re 按原速读取）不代表上游断流。
type stallReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout func() time.Duration // 本次读取最多等多久
	waited  time.Duration        // 最近一次读取使用的时限，仅用于日志
}

func (s *stallReader) Read(p []byte) (int, error) {
	s.waited = s.timeout()
	s.timer.Reset(s.waited)
	n, err := s.r.Read(p)
	s.timer.Stop()
	return n, err
}

// flushWriter 每次写入后立即刷新，保证完整的 tag 及时送达下载器
type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if err == nil && fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

// reconnectPacing 一次转发会话内的重连节奏。
// 跨多次断流累计：上游"能连上但随即又断"时也必须受间隔约束，不能对直播源形成请求风暴。
type reconnectPacing struct {
	lastDial time.Time
	failures int // 连续未成功的次数；"连上了但没有转发出任何音视频数据"同样算未成功
}

// interval 下一次尝试与上一次尝试之间应保持的间隔：1s、2s、……，上限 5s
func (rp *reconnectPacing) interval() time.Duration {
	d := time.Duration(rp.failures) * reconnectRetryInterval
	if d < reconnectRetryInterval {
		d = reconnectRetryInterval
	}
	if d > maxReconnectRetryInterval {
		d = maxReconnectRetryInterval
	}
	return d
}

// serveSpliced 以可重连的方式向下载器转发 FLV 流
func (p *StreamProbe) serveSpliced(w http.ResponseWriter, r *http.Request, buffered []byte) {
	rc := p.config.Reconnect.normalized()

	// 下载器断开或探测代理被停止时结束会话
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()

	flusher, _ := w.(http.Flusher)
	splicer := newFLVSplicer(&flushWriter{w: w, f: flusher})

	// 首条连接：探测阶段已读出的数据 + Start 建立的上游连接
	conn := &upstreamConn{body: p.upstreamBody}
	src := io.MultiReader(bytes.NewReader(buffered), conn.body)
	var pacing reconnectPacing
	for {
		mediaAt := splicer.lastMediaAt
		err := p.relayConn(ctx, splicer, conn, src, rc)
		if ctx.Err() != nil || err == nil {
			// 下载器已断开 / 代理被停止 / 上游正常结束（直播结束）
			return
		}
		var de *downstreamError
		if errors.As(err, &de) {
			return
		}
		if !splicer.lastMediaAt.Equal(mediaAt) {
			// 这条连接转发过音视频数据，说明之前的重连确实恢复了，退避从头开始
			pacing.failures = 0
		}

		p.logWarnf("上游直播流中断，尝试重连: %v", err)
		if conn = p.reconnectUpstream(ctx, splicer, rc, &pacing); conn == nil {
			return
		}
		src = conn.body
	}
}

// relayConn 转发一条上游连接直到它结束，并保证返回时该连接已关闭
func (p *StreamProbe) relayConn(ctx context.Context, splicer *flvSplicer, conn *upstreamConn, src io.Reader, rc ReconnectConfig) error {
	defer conn.close()
	stop := context.AfterFunc(ctx, conn.close)
	defer stop()

	var stalled atomic.Bool
	watchdog := time.AfterFunc(rc.StallTimeout, func() {
		stalled.Store(true)
		conn.close()
	})
	// 创建后先停掉：只在 stallReader 等待上游数据期间计时，首次读取之前的任何停顿都不算断流
	watchdog.Stop()
	defer watchdog.Stop()

	reader := &stallReader{r: src, timer: watchdog, timeout: func() time.Duration {
		// 平时等 StallTimeout；刚重连上、还没有新的音视频数据时，只等放弃时限里剩下的时间，
		// 保证"连上了却一直没数据"也会在下载器超时之前收场
		timeout := rc.StallTimeout
		if remaining := rc.GiveUpAfter - time.Since(splicer.lastMediaAt); remaining < timeout {
			timeout = remaining
		}
		if timeout < time.Millisecond {
			timeout = time.Millisecond
		}
		return timeout
	}}
	err := splicer.relay(reader)
	if err != nil && stalled.Load() {
		var de *downstreamError
		if !errors.As(err, &de) {
			return fmt.Errorf("上游超过 %v 没有数据", reader.waited.Round(time.Millisecond))
		}
	}
	return err
}

// reconnectUpstream 重新连接上游，直到成功、确认无法恢复或超过放弃时限。无法恢复时返回 nil。
func (p *StreamProbe) reconnectUpstream(ctx context.Context, splicer *flvSplicer, rc ReconnectConfig, pacing *reconnectPacing) *upstreamConn {
	for {
		remaining := rc.GiveUpAfter - time.Since(splicer.lastMediaAt)
		wait := pacing.interval() - time.Since(pacing.lastDial)
		if wait < 0 {
			wait = 0
		}
		if remaining <= wait {
			p.logWarnf("上游直播流超过 %v 未能恢复，放弃重连", rc.GiveUpAfter)
			return nil
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			remaining -= wait
		}
		timeout := reconnectAttemptTimeout
		if remaining < timeout {
			timeout = remaining
		}

		pacing.lastDial = time.Now()
		pacing.failures++
		conn, err := p.dialUpstream(ctx, timeout)
		if err == nil {
			p.logInfof("已重新连接上游直播流（第 %d 次尝试），继续写入当前文件", pacing.failures)
			return conn
		}
		if ctx.Err() != nil {
			return nil
		}
		var se *UpstreamStatusError
		if errors.As(err, &se) && !isRetryableUpstreamStatus(se.StatusCode) {
			// 直播已结束或流地址已失效，再试也不会成功；交回录制器重新取流
			p.logInfof("重连上游返回 HTTP %d（直播已结束或流地址已失效），停止重连", se.StatusCode)
			return nil
		}
		p.logDebugf("第 %d 次重连上游失败: %v", pacing.failures, err)
	}
}

// isRetryableUpstreamStatus 判断上游返回的非 200 状态码是否值得继续重试。
// 只有明确属于暂时性故障的才重试：5xx、408（请求超时）和 429（临时限流）。
// 其余一律停止并交回录制器重新取流：404、403、410 等说明直播已结束或流地址已失效；
// 非 200 的 2xx/3xx 也不是"过一会儿就好"的信号，换一个新取到的地址比原地重试更可靠。
func isRetryableUpstreamStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// dialUpstream 建立一条新的上游连接，timeout 限制的是"建立连接并收到响应头"的耗时
func (p *StreamProbe) dialUpstream(ctx context.Context, timeout time.Duration) (*upstreamConn, error) {
	connCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(timeout, cancel)
	resp, err := p.openUpstream(connCtx)
	// 无论成败都立即停掉定时器；Stop 返回 false 说明超时回调已经触发
	timedOut := !timer.Stop()
	if err == nil && timedOut {
		// 这条连接已被取消，不能再用
		resp.Body.Close()
		err = fmt.Errorf("连接上游超时（%v）", timeout)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &upstreamConn{body: resp.Body, cancel: cancel}, nil
}

func (p *StreamProbe) logInfof(format string, args ...interface{}) {
	if p.config.Logger != nil {
		p.config.Logger.Infof(format, args...)
	}
}

func (p *StreamProbe) logWarnf(format string, args ...interface{}) {
	if p.config.Logger != nil {
		p.config.Logger.Warnf(format, args...)
	}
}

func (p *StreamProbe) logDebugf(format string, args ...interface{}) {
	if p.config.Logger != nil {
		p.config.Logger.Debugf(format, args...)
	}
}
