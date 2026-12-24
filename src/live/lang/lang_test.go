package lang

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/live"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestInvalidRoomURLsDoNotPanic(t *testing.T) {
	for _, rawURL := range []string{
		"https://www.lang.live",
		"https://www.lang.live/",
		"https://www.lang.live/room",
		"https://www.lang.live/room/",
		"https://www.lang.live//12345",
	} {
		t.Run(rawURL, func(t *testing.T) {
			parsed, err := url.Parse(rawURL)
			require.NoError(t, err)
			built, err := (&builder{}).Build(parsed)
			require.NoError(t, err)
			l := built.(*Live)
			l.RequestSession = requests.NewSession(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
				return nil, nil
			})})

			info, err := l.GetInfo()
			require.Nil(t, info)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
		})
	}
}
