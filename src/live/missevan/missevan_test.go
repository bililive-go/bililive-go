package missevan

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
		"https://fm.missevan.com",
		"https://fm.missevan.com/",
		"https://fm.missevan.com/live",
		"https://fm.missevan.com/123456",
		"https://fm.missevan.com/live/",
		"https://fm.missevan.com//123456",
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
	var requestedURL string
	l := newTestLive(t, "https://fm.missevan.com/live/556677", func(req *http.Request) (*http.Response, error) {
		requestedURL = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"info":{"room":{"creator_username":"猫耳主播","name":"电台","status":{"open":1}}}}`)),
		}, nil
	})

	info, err := l.GetInfo()
	require.NoError(t, err)
	require.Equal(t, roomInitUrl+"556677", requestedURL)
	require.Equal(t, "猫耳主播", info.HostName)
	require.True(t, info.Status)
	require.True(t, info.AudioOnly)
}
