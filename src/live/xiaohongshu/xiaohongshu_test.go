package xiaohongshu

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hr3lxphr6j/requests"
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
		"https://www.xiaohongshu.com",
		"https://www.xiaohongshu.com/",
		"https://www.xiaohongshu.com///",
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

func TestNilOptionsAndTrailingSlashWorkSafely(t *testing.T) {
	var gotRoomID string
	l := newTestLive(t, "https://www.xiaohongshu.com/livestream/998877/", func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), roomApiUrl) {
			gotRoomID = req.URL.Query().Get("room_id")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"host_info":{"nickname":"小红书主播"},"room":{"name":"测试间"}}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`<html>正在直播</html>`)),
		}, nil
	})

	// 未调用 SetOptions 时 GetOptions() 为 nil，不应触发空指针 panic。
	info, err := l.GetInfo()
	require.NoError(t, err)
	require.Equal(t, "998877", gotRoomID)
	require.Equal(t, "小红书主播", info.HostName)
	require.True(t, info.Status)

	urls, err := l.GetStreamUrls()
	require.NoError(t, err)
	require.Len(t, urls, 1)
	require.Equal(t, "https://live-source-play-hw.xhscdn.com/live/998877.flv", urls[0].String())
}
