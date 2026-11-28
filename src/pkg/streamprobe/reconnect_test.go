package streamprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- FLV 测试数据 ----

type testTag struct {
	tagType uint8
	ts      uint32
	body    []byte
}

func (t testTag) bytes() []byte {
	b := []byte{t.tagType, byte(len(t.body) >> 16), byte(len(t.body) >> 8), byte(len(t.body)),
		byte(t.ts >> 16), byte(t.ts >> 8), byte(t.ts), byte(t.ts >> 24), 0, 0, 0}
	b = append(b, t.body...)
	return binary.BigEndian.AppendUint32(b, uint32(flvTagHeaderSize+len(t.body)))
}

func testFLVHeader() []byte {
	return []byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0}
}

func scriptTag() testTag {
	body := append([]byte{0x02, 0x00, 0x0a}, "onMetaData"...)
	body = append(body, 0x08, 0, 0, 0, 0, 0, 0, 0x09)
	return testTag{tagType: flvTagScript, body: body}
}

func videoConfigTag(ts uint32) testTag {
	return testTag{tagType: flvTagVideo, ts: ts, body: []byte{0x17, 0x00, 0, 0, 0, 0x01, 0x64, 0x00}}
}

func audioConfigTag(ts uint32) testTag {
	return testTag{tagType: flvTagAudio, ts: ts, body: []byte{0xAF, 0x00, 0x12, 0x10}}
}

// videoTag 的负载里带上 marker，便于在输出中认出每个 tag 来自哪条连接
func videoTag(ts uint32, key bool, marker byte) testTag {
	first := byte(0x27)
	if key {
		first = 0x17
	}
	return testTag{tagType: flvTagVideo, ts: ts, body: append([]byte{first, 0x01, 0, 0, 0}, bytes.Repeat([]byte{marker}, 32)...)}
}

func audioTag(ts uint32, marker byte) testTag {
	return testTag{tagType: flvTagAudio, ts: ts, body: append([]byte{0xAF, 0x01}, bytes.Repeat([]byte{marker}, 8)...)}
}

func flvStream(tags ...testTag) []byte {
	data := testFLVHeader()
	for _, t := range tags {
		data = append(data, t.bytes()...)
	}
	return data
}

// mediaTags 生成 n 组"视频 + 音频"，时间戳从 base 起每组递增 40ms
func mediaTags(base uint32, n int, marker byte) []testTag {
	tags := make([]testTag, 0, n*2)
	for i := 0; i < n; i++ {
		ts := base + uint32(i)*40
		tags = append(tags, videoTag(ts, i == 0, marker), audioTag(ts, marker))
	}
	return tags
}

// connectionStart 一条新连接开头的标准序列：script + 视频配置 + 音频配置
func connectionStart() []testTag {
	return []testTag{scriptTag(), videoConfigTag(0), audioConfigTag(0)}
}

// parseTestFLV 严格解析输出：必须只有一个文件头，每个 tag 完整且 PreviousTagSize 正确
func parseTestFLV(t *testing.T, data []byte) []testTag {
	t.Helper()
	head := testFLVHeader()
	if len(data) < len(head) || !bytes.Equal(data[:len(head)], head) {
		t.Fatalf("输出不是以 FLV 文件头开始: %x", data[:min(len(data), 16)])
	}
	data = data[len(head):]
	var tags []testTag
	for len(data) > 0 {
		if len(data) < flvTagHeaderSize {
			t.Fatalf("输出在 tag 头中途结束，剩余 %d 字节", len(data))
		}
		size := int(data[1])<<16 | int(data[2])<<8 | int(data[3])
		total := flvTagHeaderSize + size + flvPrevTagSizeLen
		if len(data) < total {
			t.Fatalf("输出在 tag 中途结束: 需要 %d 字节，剩余 %d", total, len(data))
		}
		if got := binary.BigEndian.Uint32(data[flvTagHeaderSize+size:]); got != uint32(flvTagHeaderSize+size) {
			t.Fatalf("PreviousTagSize 不匹配（tag 边界错位）: 得到 %d，期望 %d", got, flvTagHeaderSize+size)
		}
		tags = append(tags, testTag{
			tagType: data[0],
			ts:      uint32(flvTagTimestamp(data)),
			body:    append([]byte(nil), data[flvTagHeaderSize:flvTagHeaderSize+size]...),
		})
		data = data[total:]
	}
	return tags
}

