package flvproxy

import (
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
	p, err := NewFLVProxy(upstream.URL, nil)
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

func TestProxyForwardAndSegment(t *testing.T) {
	header := []byte{0x17, 0, 0, 0, 0, 1, 100}
	changed := []byte{0x17, 0, 0, 0, 0, 1, 77}
	key := []byte{0x17, 1, 0, 0, 0, 1}
	inter := []byte{0x27, 1, 0, 0, 0, 2}
	for _, tc := range []struct {
		name        string
		input, want []byte
	}{
		{"重复配置继续转发", testFLV(header, key, inter, header, key), testFLV(header, key, inter, header, key)},
		{"新配置不能混入旧段", testFLV(header, key, inter, changed, key), testFLV(header, key, inter)},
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
