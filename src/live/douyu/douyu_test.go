package douyu

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/assert"

	"github.com/bililive-go/bililive-go/src/live/internal"
)

func TestGetEngineWithCryptoJSReturnsErrorAndCanRetry(t *testing.T) {
	var available atomic.Bool
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if !available.Load() {
			http.Error(writer, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = writer.Write([]byte(`var CryptoJS = {};`))
	}))
	defer server.Close()

	cryptoJSMu.Lock()
	previousScript := cryptoJS
	previousURLs := cryptoJSCDNURLs
	cryptoJS = nil
	cryptoJSCDNURLs = []string{server.URL}
	cryptoJSMu.Unlock()
	t.Cleanup(func() {
		cryptoJSMu.Lock()
		cryptoJS = previousScript
		cryptoJSCDNURLs = previousURLs
		cryptoJSMu.Unlock()
	})

	parsedURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("解析测试服务器 URL 失败: %v", err)
	}
	l := &Live{BaseLive: internal.NewBaseLive(parsedURL)}

	if _, err = l.getEngineWithCryptoJS(); err == nil {
		t.Fatal("所有 CryptoJS CDN 不可用时应返回错误，而不是 panic")
	}

	available.Store(true)
	if _, err = l.getEngineWithCryptoJS(); err != nil {
		t.Fatalf("CDN 恢复后应能重试成功: %v", err)
	}
	if _, err = l.getEngineWithCryptoJS(); err != nil {
		t.Fatalf("缓存的 CryptoJS 应可继续使用: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("成功后应使用缓存，期望 2 次请求，实际 %d 次", got)
	}
}

func TestLoadCryptoJSDoesNotHoldLockDuringNetworkIOAndDeduplicates(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var reqCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reqCount.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		http.Error(writer, "all down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	cryptoJSMu.Lock()
	previousScript := cryptoJS
	previousURLs := cryptoJSCDNURLs
	previousTimeout := cryptoJSRequestTimeout
	cryptoJS = nil
	cryptoJSCDNURLs = []string{server.URL}
	cryptoJSRequestTimeout = 5 * time.Second
	cryptoJSMu.Unlock()
	t.Cleanup(func() {
		cryptoJSMu.Lock()
		cryptoJS = previousScript
		cryptoJSCDNURLs = previousURLs
		cryptoJSRequestTimeout = previousTimeout
		cryptoJSMu.Unlock()
	})

	parsedURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("解析测试服务器 URL 失败: %v", err)
	}

	const workers = 5
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			l := &Live{BaseLive: internal.NewBaseLive(parsedURL)}
			_, errs[idx] = l.loadCryptoJS()
		}(i)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("等待发起 CryptoJS CDN 请求超时")
	}

	// 网络请求进行期间不应持有 cryptoJSMu，应能立即非阻塞获取写锁。
	if !cryptoJSMu.TryLock() {
		close(release)
		t.Fatal("loadCryptoJS 在网络 I/O 期间仍持有 cryptoJSMu")
	}
	cachedLen := len(cryptoJS)
	cryptoJSMu.Unlock()
	if cachedLen != 0 {
		close(release)
		t.Fatalf("网络请求尚未返回时缓存应仍为空，实际长度 %d", cachedLen)
	}

	// 留短窗口让所有并发 worker 都进入 singleflight，再释放响应。
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	for i, callErr := range errs {
		if callErr == nil {
			t.Fatalf("worker %d 应返回错误", i)
		}
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("并发下载应由 singleflight 合并为 1 次 CDN 请求，实际 %d 次", got)
	}
}