func countTags(tags []testTag, tagType uint8) int {
	n := 0
	for _, t := range tags {
		if t.tagType == tagType {
			n++
		}
	}
	return n
}

// markerOf 返回媒体 tag 负载里的 marker；配置 tag 返回 0
func markerOf(t testTag) byte {
	if isFLVConfigTag(t.tagType, t.body) || t.tagType == flvTagScript {
		return 0
	}
	return t.body[len(t.body)-1]
}

// ---- flvSplicer ----

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestSplicer(out io.Writer) (*flvSplicer, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := newFLVSplicer(out)
	s.now = clock.now
	s.lastMediaAt = clock.t
	return s, clock
}

func TestFLVSplicerSplicesRestartedTimeline(t *testing.T) {
	var out bytes.Buffer
	s, clock := newTestSplicer(&out)

	first := flvStream(append(connectionStart(), mediaTags(0, 3, 'A')...)...)
	// 连接在一个 tag 的中途断开
	broken := append(append([]byte(nil), first...), videoTag(120, false, 'A').bytes()[:20]...)
	if err := s.relay(bytes.NewReader(broken)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("tag 中途断开应报告 ErrUnexpectedEOF，得到 %v", err)
	}
	if !bytes.Equal(out.Bytes(), first) {
		t.Fatal("首条连接的完整 tag 必须逐字节原样转发，且不能带上不完整的 tag")
	}

	// 断流 3 秒后重连；新连接的时间戳从 0 重新开始
	clock.t = clock.t.Add(3 * time.Second)
	second := flvStream(append(connectionStart(), mediaTags(0, 2, 'B')...)...)
	if err := s.relay(bytes.NewReader(second)); err != nil {
		t.Fatalf("在 tag 边界结束应视为正常结束，得到 %v", err)
	}

	tags := parseTestFLV(t, out.Bytes())
	if n := countTags(tags, flvTagScript); n != 1 {
		t.Fatalf("重连后的 script tag 应被丢弃，输出中有 %d 个", n)
	}
	// 首条连接：script + 2 个配置 + 6 个媒体 tag；之后是新连接的 2 个配置 + 4 个媒体 tag
	if len(tags) != 9+6 {
		t.Fatalf("tag 数量不符: %d", len(tags))
	}
	const lastTS = 80 // 首条连接最后一个媒体 tag 的时间戳
	wantTS := []uint32{lastTS, lastTS, lastTS + 3000, lastTS + 3000, lastTS + 3040, lastTS + 3040}
	for i, tag := range tags[9:] {
		if tag.ts != wantTS[i] {
			t.Errorf("接续的第 %d 个 tag 时间戳 = %d，期望 %d", i, tag.ts, wantTS[i])
		}
		if i >= 2 && markerOf(tag) != 'B' {
			t.Errorf("接续的第 %d 个 tag 不是来自新连接", i)
		}
	}
}

