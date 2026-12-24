package twitch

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
}
