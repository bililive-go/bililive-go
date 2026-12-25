package acfun

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/system"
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
	cases := []struct {
		name   string
		rawURL string
	}{
		{name: "空路径", rawURL: "https://live.acfun.cn"},
		{name: "根路径_长度2", rawURL: "https://live.acfun.cn/"},
		{name: "仅一级路径_长度2", rawURL: "https://live.acfun.cn/live"},
		{name: "漏写live前缀_长度2", rawURL: "https://live.acfun.cn/123456"},
		{name: "空authorId", rawURL: "https://live.acfun.cn/live/"},
		{name: "空白authorId", rawURL: "https://live.acfun.cn/live/%20"},
		{name: "空一级路径段", rawURL: "https://live.acfun.cn//123456"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			l := newTestLive(t, tc.rawURL, func(req *http.Request) (*http.Response, error) {
				called = true
				t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
				return nil, nil
			})

			info, err := l.GetInfo()
			require.Nil(t, info)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
			require.False(t, called)

			urls, err := l.GetStreamUrls()
			require.Nil(t, urls)
			require.ErrorIs(t, err, live.ErrRoomUrlIncorrect)
			require.False(t, called)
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

// TestInitializingLiveWithInvalidAcfunURL 复现 Sentry GO-K 调用链：
// InitializingLive.GetInfo -> acfun.(*Live).GetInfo。
func TestInitializingLiveWithInvalidAcfunURL(t *testing.T) {
	parsed, err := url.Parse("https://live.acfun.cn/123456")
	require.NoError(t, err)

	orig := newTestLive(t, parsed.String(), func(req *http.Request) (*http.Response, error) {
		t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
		return nil, nil
	})
	initLive, err := live.InitializingLiveBuilderInstance.Build(orig, parsed)
	require.NoError(t, err)

	info, err := initLive.(*system.InitializingLive).GetInfo()
	require.NoError(t, err)
	require.NotNil(t, info)
	require.True(t, info.Initializing)
	require.Equal(t, live.ErrRoomUrlIncorrect.Error(), info.LastError)
}

func TestValidRoomURLGetInfoAndStreamUrls(t *testing.T) {
	for _, rawURL := range []string{
		"https://live.acfun.cn/live/123456",
		"https://live.acfun.cn/live/123456/",
		"https://live.acfun.cn/live/123456?from=pc",
	} {
		t.Run(rawURL, func(t *testing.T) {
			var gotInfoAuthorID string
			var gotStreamAuthorID string
			l := newTestLive(t, rawURL, func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasPrefix(req.URL.String(), roomInfoApi):
					gotInfoAuthorID = req.URL.Query().Get("authorId")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"user":{"name":"测试主播"},"title":"测试直播间","liveId":"live-1"}`)),
					}, nil
				case strings.HasPrefix(req.URL.String(), loginApi):
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"userId":999,"acfun.api.visitor_st":"token-1"}`)),
					}, nil
				case strings.HasPrefix(req.URL.String(), liveInfoApi):
					require.NoError(t, req.ParseForm())
					gotStreamAuthorID = req.Form.Get("authorId")
					playRes := `{"liveAdaptiveManifest":[{"adaptationSet":{"representation":[{"url":"https://cdn.example/low.flv","level":1},{"url":"https://cdn.example/high.flv","level":3}]}}]}`
					payload := `{"data":{"videoPlayRes":` + strconvQuote(playRes) + `}}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(payload)),
					}, nil
				default:
					t.Fatalf("意外的请求地址: %s", req.URL.String())
					return nil, nil
				}
			})

			info, err := l.GetInfo()
			require.NoError(t, err)
			require.Equal(t, "123456", gotInfoAuthorID)
			require.Equal(t, "测试主播", info.HostName)
			require.Equal(t, "测试直播间", info.RoomName)
			require.True(t, info.Status)

			urls, err := l.GetStreamUrls()
			require.NoError(t, err)
			require.Equal(t, "123456", gotStreamAuthorID)
			require.Len(t, urls, 2)
			require.Equal(t, "https://cdn.example/high.flv", urls[0].String())
			require.Equal(t, "https://cdn.example/low.flv", urls[1].String())
		})
	}
}

func TestNewRepresentationsFromJSON(t *testing.T) {
	t.Run("空数组不触发 panic", func(t *testing.T) {
		rs, err := newRepresentationsFromJSON(`[]`)
		require.NoError(t, err)
		require.Empty(t, rs)
	})

	t.Run("null 不触发 panic", func(t *testing.T) {
		rs, err := newRepresentationsFromJSON(`null`)
		require.NoError(t, err)
		require.Empty(t, rs)
	})

	t.Run("按 level 降序稳定排列", func(t *testing.T) {
		rs, err := newRepresentationsFromJSON(`[
			{"url":"https://cdn.example/1.flv","level":1},
			{"url":"https://cdn.example/3a.flv","level":3},
			{"url":"https://cdn.example/2.flv","level":2},
			{"url":"https://cdn.example/3b.flv","level":3}
		]`)
		require.NoError(t, err)
		urls, err := rs.GenUrls()
		require.NoError(t, err)
		require.Len(t, urls, 4)
		require.Equal(t, "https://cdn.example/3a.flv", urls[0].String())
		require.Equal(t, "https://cdn.example/3b.flv", urls[1].String())
		require.Equal(t, "https://cdn.example/2.flv", urls[2].String())
		require.Equal(t, "https://cdn.example/1.flv", urls[3].String())
	})

	t.Run("非法 JSON 返回错误", func(t *testing.T) {
		_, err := newRepresentationsFromJSON(``)
		require.Error(t, err)
	})
}

func strconvQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}