func TestFLVSplicerNormalizesAbsoluteTimeline(t *testing.T) {
	tests := []struct {
		name     string
		newBase  uint32 // 新连接媒体 tag 的起始时间戳
		gap      time.Duration
		wantBase uint32
	}{
		// CDN 使用绝对时间轴，且重连后从缓存的关键帧开始（时间戳回退）：必须保持单调递增
		{"时间戳回退", 1_000_000 - 1500, 2 * time.Second, 1_000_080 + 2000},
		// 新连接换了另一条时间轴（时间戳大幅跳变）：不能把跳变带进录像
		{"时间戳大幅前跳", 50_000_000, time.Second, 1_000_080 + 1000},
		// 重连几乎没有耗时：至少前进 1ms，保证严格晚于已转发内容
		{"瞬间重连", 0, 0, 1_000_080 + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			s, clock := newTestSplicer(&out)
			first := flvStream(append(connectionStart(), mediaTags(1_000_000, 3, 'A')...)...)
			if err := s.relay(bytes.NewReader(first[:len(first)-2])); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("得到 %v", err)
			}
			clock.t = clock.t.Add(tt.gap)
			second := flvStream(append(connectionStart(), mediaTags(tt.newBase, 2, 'B')...)...)
			if err := s.relay(bytes.NewReader(second)); err != nil {
				t.Fatal(err)
			}
			tags := parseTestFLV(t, out.Bytes())
			var got []uint32
			for _, tag := range tags {
				if markerOf(tag) == 'B' {
					got = append(got, tag.ts)
				}
			}
			want := []uint32{tt.wantBase, tt.wantBase, tt.wantBase + 40, tt.wantBase + 40}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("接续后的时间戳 = %v，期望 %v", got, want)
			}
		})
	}
}

// 首条连接一个媒体 tag 都没转发出去就断了：没有可接续的时间轴，新连接的时间戳保持不变
func TestFLVSplicerKeepsTimestampsWithoutPriorMedia(t *testing.T) {
	var out bytes.Buffer
	s, clock := newTestSplicer(&out)
	first := flvStream(connectionStart()...)
	if err := s.relay(bytes.NewReader(append(first, 9, 0, 0))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("得到 %v", err)
	}
	clock.t = clock.t.Add(5 * time.Second)
	second := flvStream(append(connectionStart(), mediaTags(777, 1, 'B')...)...)
	if err := s.relay(bytes.NewReader(second)); err != nil {
		t.Fatal(err)
	}
	tags := parseTestFLV(t, out.Bytes())
	last := tags[len(tags)-1]
	if markerOf(last) != 'B' || last.ts != 777 {
		t.Fatalf("时间戳被改写: %+v", last)
	}
}

// 流结束在最后一个 tag 的数据之后、缺少末尾的 PreviousTagSize：tag 本身完整，应补全后按正常结束处理，
// 而不是当成断流去重连。探测阶段读到流尾时就会出现这种输入。
func TestFLVSplicerCompletesMissingTrailingTagSize(t *testing.T) {
	var out bytes.Buffer
	s, _ := newTestSplicer(&out)
	stream := flvStream(append(connectionStart(), mediaTags(0, 2, 'A')...)...)
	if err := s.relay(bytes.NewReader(stream[:len(stream)-flvPrevTagSizeLen])); err != nil {
		t.Fatalf("应视为正常结束，得到 %v", err)
	}
	if !bytes.Equal(out.Bytes(), stream) {
		t.Fatal("最后一个 tag 应完整输出并补上 PreviousTagSize")
	}
	// 长度字段只读到一部分才是真正的截断
	s, _ = newTestSplicer(io.Discard)
	if err := s.relay(bytes.NewReader(stream[:len(stream)-2])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("PreviousTagSize 不完整应报告 ErrUnexpectedEOF，得到 %v", err)
	}
}

// 新连接开头的 script tag 被丢弃；进入正常转发后出现的 script tag 与首条连接一样照常转发
func TestFLVSplicerForwardsMidStreamScriptTag(t *testing.T) {
	var out bytes.Buffer
	s, clock := newTestSplicer(&out)
	first := flvStream(append(connectionStart(), mediaTags(0, 2, 'A')...)...)
	if err := s.relay(bytes.NewReader(first[:len(first)-2])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("得到 %v", err)
	}
	clock.t = clock.t.Add(time.Second)
	secondTags := append(connectionStart(), mediaTags(0, 1, 'B')...)
	secondTags = append(secondTags, scriptTag())
	secondTags = append(secondTags, mediaTags(40, 1, 'B')...)
	if err := s.relay(bytes.NewReader(flvStream(secondTags...))); err != nil {
		t.Fatal(err)
	}
	tags := parseTestFLV(t, out.Bytes())
	if n := countTags(tags, flvTagScript); n != 2 {
		t.Fatalf("script tag 数 = %d，期望 2（首条连接的 onMetaData + 新连接中途的那一个）", n)
	}
	assertMonotonicMedia(t, tags)
	// 中途的 script tag 落在当前进度上（断点处的 40ms + 断流的 1 秒之后），不能把时间轴拉回 0
	for _, tag := range tags[1:] {
		if tag.tagType == flvTagScript && tag.ts < 1040 {
			t.Fatalf("新连接中途的 script tag 时间戳 = %d，应不早于已转发的进度", tag.ts)
		}
	}
}

