package douyu

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
