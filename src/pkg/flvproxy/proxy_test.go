package flvproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 每个标签都带上自己的 PreviousTagSize，逐字节比较也会检查分段末尾是否完整。
func testFLV(video ...[]byte) []byte {
	b := []byte{'F', 'L', 'V', 1, 1, 0, 0, 0, 9, 0, 0, 0, 0}
	for i, data := range video {
		b = append(b, 9, 0, 0, byte(len(data)), 0, 0, byte(i), 0, 0, 0, 0)
		b = append(b, data...)
		b = binary.BigEndian.AppendUint32(b, uint32(11+len(data)))
	}
	return b
}

func startTestProxy(t *testing.T, handler http.HandlerFunc) *FLVProxy {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	return startTestProxyAt(t, upstream.URL)
}

func startTestProxyAt(t *testing.T, upstreamURL string) *FLVProxy {
	t.Helper()
	p, err := NewFLVProxy(upstreamURL, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Error("代理未退出")
		}
	})
	return p
}

func TestProxyDownloadRoute(t *testing.T) {
	remote := testFLV([]byte{0x17, 1, 0, 0, 0, 1})
	local := testFLV([]byte{0x17, 1, 0, 0, 0, 2})
	const upstream = "http://live.example.invalid/channel.flv"
	downloadProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != upstream {
			t.Errorf("下载代理收到不应转发的地址 %s", r.URL)
			http.Error(w, "地址错误", http.StatusBadGateway)
			return
		}
		_, _ = w.Write(remote)
	}))
	defer downloadProxy.Close()
	t.Setenv("ALL_PROXY", downloadProxy.URL)

	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(local)
	}))
	defer probe.Close()
	for _, tc := range []struct {
		name, url string
		want      []byte
	}{
		{"探测失败后通过下载代理连接直播源", upstream, remote},
		{"直接连接本机探测代理", probe.URL + "/stream", local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startTestProxyAt(t, tc.url)
			resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(p.LocalURL())
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestProxyTrailingTagSize(t *testing.T) {
	first := []byte{0x17, 1, 0, 0, 0, 1}
	data := testFLV(first, []byte{0x27, 1, 0, 0, 0, 2, 3})
	p := &FLVProxy{}
	for missing := 1; missing <= previousTagSize; missing++ {
		dst := httptest.NewRecorder()
		err := p.parseAndForward(bytes.NewReader(data[:len(data)-missing]), dst)
		require.NoError(t, err, "尾部缺少 %d 字节", missing)
		require.Equal(t, data, dst.Body.Bytes())
	}

	// 标签体本身截断时不能补造数据，只保留前一个完整标签。
	dst := httptest.NewRecorder()
	err := p.parseAndForward(bytes.NewReader(data[:len(data)-previousTagSize-1]), dst)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, testFLV(first), dst.Body.Bytes())
}

func TestProxyForwardAndSegment(t *testing.T) {
	header := []byte{0x17, 0, 0, 0, 0, 1, 100}
	changed := []byte{0x17, 0, 0, 0, 0, 1, 77}
	hevc := []byte{0x1c, 0, 0, 0, 0, 1, 100}
	key := []byte{0x17, 1, 0, 0, 0, 1}
	inter := []byte{0x27, 1, 0, 0, 0, 2}
	for _, tc := range []struct {
		name        string
		input, want []byte
	}{
		{"重复配置继续转发", testFLV(header, key, inter, header, key), testFLV(header, key, inter, header, key)},
		{"新配置不能混入旧段", testFLV(header, key, inter, changed, key), testFLV(header, key, inter)},
		{"编码切换即使配置字节相同也要分段", testFLV(header, key, hevc), testFLV(header, key)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(tc.input)
			})
			resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(p.LocalURL())
			require.NoError(t, err)
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSequenceHeaderIgnoresNonConfig(t *testing.T) {
	for _, body := range [][]byte{
		nil,
		{0x1c, 0, 0, 0, 0},
		{0x1c, 2, 0, 0, 0, 1},
		{0x5c, 0, 0, 0, 0, 1},
		{0x90, 'a', 'v', '0', '1', 1},
		{0x91, 'h', 'v', 'c', '1', 0, 0, 0, 1},
		{0x92, 'h', 'v', 'c', '1', 1},
	} {
		require.Zero(t, sequenceHeaderFormat(body), "%x", body)
	}
}

func TestProxyHEVCFormatChange(t *testing.T) {
	classic := []byte{0x1c, 0, 0, 0, 0, 1, 2}
	enhanced := []byte{0x90, 'h', 'v', 'c', '1', 1, 2}
	for _, tc := range []struct {
		name             string
		first, key, next []byte
	}{
		{"传统切换到增强型", classic, []byte{0x1c, 1, 0, 0, 0, 1}, enhanced},
		{"增强型切换到传统", enhanced, []byte{0x93, 'h', 'v', 'c', '1', 1}, classic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 即使两种封装的解码配置完全相同，也不能把新封装写进旧段。
			input := testFLV(tc.first, tc.key, tc.next)
			dst := httptest.NewRecorder()
			err := (&FLVProxy{}).parseAndForward(bytes.NewReader(input), dst)
			require.ErrorIs(t, err, ErrSegmentRequired)
			require.Equal(t, testFLV(tc.first, tc.key), dst.Body.Bytes())
		})
	}
}

func TestProxyHEVCConfigChange(t *testing.T) {
	for _, tc := range []struct {
		name        string
		header, key []byte
	}{
		{"传统 HEVC", []byte{0x1c, 0, 0, 0, 0, 1, 2}, []byte{0x1c, 1, 0, 0, 0, 1}},
		{"增强型 HEVC", []byte{0x90, 'h', 'v', 'c', '1', 1, 2}, []byte{0x93, 'h', 'v', 'c', '1', 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := bytes.Clone(tc.header)
			changed[len(changed)-1]++
			// 重连重发相同配置时继续录制，到配置真正改变时才结束。
			input := testFLV(tc.header, tc.key, tc.header, tc.key, changed, tc.key)
			dst := httptest.NewRecorder()
			err := (&FLVProxy{}).parseAndForward(bytes.NewReader(input), dst)
			require.ErrorIs(t, err, ErrSegmentRequired)
			require.Equal(t, testFLV(tc.header, tc.key, tc.header, tc.key), dst.Body.Bytes())
		})
	}
}

func TestProxyManualSegment(t *testing.T) {
	header := []byte{0x17, 0, 0, 0, 0, 1, 100}
	key := []byte{0x17, 1, 0, 0, 0, 1}
	inter := []byte{0x27, 1, 0, 0, 0, 2}
	prefix := testFLV(header, key)
	input := testFLV(header, key, inter, key, inter)
	resume := make(chan struct{})
	disconnected := make(chan struct{})
	p := startTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(disconnected)
		_, _ = w.Write(prefix)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-resume:
		}
		_, _ = w.Write(input[len(prefix):])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(p.LocalURL())
	require.NoError(t, err)
	defer resp.Body.Close()
	first := make([]byte, len(prefix))
	_, err = io.ReadFull(resp.Body, first)
	require.NoError(t, err)
	require.Equal(t, prefix, first)
	require.True(t, p.RequestSegment())
	close(resume)
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, testFLV(header, key, inter, key), append(first, rest...))
	require.False(t, p.IsPendingSegment())
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("分段后代理未释放上游连接")
	}
}

func TestProxyCloseCancelsUpstream(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	p := startTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(p.LocalURL())
		if err == nil {
			resp.Body.Close()
		}
	}()
	wait := func(ch <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal(message)
		}
	}
	wait(started, "代理未连接上游")
	require.NoError(t, p.Close())
	wait(stopped, "上游请求未取消")
	wait(done, "下载器连接未关闭")
}

func TestKeyframeExcludesSequenceHeaders(t *testing.T) {
	for _, tc := range []struct {
		data []byte
		key  bool
	}{
		{nil, false},
		{[]byte{0x17, 0, 0, 0, 0, 1}, false},
		{[]byte{0x17, 2, 0, 0, 0, 1}, false},
		{[]byte{0x1c, 1, 0, 0, 0, 1}, true},
		{[]byte{0x90, 'h', 'v', 'c', '1', 1}, false},
		{[]byte{0x91, 'h', 'v', 'c', '1', 0, 0, 0, 1}, true},
		{[]byte{0x93, 'h', 'v', 'c', '1', 1}, true},
		{[]byte{0xa3, 'h', 'v', 'c', '1', 1}, false},
	} {
		require.Equal(t, tc.key, isKeyframe(tc.data), "%x", tc.data)
	}
}
