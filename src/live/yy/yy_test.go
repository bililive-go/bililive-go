package yy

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
		"https://www.yy.com",
		"https://www.yy.com/",
		"https://www.yy.com/%20",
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

func TestGetStreamUrlsEmptyStreamsDoesNotPanic(t *testing.T) {
	var gotCID string
	l := newTestLive(t, "https://www.yy.com/12345", func(req *http.Request) (*http.Response, error) {
		gotCID = req.URL.Query().Get("cid")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"avp_info_res":{},"channel_stream_info":{"streams":[]}}`)),
		}, nil
	})

	// 不依赖提前调用 GetInfo()，直接从 URL 解析房间号。
	urls, err := l.GetStreamUrls()
	require.Nil(t, urls)
	require.ErrorIs(t, err, live.ErrRoomNotExist)
	require.Equal(t, "12345", gotCID)
}

func TestConcurrentGetInfoAndStreamUrlsNoDataRace(t *testing.T) {
	l := newTestLive(t, "https://www.yy.com/12345", func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "stream-manager.yy.com") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"avp_info_res":{"stream_line_addr":{"k1":{"cdn_info":{"url":"https://cdn.example/yy.flv"}}}},"channel_stream_info":{"streams":[{"stream_key":"k1"}]}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"resultCode":0,"data":{"name":"YY主播","desc":"直播间"}}`)),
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
			assert.Equal(t, "yy/12345", info.CustomLiveId)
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