func TestFLVSplicerErrors(t *testing.T) {
	t.Run("新连接不是FLV", func(t *testing.T) {
		s, _ := newTestSplicer(io.Discard)
		if err := s.relay(bytes.NewReader([]byte("<html>error page</html>"))); !errors.Is(err, ErrNotFLV) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("文件头中途断开不算正常结束", func(t *testing.T) {
		s, _ := newTestSplicer(io.Discard)
		if err := s.relay(bytes.NewReader(nil)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("得到 %v", err)
		}
	})
	t.Run("下载器断开", func(t *testing.T) {
		s, _ := newTestSplicer(failingWriter{})
		err := s.relay(bytes.NewReader(flvStream(mediaTags(0, 1, 'A')...)))
		var de *downstreamError
		if !errors.As(err, &de) {
			t.Fatalf("写入失败应报告 downstreamError，得到 %v", err)
		}
	})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestIsFLVConfigTag(t *testing.T) {
	tests := []struct {
		name    string
		tagType uint8
		body    []byte
		want    bool
	}{
		{"AVC 配置", flvTagVideo, []byte{0x17, 0x00, 0, 0, 0}, true},
		{"AVC 关键帧", flvTagVideo, []byte{0x17, 0x01, 0, 0, 0}, false},
		{"传统 HEVC 配置", flvTagVideo, []byte{0x1C, 0x00, 0, 0, 0}, true},
		{"Enhanced 视频配置", flvTagVideo, []byte{0x90, 'h', 'v', 'c', '1'}, true},
		{"Enhanced 视频帧", flvTagVideo, []byte{0x91, 'h', 'v', 'c', '1'}, false},
		{"AAC 配置", flvTagAudio, []byte{0xAF, 0x00, 0x12, 0x10}, true},
		{"AAC 数据", flvTagAudio, []byte{0xAF, 0x01, 0x21}, false},
		{"MP3 数据", flvTagAudio, []byte{0x2F, 0x00, 0x00}, false},
		{"Enhanced 音频配置", flvTagAudio, []byte{0x90, 'O', 'p', 'u', 's'}, true},
		{"过短", flvTagVideo, []byte{0x17}, false},
	}
	for _, tt := range tests {
		if got := isFLVConfigTag(tt.tagType, tt.body); got != tt.want {
			t.Errorf("%s: 得到 %v，期望 %v", tt.name, got, tt.want)
		}
	}
}

func TestNewReconnectConfig(t *testing.T) {
	for _, tt := range []struct {
		timeout, stall, giveUp time.Duration
	}{
		{60 * time.Second, 30 * time.Second, 54 * time.Second},
		{20 * time.Second, 10 * time.Second, 18 * time.Second},
		{0, 30 * time.Second, 54 * time.Second},
	} {
		rc := NewReconnectConfig(tt.timeout)
		if rc.StallTimeout != tt.stall || rc.GiveUpAfter != tt.giveUp {
			t.Errorf("timeout=%v: 得到 %+v", tt.timeout, *rc)
		}
		if rc.GiveUpAfter <= rc.StallTimeout {
			t.Errorf("timeout=%v: 判定断流之后必须还留有重连时间: %+v", tt.timeout, *rc)
		}
	}
}

// ---- StreamProbe 端到端（真实 HTTP，上游为本地测试服务器）----

// fakeUpstream 按连接序号执行不同行为的"直播源"
type fakeUpstream struct {
	*httptest.Server
	requests atomic.Int32
	steps    []func(w http.ResponseWriter, r *http.Request)
}

func newFakeUpstream(t *testing.T, steps ...func(w http.ResponseWriter, r *http.Request)) *fakeUpstream {
	t.Helper()
	// 本地合成流只走回环连接，不受环境里代理变量的影响
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "")
	}
	u := &fakeUpstream{steps: steps}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(u.requests.Add(1))
		if n > len(u.steps) {
			http.NotFound(w, r)
			return
		}
		u.steps[n-1](w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

// sendThen 发送 data 后执行 then（nil 表示正常结束响应）
func sendThen(data []byte, then func(w http.ResponseWriter, r *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(data)
		w.(http.Flusher).Flush()
		if then != nil {
			then(w, r)
		}
	}
}

// abortConn 不发送分块结束标记直接断开连接，客户端读到的是异常中断而非正常 EOF
func abortConn(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func respondStatus(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func startTestProbe(t *testing.T, upstream *fakeUpstream, rc *ReconnectConfig) *StreamProbe {
	t.Helper()
	return startTestProbeAt(t, upstream, "/live/stream.flv", "", rc)
}

// startTestProbeAt 以指定的上游地址（路径 + 查询参数）和声明格式启动探测代理
func startTestProbeAt(t *testing.T, upstream *fakeUpstream, pathAndQuery, format string, rc *ReconnectConfig) *StreamProbe {
	t.Helper()
	u, err := url.Parse(upstream.URL + pathAndQuery)
	if err != nil {
		t.Fatal(err)
	}
	probe := New(Config{UpstreamURL: u, Format: format, Reconnect: rc})
	if err := probe.Start(context.Background()); err != nil {
		t.Fatalf("启动探测代理失败: %v", err)
	}
	t.Cleanup(probe.Stop)
	return probe
}

// readProbe 模拟下载器：从代理读完整条流
func readProbe(t *testing.T, probe *StreamProbe) []byte {
	t.Helper()
	resp, err := http.Get(probe.LocalURL().String())
	if err != nil {
		t.Fatalf("连接探测代理失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("探测代理返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("从探测代理读取失败（下载器不应看到异常中断）: %v", err)
	}
	return data
}

// longStream 足够长的一段流：超过探测阶段读取的 tag 数，保证断点落在"转发阶段"
func longStream(base uint32, marker byte) []byte {
	return flvStream(append(connectionStart(), mediaTags(base, maxProbeTags, marker)...)...)
}

func markers(tags []testTag) (a, b int) {
	for _, tag := range tags {
		switch markerOf(tag) {
		case 'A':
			a++
		case 'B':
			b++
		}
	}
	return
}

func assertMonotonicMedia(t *testing.T, tags []testTag) {
	t.Helper()
	var last uint32
	for i, tag := range tags {
		if markerOf(tag) == 0 {
			continue
		}
		if tag.ts < last {
			t.Fatalf("第 %d 个 tag 时间戳回退: %d < %d", i, tag.ts, last)
		}
		last = tag.ts
	}
}

func TestStreamProbeReconnectsAfterUpstreamAbort(t *testing.T) {
	first := longStream(0, 'A')
	partial := videoTag(9999, false, 'A').bytes()[:25]
	second := longStream(0, 'B')
	upstream := newFakeUpstream(t,
		sendThen(append(append([]byte(nil), first...), partial...), abortConn),
		sendThen(second, nil),
	)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 10 * time.Second})

	tags := parseTestFLV(t, readProbe(t, probe))
	if got := upstream.requests.Load(); got != 2 {
		t.Fatalf("上游请求数 = %d，期望 2（首次连接 + 一次重连）", got)
	}
	a, b := markers(tags)
	if a != maxProbeTags*2 || b != maxProbeTags*2 {
		t.Fatalf("两条连接的媒体 tag 都应完整出现在同一条输出流里: A=%d B=%d", a, b)
	}
	if n := countTags(tags, flvTagScript); n != 1 {
		t.Fatalf("script tag 数 = %d，期望 1", n)
	}
	assertMonotonicMedia(t, tags)
}

func TestStreamProbeDoesNotReconnectOnCleanEOF(t *testing.T) {
	first := longStream(0, 'A')
	upstream := newFakeUpstream(t, sendThen(first, nil), sendThen(longStream(0, 'B'), nil))
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 10 * time.Second})

	if data := readProbe(t, probe); !bytes.Equal(data, first) {
		t.Fatal("上游正常结束时输出应与上游逐字节一致")
	}
	if got := upstream.requests.Load(); got != 1 {
		t.Fatalf("直播正常结束后不应再连接上游，上游请求数 = %d", got)
	}
}

func TestStreamProbeStopsReconnectOnClientError(t *testing.T) {
	first := longStream(0, 'A')
	upstream := newFakeUpstream(t, sendThen(first, abortConn), respondStatus(http.StatusNotFound), sendThen(longStream(0, 'B'), nil))
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 30 * time.Second})

	start := time.Now()
	data := readProbe(t, probe)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("上游返回 404 后应立即结束，实际等待了 %v", elapsed)
	}
	if !bytes.Equal(data, first) {
		t.Fatal("输出应只包含首条连接的完整数据")
	}
	if got := upstream.requests.Load(); got != 2 {
		t.Fatalf("404 之后不应继续重试，上游请求数 = %d", got)
	}
}

