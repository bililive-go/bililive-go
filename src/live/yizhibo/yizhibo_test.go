package yizhibo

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
		"https://www.yizhibo.com",
		"https://www.yizhibo.com/",
		"https://www.yizhibo.com/l",
		"https://www.yizhibo.com/l/",
		"https://www.yizhibo.com/l/.html",
		"https://www.yizhibo.com//abc.html",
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

	t.Run("nil URL 不触发 panic", func(t *testing.T) {
		l := &Live{}
		info, err := l.GetInfo()
		require.Nil(t, info)
		require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)

		urls, err := l.GetStreamUrls()
		require.Nil(t, urls)
		require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
	})
}

func TestValidRoomURLGetInfo(t *testing.T) {
	var gotSCID string
	l := newTestLive(t, "https://www.yizhibo.com/l/abc123.html", func(req *http.Request) (*http.Response, error) {
		gotSCID = req.URL.Query().Get("scid")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"result":1,"data":{"nickname":"一直播主播","live_title":"标题","status":10}}`)),
		}, nil
	})

	info, err := l.GetInfo()
	require.NoError(t, err)
	require.Equal(t, "abc123", gotSCID)
	require.Equal(t, "一直播主播", info.HostName)
	require.True(t, info.Status)
}
