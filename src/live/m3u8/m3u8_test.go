package m3u8

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
	_ "github.com/bililive-go/bililive-go/src/live/system"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
)

type stubKnownBuilder struct {
	called bool
}

func (b *stubKnownBuilder) Build(u *url.URL) (live.Live, error) {
	b.called = true
	return &stubKnownLive{rawURL: u.String()}, nil
}

type stubKnownLive struct {
	live.Live
	rawURL string
}

func (l *stubKnownLive) GetRawUrl() string         { return l.rawURL }
func (l *stubKnownLive) GetPlatformCNName() string { return "测试既有平台" }
func (l *stubKnownLive) GetInfo() (*live.Info, error) {
	return &live.Info{Live: l, HostName: "known-host", RoomName: "known-room", Status: true}, nil
}
func (l *stubKnownLive) UpdateLiveOptionsbyConfig(context.Context, *configs.LiveRoom) error {
	return nil
}
func (l *stubKnownLive) GetOptions() *live.Options { return live.MustNewOptions() }

func TestIsM3U8URL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "标准 http m3u8", raw: "http://example.com/live/stream.m3u8", want: true},
		{name: "标准 https m3u8", raw: "https://example.com/live/channel/index.m3u8", want: true},
		{name: "大写扩展名 .M3U8", raw: "https://example.com/live/CHANNEL.M3U8", want: true},
		{name: "混合大小写并带 query 参数", raw: "https://cdn.example.com:8443/live/stream.M3u8?token=abc&expires=123", want: true},
		{name: "带 fragment 与 query", raw: "https://example.com/stream.m3u8?a=1#frag", want: true},
		{name: "非 m3u8 结尾路径", raw: "https://example.com/live/stream.flv", want: false},
		{name: "扩展名后还有其他后缀", raw: "https://example.com/live/stream.m3u8.txt", want: false},
		{name: "仅 query 中包含 m3u8", raw: "https://example.com/live/play?file=stream.m3u8", want: false},
		{name: "不支持的协议 ftp", raw: "ftp://example.com/live/stream.m3u8", want: false},
		{name: "不支持的协议 file", raw: "file:///tmp/stream.m3u8", want: false},
		{name: "缺少 host", raw: "https:///live/stream.m3u8", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, IsM3U8URL(u))
		})
	}
	assert.False(t, IsM3U8URL(nil))
}