func TestLoadCryptoJSTimeoutFallsBackToNextCDN(t *testing.T) {
	slowDone := make(chan struct{})
	slowServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-slowDone:
		}
	}))
	defer func() {
		close(slowDone)
		slowServer.Close()
	}()

	fastServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`var CryptoJS = { ok: true };`))
	}))
	defer fastServer.Close()

	cryptoJSMu.Lock()
	previousScript := cryptoJS
	previousURLs := cryptoJSCDNURLs
	previousTimeout := cryptoJSRequestTimeout
	cryptoJS = nil
	cryptoJSCDNURLs = []string{slowServer.URL, fastServer.URL}
	cryptoJSRequestTimeout = 150 * time.Millisecond
	cryptoJSMu.Unlock()
	t.Cleanup(func() {
		cryptoJSMu.Lock()
		cryptoJS = previousScript
		cryptoJSCDNURLs = previousURLs
		cryptoJSRequestTimeout = previousTimeout
		cryptoJSMu.Unlock()
	})

	parsedURL, err := url.Parse(fastServer.URL)
	if err != nil {
		t.Fatalf("解析测试服务器 URL 失败: %v", err)
	}
	l := &Live{BaseLive: internal.NewBaseLive(parsedURL)}

	start := time.Now()
	script, err := l.loadCryptoJS()
	if err != nil {
		t.Fatalf("首个 CDN 超时后应自动降级到第二个 CDN，实际错误: %v", err)
	}
	if string(script) != `var CryptoJS = { ok: true };` {
		t.Fatalf("返回脚本内容不符: %q", string(script))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时降级耗时过长: %v", elapsed)
	}
}

func TestParseSignQuery(t *testing.T) {
	t.Run("正常签名查询串", func(t *testing.T) {
		got, err := parseSignQuery("v=22012026&did=abc123&tt=1700000000&sign=deadbeef")
		if err != nil {
			t.Fatalf("合法签名串不应报错: %v", err)
		}
		if got["v"] != "22012026" || got["did"] != "abc123" || got["sign"] != "deadbeef" {
			t.Fatalf("签名结果解析不符: %#v", got)
		}
		if got["iar"] != "0" || got["ive"] != "0" || got["rate"] != "0" {
			t.Fatalf("默认参数缺失: %#v", got)
		}
	})

	for _, raw := range []string{
		"",
		"&",
		"undefined",
		"ReferenceError: CryptoJS is not defined",
		"v=1&broken_segment",
		"=onlyvalue",
	} {
		t.Run("异常结果不触发panic_"+raw, func(t *testing.T) {
			got, err := parseSignQuery(raw)
			if err == nil {
				t.Fatalf("异常签名串 %q 应返回错误，实际得到: %#v", raw, got)
			}
		})
	}
}

type douyuRoundTripFunc func(*http.Request) (*http.Response, error)

func (f douyuRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestConcurrentRoomIDResolutionNoDataRace(t *testing.T) {
	parsedURL, err := url.Parse("https://www.douyu.com/aliasroom")
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}
	l := &Live{BaseLive: internal.NewBaseLive(parsedURL)}

	var pageCalls atomic.Int32
	pageStarted := make(chan struct{}, 1)
	releasePage := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releasePage) })
	}

	l.RequestSession = requests.NewSession(&http.Client{
		Transport: douyuRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://www.douyu.com/aliasroom":
				if pageCalls.Add(1) == 1 {
					pageStarted <- struct{}{}
				}
				<-releasePage
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`<html>$ROOM.room_id = 654321;</html>`)),
				}, nil
			case liveInfoUrl + "/654321":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"room":{"owner_name":"斗鱼主播","room_name":"斗鱼标题","show_status":1,"videoLoop":0}}`)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected url: %s", req.URL.String())
			}
		}),
	})

	var ready sync.WaitGroup
	var wg sync.WaitGroup
	defer func() {
		release()
		wg.Wait()
	}()

	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		ready.Add(2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			info, err := l.GetInfo()
			if !assert.NoError(t, err) || !assert.NotNil(t, info) {
				return
			}
			assert.Equal(t, "斗鱼主播", info.HostName)
			assert.Equal(t, "斗鱼标题", info.RoomName)
			assert.Equal(t, "douyu/654321", info.CustomLiveId)
			assert.True(t, info.Status)
		}()
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			_ = l.GetRoomID()
		}()
	}

	ready.Wait()
	close(start)

	select {
	case <-pageStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("等待斗鱼页面请求超时")
	}

	lockDone := make(chan struct{})
	var cachedRoomID string
	go func() {
		l.roomIDMu.Lock()
		cachedRoomID = l.roomID
		l.roomIDMu.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
		assert.Empty(t, cachedRoomID)
	case <-time.After(time.Second):
		t.Fatal("斗鱼 roomID 网络请求期间不应持有 roomIDMu")
	}

	release()
	wg.Wait()

	assert.Equal(t, "654321", l.GetRoomID())
	assert.Equal(t, int32(1), pageCalls.Load(), "并发首次解析 roomID 应由 singleflight 合并为 1 次页面请求")
}
