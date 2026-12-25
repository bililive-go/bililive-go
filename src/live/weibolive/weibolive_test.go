package weibolive

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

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

func TestInvalidRoomURLsDoNotPanic(t *testing.T) {
	for _, rawURL := range []string{
		"https://weibo.com",
		"https://weibo.com/",
		"https://weibo.com/l/wblive/p/show",
		"https://weibo.com/l/wblive/p/show/",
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
}

func TestValidRoomURLGetInfo(t *testing.T) {
	var gotLiveID string
	l := newTestLive(t, "https://weibo.com/l/wblive/p/show/1022:232132500001", func(req *http.Request) (*http.Response, error) {
		gotLiveID = req.URL.Query().Get("live_id")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error_code":0,"data":{"user":{"screenName":"微博主播"},"title":"直播中","status":"1"}}`)),
		}, nil
	})

	info, err := l.GetInfo()
	require.NoError(t, err)
	require.Equal(t, "1022:232132500001", gotLiveID)
	require.Equal(t, "微博主播", info.HostName)
	require.True(t, info.Status)
}

func TestConcurrentGetInfoAndStreamUrlsNoDataRace(t *testing.T) {
	l := newTestLive(t, "https://weibo.com/l/wblive/p/show/1022:232132500001", func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error_code":0,"data":{"user":{"screenName":"微博主播"},"title":"直播中","status":"1","live_origin_flv_url":"https://cdn.example/live.flv"}}`)),
		}, nil
	})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			info, err := l.GetInfo()
			if !assert.NoError(t, err) || !assert.NotNil(t, info) {
				return
			}
			assert.Equal(t, "weibolive/1022:232132500001", info.CustomLiveId)
		}()
		go func() {
			defer wg.Done()
			urls, err := l.GetStreamUrls()
			if !assert.NoError(t, err) {
				return
			}
			assert.Len(t, urls, 1)
		}()
	}
	wg.Wait()
}