func TestGetInfo_Online(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.NotEmpty(t, r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/live/cctv1.m3u8"
	room := &configs.LiveRoom{Url: rawURL, IsListening: true}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	assert.Equal(t, rawURL, l.GetRawUrl(), "必须保留用户原始 M3U8 URL")
	assert.Equal(t, cnName, l.GetPlatformCNName())

	info, err := l.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
	assert.Equal(t, "127.0.0.1", info.HostName)
	assert.Equal(t, "cctv1-"+string(l.GetLiveId())[:8], info.RoomName)
	assert.False(t, info.AudioOnly)
	assert.Equal(t, string(l.GetLiveId()), l.GetLogger().GetRoomID())
}

func TestGetInfo_OnlineWithBOMAndGenericPlaylistName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// 携带 UTF-8 BOM 的标准 M3U8
		_, _ = w.Write(append([]byte{0xEF, 0xBB, 0xBF}, []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1280000\nlow.m3u8\n")...))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/channels/room42/index.M3U8?token=xyz&hd=1"
	room := &configs.LiveRoom{Url: rawURL, IsListening: true, NickName: "自定义频道"}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	assert.Equal(t, rawURL, l.GetRawUrl(), "带 query 和大写 .M3U8 的原始 URL 必须原样保留")

	info, err := l.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
	assert.Equal(t, "自定义频道", info.HostName)
	assert.True(t, strings.HasPrefix(info.RoomName, "room42-index-"), "带 query 参数的频道应追加 LiveId 短后缀防重名: %s", info.RoomName)
	assert.NotContains(t, info.RoomName, "xyz", "RoomName 不应直接暴露 query 中的敏感 token")
}

func TestGetInfo_OfflineOn404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/live/offline.m3u8"
	room := &configs.LiveRoom{Url: rawURL}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	info, err := l.GetInfo()
	require.NoError(t, err, "404 离线不应返回 error 导致房间崩溃")
	assert.False(t, info.Status)
	assert.Equal(t, "offline-"+string(l.GetLiveId())[:8], info.RoomName)
}

func TestGetInfo_OfflineOnNonM3U8Content(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body><h1>Stream Offline</h1></body></html>"))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/live/html_page.m3u8"
	room := &configs.LiveRoom{Url: rawURL}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	info, err := l.GetInfo()
	require.NoError(t, err, "200 但非 M3U8 内容应判定为离线而非报错")
	assert.False(t, info.Status)
}

func TestGetInfo_OfflineOnNetworkError(t *testing.T) {
	// 启动后立即关闭以获得一个不可达的本地端口
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := srv.URL + "/live/down.m3u8"
	srv.Close()

	room := &configs.LiveRoom{Url: unreachableURL}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	info, err := l.GetInfo()
	require.NoError(t, err, "网络错误时应安全返回离线状态而非崩溃")
	assert.False(t, info.Status)
}

func TestGetInfo_LargePlaylistTruncatedSafely(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n"))
		// 写入远超 maxPlaylistProbeBytes 的数据，验证限制读取大小正常工作
		_, _ = w.Write([]byte(strings.Repeat("#EXTINF:2.0,\nsegment.ts\n", 10000)))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/live/large.m3u8"
	room := &configs.LiveRoom{Url: rawURL}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	info, err := l.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
}

func TestGetStreamInfosAndUrls_WithQueryAndCookies(t *testing.T) {
	var receivedCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedCookie = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	defer srv.Close()

	rawURL := srv.URL + "/live/auth.M3U8?token=secret123&sig=abc"
	u, err := url.Parse(rawURL)
	require.NoError(t, err)

	b := new(builder)
	built, err := b.Build(u)
	require.NoError(t, err)

	// 注入 Cookie 选项：探测同域请求应通过 CookieJar 携带 Cookie，但下载头不应携带 Cookie 以防跨域名分片泄露
	m3u8Live := built.(*Live)
	m3u8Live.SetOptions(live.MustNewOptions(live.WithKVStringCookies(u, "sid=token1; uid=42")))

	info, err := m3u8Live.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
	assert.Contains(t, receivedCookie, "sid=token1")
	assert.Contains(t, receivedCookie, "uid=42")

	streams, err := m3u8Live.GetStreamInfos()
	require.NoError(t, err)
	require.Len(t, streams, 1)
	assert.Equal(t, rawURL, streams[0].Url.String())
	assert.Equal(t, "hls", streams[0].Format)
	assert.Equal(t, "原画", streams[0].Quality)
	assert.NotContains(t, streams[0].HeadersForDownloader, "Cookie", "不得将源站 Cookie 放入通用下载头以免跨域名分片泄露")

	// 兼容旧接口 GetStreamUrls
	urls, err := m3u8Live.GetStreamUrls()
	require.NoError(t, err)
	require.Len(t, urls, 1)
	assert.Equal(t, rawURL, urls[0].String())
}

func TestGetInfo_NoCookieLeakOnCrossHostRedirect(t *testing.T) {
	var targetCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCookie = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	defer targetSrv.Close()

	// 将目标地址 host 替换为 localhost，与 127.0.0.1 形成跨域名重定向
	targetURL := strings.Replace(targetSrv.URL, "127.0.0.1", "localhost", 1) + "/cdn/live.m3u8"
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL, http.StatusFound)
	}))
	defer originSrv.Close()

	rawURL := originSrv.URL + "/live/redirect.m3u8"
	u, err := url.Parse(rawURL)
	require.NoError(t, err)

	built, err := new(builder).Build(u)
	require.NoError(t, err)
	m3u8Live := built.(*Live)
	m3u8Live.SetOptions(live.MustNewOptions(live.WithKVStringCookies(u, "secret=dontleak")))

	info, err := m3u8Live.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
	assert.Empty(t, targetCookie, "跨域名重定向不得将源站 Cookie 泄露到目标域名")
}