func TestStreamProbeReconnectsOnStall(t *testing.T) {
	first := longStream(0, 'A')
	stalledConnClosed := make(chan struct{})
	upstream := newFakeUpstream(t,
		// 发完数据后既不发送也不断开，模拟网络切换后悄悄失效的连接
		sendThen(first, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			close(stalledConnClosed)
		}),
		sendThen(longStream(0, 'B'), nil),
	)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 200 * time.Millisecond, GiveUpAfter: 10 * time.Second})

	tags := parseTestFLV(t, readProbe(t, probe))
	a, b := markers(tags)
	if a != maxProbeTags*2 || b != maxProbeTags*2 {
		t.Fatalf("断流超时后应重连并接续: A=%d B=%d", a, b)
	}
	assertMonotonicMedia(t, tags)
	select {
	case <-stalledConnClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("判定断流后必须关闭旧的上游连接")
	}
}

func TestStreamProbeGivesUpReconnect(t *testing.T) {
	first := longStream(0, 'A')
	unavailable := respondStatus(http.StatusServiceUnavailable)
	upstream := newFakeUpstream(t, sendThen(first, abortConn), unavailable, unavailable, unavailable, unavailable, unavailable)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: time.Second, GiveUpAfter: 2500 * time.Millisecond})

	start := time.Now()
	data := readProbe(t, probe)
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("超过放弃时限后应结束转发，实际等待了 %v", elapsed)
	}
	if !bytes.Equal(data, first) {
		t.Fatal("输出应只包含首条连接的完整数据")
	}
	if got := upstream.requests.Load(); got < 3 {
		t.Fatalf("5xx 属于可恢复错误，放弃前应多次重试，上游请求数 = %d", got)
	}
}

