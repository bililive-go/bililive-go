package kuaishou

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

func TestNilOptionsAndNilURLDoNotPanic(t *testing.T) {
	t.Run("nil URL 返回 ErrRoomUrlIncorrect", func(t *testing.T) {
		l := &Live{}
		info, err := l.GetInfo()
		require.Nil(t, info)
		require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)

		urls, err := l.GetStreamUrls()
		require.Nil(t, urls)
		require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
	})

	t.Run("nil Options 不触发 panic", func(t *testing.T) {
		parsed, err := url.Parse("https://live.kuaishou.com/u/demo")
		require.NoError(t, err)
		built, err := (&builder{}).Build(parsed)
		require.NoError(t, err)
		l := built.(*Live)
		l.RequestSession = requests.NewSession(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`<script>window.__INITIAL_STATE__={"liveroom":{"author":{"name":"快手主播"},"liveStream":{"caption":"测试"},"isLiving":true}};(function(){})()</script>`,
				)),
			}, nil
		})})

		// 未调用 SetOptions 时 GetOptions() 为 nil，不应触发空指针 panic。
		info, err := l.GetInfo()
		require.NoError(t, err)
		require.Equal(t, "快手主播", info.HostName)
		require.Equal(t, "测试", info.RoomName)
		require.True(t, info.Status)
	})
}