func TestDistinctLiveIDAndRoomNameForDifferentQueryParams(t *testing.T) {
	b := new(builder)
	u1, err := url.Parse("https://cdn.example.com/live/stream.m3u8?channel=1")
	require.NoError(t, err)
	u2, err := url.Parse("https://cdn.example.com/live/stream.m3u8?channel=2")
	require.NoError(t, err)

	l1, err := b.Build(u1)
	require.NoError(t, err)
	l2, err := b.Build(u2)
	require.NoError(t, err)

	assert.NotEqual(t, l1.GetLiveId(), l2.GetLiveId(), "不同 query 参数的 M3U8 应生成不同的 LiveId")

	// 验证通过启动路径 NewInitializing 创建时同样保留各自的 query LiveId，避免重启去重跳过
	init1, err := live.NewInitializing(context.Background(), &configs.LiveRoom{Url: u1.String()}, simplecache.New[live.Live, *live.Info](), nil)
	require.NoError(t, err)
	defer init1.Close()
	init2, err := live.NewInitializing(context.Background(), &configs.LiveRoom{Url: u2.String()}, simplecache.New[live.Live, *live.Info](), nil)
	require.NoError(t, err)
	defer init2.Close()

	assert.Equal(t, l1.GetLiveId(), init1.GetLiveId(), "NewInitializing 必须保留原始 Live 的 query LiveId")
	assert.Equal(t, l2.GetLiveId(), init2.GetLiveId(), "NewInitializing 必须保留原始 Live 的 query LiveId")
	assert.NotEqual(t, init1.GetLiveId(), init2.GetLiveId(), "不同 query 参数的 M3U8 经 NewInitializing 后仍应有不同 LiveId")
	assert.Equal(t, string(l1.GetLiveId()), l1.GetLogger().GetRoomID(), "原始 M3U8 的 Logger roomID 必须同步为最终 LiveId")
	assert.Equal(t, string(l2.GetLiveId()), l2.GetLogger().GetRoomID(), "原始 M3U8 的 Logger roomID 必须同步为最终 LiveId")
	assert.Equal(t, string(init1.GetLiveId()), init1.GetLogger().GetRoomID(), "NewInitializing 包装对象的 Logger roomID 必须同步为最终 LiveId")
	assert.Equal(t, string(init2.GetLiveId()), init2.GetLogger().GetRoomID(), "NewInitializing 包装对象的 Logger roomID 必须同步为最终 LiveId")

	// 验证同路径不同 query 的自动生成 RoomName 互异且不暴露原始 query
	_, name1 := deriveDisplayNames(u1, nil, l1.GetLiveId())
	_, name2 := deriveDisplayNames(u2, nil, l2.GetLiveId())
	assert.NotEqual(t, name1, name2, "仅 query 不同的频道应生成不同 RoomName 防止录制文件碰撞")
	assert.NotContains(t, name1, "channel=1")
	assert.NotContains(t, name2, "channel=2")
}

func TestDistinctRoomNameWithoutQueryForSameBasename(t *testing.T) {
	b := new(builder)
	u1, err := url.Parse("https://cdn.example.com/channel1/news.m3u8")
	require.NoError(t, err)
	u2, err := url.Parse("https://cdn.example.com/channel2/news.m3u8")
	require.NoError(t, err)

	l1, err := b.Build(u1)
	require.NoError(t, err)
	l2, err := b.Build(u2)
	require.NoError(t, err)

	host1, name1 := deriveDisplayNames(u1, nil, l1.GetLiveId())
	host2, name2 := deriveDisplayNames(u2, nil, l2.GetLiveId())
	assert.Equal(t, host1, host2)
	assert.NotEqual(t, name1, name2, "同主机无 query 但父路径不同的同名流应生成不同 RoomName 防止默认模板覆盖")
	assert.True(t, strings.HasPrefix(name1, "news-"))
	assert.True(t, strings.HasPrefix(name2, "news-"))
}

func TestAudioOnlyOptionPropagatedAndUpdatable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n"))
	}))
	defer srv.Close()

	assert.True(t, live.RoomOptionsControlAudioMode(configs.PlatformKeyM3U8), "自定义 M3U8 的音频模式应受房间选项控制")

	rawURL := srv.URL + "/live/radio.m3u8"
	room := &configs.LiveRoom{Url: rawURL, IsListening: true, AudioOnly: true}
	cache := simplecache.New[live.Live, *live.Info]()
	l, err := live.New(context.Background(), room, cache)
	require.NoError(t, err)
	defer l.Close()

	info, err := l.GetInfo()
	require.NoError(t, err)
	assert.True(t, info.Status)
	assert.True(t, info.AudioOnly, "启用 audio_only 时 GetInfo 必须返回 AudioOnly=true")

	// 模拟运行时通过配置关闭 audio_only，WrappedLive 缓存与下次 GetInfo 均应同步更新
	room.AudioOnly = false
	require.NoError(t, l.UpdateLiveOptionsbyConfig(context.Background(), room))
	cached, err := cache.Get(l)
	require.NoError(t, err)
	assert.False(t, cached.AudioOnly, "热更新关闭 audio_only 后缓存中的 AudioOnly 必须同步更新")

	infoAfter, err := l.GetInfo()
	require.NoError(t, err)
	assert.False(t, infoAfter.AudioOnly)
}

func TestExistingRegisteredDomainNotHijacked(t *testing.T) {
	const testKnownDomain = "known-platform-no-hijack.example.test"
	knownBuilder := &stubKnownBuilder{}
	live.Register(testKnownDomain, knownBuilder)

	room := &configs.LiveRoom{
		Url: "https://" + testKnownDomain + "/room/index.m3u8?from=test",
	}
	l, err := live.New(context.Background(), room, simplecache.New[live.Live, *live.Info]())
	require.NoError(t, err)
	defer l.Close()

	assert.True(t, knownBuilder.called, "已注册平台域名即使路径以 .m3u8 结尾也不得被自定义 M3U8 劫持")
	assert.Equal(t, "测试既有平台", l.GetPlatformCNName())
}