func TestStreamProbeStopInterruptsReconnect(t *testing.T) {
	first := longStream(0, 'A')
	var steps []func(http.ResponseWriter, *http.Request)
	steps = append(steps, sendThen(first, abortConn))
	for i := 0; i < 100; i++ {
		steps = append(steps, respondStatus(http.StatusServiceUnavailable))
	}
	upstream := newFakeUpstream(t, steps...)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: time.Minute, GiveUpAfter: time.Minute})

	var wg sync.WaitGroup
	wg.Add(1)
	done := make(chan struct{})
	go func() {
		defer wg.Done()
		resp, err := http.Get(probe.LocalURL().String())
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		close(done)
	}()
	// 等代理进入重连循环
	deadline := time.Now().Add(5 * time.Second)
	for upstream.requests.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	probe.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("停止探测代理后，重连循环必须立即退出")
	}
	wg.Wait()
}

// 408（请求超时）与 429（临时限流）是暂时性的：留在退避重试流程里，恢复后继续接续同一条流
func TestStreamProbeRetriesTransientClientError(t *testing.T) {
	first := longStream(0, 'A')
	upstream := newFakeUpstream(t,
		sendThen(first, abortConn),
		respondStatus(http.StatusTooManyRequests),
		sendThen(longStream(0, 'B'), nil),
	)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 30 * time.Second})

	tags := parseTestFLV(t, readProbe(t, probe))
	if a, b := markers(tags); a != maxProbeTags*2 || b != maxProbeTags*2 {
		t.Fatalf("429 之后应继续重试并接续: A=%d B=%d", a, b)
	}
	if got := upstream.requests.Load(); got != 3 {
		t.Fatalf("上游请求数 = %d，期望 3（首次 + 429 + 重试成功）", got)
	}
}

