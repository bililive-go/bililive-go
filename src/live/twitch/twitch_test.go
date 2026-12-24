package twitch

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/live"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestLive(t *testing.T, rawURL string, rt roundTripFunc) *Live {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	built, err := (&builder{}).Build(parsed)
	require.NoError(t, err)
	l := built.(*Live)
	l.RequestSession = requests.NewSession(&http.Client{Transport: rt})
	return l
}

func TestInvalidRoomURLsAndEmptyUsersDoNotPanic(t *testing.T) {
	for _, rawURL := range []string{
		"https://www.twitch.tv",
		"https://www.twitch.tv/",
		"https://www.twitch.tv/%20",
	} {
		t.Run(rawURL, func(t *testing.T) {
			l := newTestLive(t, rawURL, func(req *http.Request) (*http.Response, error) {
				t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
				return nil, nil
			})

			info, err := l.GetInfo()
			require.Nil(t, info)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)

			urls, err := l.GetStreamUrls()
			require.Nil(t, urls)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
		})
	}

	t.Run("users数组为空不触发panic", func(t *testing.T) {
		l := newTestLive(t, "https://www.twitch.tv/demo", func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"_total":1,"users":[]}`)),
			}, nil
		})

		info, err := l.GetInfo()
		require.Nil(t, info)
		require.ErrorIs(t, err, live.ErrRoomNotExist)
	})

	t.Run("users首项缺少_id时不继续请求channel接口", func(t *testing.T) {
		calls := 0
		l := newTestLive(t, "https://www.twitch.tv/demo", func(req *http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				t.Fatalf("缺少 _id 时不应继续请求频道接口: %s", req.URL.String())
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"_total":1,"users":[{}]}`)),
			}, nil
		})

		info, err := l.GetInfo()
		require.Nil(t, info)
		require.ErrorIs(t, err, live.ErrRoomNotExist)
		require.Equal(t, 1, calls)
	})
	t.Run("channels缺少name时返回ErrRoomNotExist", func(t *testing.T) {
		l := newTestLive(t, "https://www.twitch.tv/demo", func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), "https://api.twitch.tv/kraken/users") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"_total":1,"users":[{"_id":"u123"}]}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"name":"","status":"title"}`)),
			}, nil
		})

		info, err := l.GetInfo()
		require.Nil(t, info)
		require.ErrorIs(t, err, live.ErrRoomNotExist)

		urls, err := l.GetStreamUrls()
		require.Nil(t, urls)
		require.ErrorIs(t, err, live.ErrRoomNotExist)
	})

	t.Run("空status不会反复击穿身份缓存", func(t *testing.T) {
		var userCalls atomic.Int32
		l := newTestLive(t, "https://www.twitch.tv/demo", func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasPrefix(req.URL.String(), "https://api.twitch.tv/kraken/users"):
				userCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"_total":1,"users":[{"_id":"u123"}]}`)),
				}, nil
			case req.URL.String() == "https://api.twitch.tv/kraken/channels/u123":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"name":"demo_host","status":""}`)),
				}, nil
			case req.URL.String() == "https://api.twitch.tv/kraken/streams/u123":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"stream":null}`)),
				}, nil
			case req.URL.String() == "https://api.twitch.tv/api/channels/demo_host/access_token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"token":"tok","sig":"sig123"}`)),
				}, nil
			default:
				return nil, assert.AnError
			}
		})

		info, err := l.GetInfo()
		require.NoError(t, err)
		require.Equal(t, "demo_host", info.HostName)
		require.Equal(t, "", info.RoomName)

		_, err = l.GetInfo()
		require.NoError(t, err)
		urls, err := l.GetStreamUrls()
		require.NoError(t, err)
		require.Len(t, urls, 1)
		require.Equal(t, int32(1), userCalls.Load(), "空 status 不应导致重复请求 users/channels 接口")
	})
}

func TestConcurrentGetInfoAndStreamUrlsNoDataRace(t *testing.T) {
	var userCalls atomic.Int32
	userStarted := make(chan struct{}, 1)
	releaseUser := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseUser) })
	}

	l := newTestLive(t, "https://www.twitch.tv/demo", func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(req.URL.String(), "https://api.twitch.tv/kraken/users"):
			if userCalls.Add(1) == 1 {
				userStarted <- struct{}{}
			}
			<-releaseUser
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"_total":1,"users":[{"_id":"u123"}]}`)),
			}, nil
		case req.URL.String() == "https://api.twitch.tv/kraken/channels/u123":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"name":"demo_host","status":"initial_title"}`)),
			}, nil
		case req.URL.String() == "https://api.twitch.tv/kraken/streams/u123":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"stream":{"channel":{"status":"live_title"}}}`)),
			}, nil
		case req.URL.String() == "https://api.twitch.tv/api/channels/demo_host/access_token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"token":"tok","sig":"sig123"}`)),
			}, nil
		default:
			return nil, assert.AnError
		}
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
			assert.Equal(t, "demo_host", info.HostName)
			assert.Equal(t, "live_title", info.RoomName)
			assert.True(t, info.Status)
		}()
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			urls, err := l.GetStreamUrls()
			if !assert.NoError(t, err) || !assert.Len(t, urls, 1) {
				return
			}
			assert.Contains(t, urls[0].String(), "/demo_host.m3u8")
		}()
	}

	ready.Wait()
	close(start)

	select {
	case <-userStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("等待 users 请求超时")
	}

	// 网络 I/O 期间不应持有 mu（使用带超时的阻塞 Lock/Unlock，避免与瞬时 RLock 竞态误报）。
	lockDone := make(chan struct{})
	var cachedUserID string
	go func() {
		l.mu.Lock()
		cachedUserID = l.userId
		l.mu.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
		assert.Empty(t, cachedUserID)
	case <-time.After(time.Second):
		t.Fatal("users 网络请求期间不应持有 mu")
	}

	release()
	wg.Wait()

	assert.Equal(t, int32(1), userCalls.Load(), "并发首次初始化应由 singleflight 合并为 1 次 users 请求")
}