func TestIsRetryableUpstreamStatus(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusRequestTimeout:      true,
		http.StatusTooManyRequests:     true,
		http.StatusInternalServerError: true,
		http.StatusBadGateway:          true,
		http.StatusServiceUnavailable:  true,
		http.StatusNoContent:           false, // 非 200 的 2xx/3xx 不是暂时性故障，交回录制器重新取流
		http.StatusFound:               false,
		http.StatusBadRequest:          false,
		http.StatusUnauthorized:        false,
		http.StatusForbidden:           false,
		http.StatusNotFound:            false,
		http.StatusGone:                false,
	} {
		if got := isRetryableUpstreamStatus(code); got != want {
			t.Errorf("HTTP %d: 得到 %v，期望 %v", code, got, want)
		}
	}
}

func TestLooksLikeFLV(t *testing.T) {
	tests := []struct {
		rawURL, format string
		want           bool
	}{
		{"https://cdn.example.com/live/123.flv?token=1", "", true},
		{"https://cdn.example.com/live/123.FLV", "", true},
		{"https://cdn.example.com/live/123?format=flv&token=1", "", true},
		{"https://cdn.example.com/live/123?token=1&FORMAT=FLV", "", true},
		{"https://cdn.example.com/live/123", "flv", true},
		{"https://cdn.example.com/live/123", " FLV ", true},
		{"https://cdn.example.com/live/123", "", false},
		{"https://cdn.example.com/live/123.m3u8", "hls", false},
		{"https://cdn.example.com/live/123?format=hls", "", false},
	}
	for _, tt := range tests {
		u, err := url.Parse(tt.rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := LooksLikeFLV(u, tt.format); got != tt.want {
			t.Errorf("LooksLikeFLV(%q, %q) = %v，期望 %v", tt.rawURL, tt.format, got, tt.want)
		}
	}
}

// 路径和 Content-Type 都看不出是 FLV 时，探测代理要认查询参数与声明格式：
// 否则这类流不会按 tag 转发，也就得不到断线重连。
func TestStreamProbeReconnectsHintedFLV(t *testing.T) {
	rc := &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 10 * time.Second}
	opaque := func(data []byte, then func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(data)
			w.(http.Flusher).Flush()
			if then != nil {
				then(w, r)
			}
		}
	}
	tests := []struct {
		name, pathAndQuery, format string
		wantReconnect              bool
	}{
		{"查询参数标明flv", "/live/stream?format=flv", "", true},
		{"流信息标明flv", "/live/stream", "flv", true},
		{"没有任何线索", "/live/stream", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := longStream(0, 'A')
			upstream := newFakeUpstream(t, opaque(first, abortConn), opaque(longStream(0, 'B'), nil))
			probe := startTestProbeAt(t, upstream, tt.pathAndQuery, tt.format, rc)

			resp, err := http.Get(probe.LocalURL().String())
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, _ := io.ReadAll(resp.Body)
			wantRequests := int32(1)
			if tt.wantReconnect {
				wantRequests = 2
				if _, b := markers(parseTestFLV(t, data)); b != maxProbeTags*2 {
					t.Fatalf("重连后的内容应接续在同一条流里，B=%d", b)
				}
			}
			if got := upstream.requests.Load(); got != wantRequests {
				t.Fatalf("上游请求数 = %d，期望 %d", got, wantRequests)
			}
		})
	}
}

// 被当作 FLV 交给探测代理、但实际内容不是 FLV（例如流信息标错了格式）：必须原样透传给下载器，
// 一个字节都不能少，也不能当成"可重连的中断"去反复连接上游。
func TestStreamProbePassesThroughNonFLVContent(t *testing.T) {
	payload := bytes.Repeat([]byte("this is definitely not an FLV stream. "), 64)
	opaque := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}
	tests := []struct {
		name, pathAndQuery, format string
		rc                         *ReconnectConfig
	}{
		{"开启重连且流信息误标为flv", "/live/stream", "flv", &ReconnectConfig{StallTimeout: 5 * time.Second, GiveUpAfter: 10 * time.Second}},
		{"未开启重连且路径带.flv", "/live/stream.flv", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := newFakeUpstream(t, opaque, opaque)
			probe := startTestProbeAt(t, upstream, tt.pathAndQuery, tt.format, tt.rc)
			if data := readProbe(t, probe); !bytes.Equal(data, payload) {
				t.Fatalf("非 FLV 内容应原样透传: 得到 %d 字节（开头 %q），期望 %d 字节", len(data), data[:min(len(data), 16)], len(payload))
			}
			if got := upstream.requests.Load(); got != 1 {
				t.Fatalf("非 FLV 内容不应触发重连，上游请求数 = %d", got)
			}
		})
	}
}

// 重连"连上了却一直没有数据"时，等待时间同样受放弃时限约束：
// 不能在重连之后再从头等一个完整的 StallTimeout，否则下载器会先于代理超时
func TestStreamProbeGiveUpBoundsSilentReconnect(t *testing.T) {
	first := longStream(0, 'A')
	hold := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	upstream := newFakeUpstream(t, sendThen(first, hold), sendThen(testFLVHeader(), hold), sendThen(testFLVHeader(), hold))
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: 1500 * time.Millisecond, GiveUpAfter: 1800 * time.Millisecond})

	start := time.Now()
	data := readProbe(t, probe)
	elapsed := time.Since(start)
	if !bytes.Equal(data, first) {
		t.Fatal("输出应只包含首条连接的完整数据")
	}
	// 1.5s 判定断流，重连后只剩 0.3s；若重连后又等满一个 StallTimeout 则要到 3s 才结束
	if elapsed < 1700*time.Millisecond || elapsed > 2700*time.Millisecond {
		t.Fatalf("应在放弃时限（1.8s）前后结束，实际 %v", elapsed)
	}
}

// 上游"能连上但立刻又断"时，重连必须受间隔约束，不能对直播源形成请求风暴
func TestStreamProbePacesRepeatedReconnects(t *testing.T) {
	first := longStream(0, 'A')
	// 每次重连都只返回文件头就异常断开
	flaky := sendThen(testFLVHeader(), abortConn)
	upstream := newFakeUpstream(t, sendThen(first, abortConn), flaky, flaky, flaky, flaky, flaky, flaky, flaky, flaky)
	probe := startTestProbe(t, upstream, &ReconnectConfig{StallTimeout: time.Second, GiveUpAfter: 2500 * time.Millisecond})

	if data := readProbe(t, probe); !bytes.Equal(data, first) {
		t.Fatal("输出应只包含首条连接的完整数据")
	}
	// 2.5 秒的放弃时限内：立即重连 1 次，之后间隔 1s、2s，最多再容纳 2 次
	if got := upstream.requests.Load(); got < 2 || got > 4 {
		t.Fatalf("上游请求数 = %d，重连间隔没有生效", got)
	}
}

// 未启用重连时保持原有行为：上游一断转发即结束，不会再次连接上游
func TestStreamProbeWithoutReconnectKeepsLegacyBehaviour(t *testing.T) {
	first := longStream(0, 'A')
	upstream := newFakeUpstream(t, sendThen(first, abortConn), sendThen(longStream(0, 'B'), nil))
	probe := startTestProbe(t, upstream, nil)

	resp, err := http.Get(probe.LocalURL().String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(data, first) {
		t.Fatal("输出应与首条连接的数据一致")
	}
	if got := upstream.requests.Load(); got != 1 {
		t.Fatalf("未启用重连时不应再次连接上游，上游请求数 = %d", got)
	}
}
