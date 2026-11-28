package m3u8

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/bililive-go/bililive-go/src/types"
)

const (
	cnName = "自定义M3U8"
	// probeTimeout 探测 M3U8 在线状态的单次 HTTP 请求超时时间
	probeTimeout = 10 * time.Second
	// maxPlaylistProbeBytes 探测时读取 M3U8 响应体的最大字节数（仅需校验头部 #EXTM3U 标记，防止异常服务端返回无限流）
	maxPlaylistProbeBytes = 4 * 1024
	// defaultUserAgent 与项目通用的浏览器 UA 保持一致
	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_12_6) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/59.0.3071.115 Safari/537.36"
)

// genericPlaylistNames 常见的无区分度播放列表文件名；遇到时会拼上父级路径段以便辨识
var genericPlaylistNames = map[string]struct{}{
	"index":     {},
	"playlist":  {},
	"master":    {},
	"live":      {},
	"stream":    {},
	"chunklist": {},
}

func init() {
	live.RegisterFallback(new(builder))
}

type builder struct{}

// IsM3U8URL 判断 URL 是否为合法的自定义 HTTP(S) M3U8 直链。
// 仅检查去除查询参数后的路径是否以 .m3u8 结尾（不区分大小写）。
func IsM3U8URL(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Path), ".m3u8")
}

func (b *builder) Match(u *url.URL) bool {
	return IsM3U8URL(u)
}

func (b *builder) Build(u *url.URL) (live.Live, error) {
	if !IsM3U8URL(u) {
		return nil, live.ErrRoomUrlIncorrect
	}
	l := &Live{
		BaseLive: internal.NewBaseLive(u),
	}
	// 当 M3U8 URL 带有查询参数时，把查询参数也纳入 LiveId 计算，
	// 避免同一路径通过不同 query 参数区分频道时发生 LiveId 冲突。
	if u.RawQuery != "" {
		l.SetLiveIdByString(u.Host + u.Path + "?" + u.RawQuery)
	}
	return l, nil
}

// Live 自定义 M3U8 直播流实现。
// 直接保留用户的原始 M3U8 URL，通过带超时的 HTTP 探测实时判断流是否在线。
type Live struct {
	internal.BaseLive
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}

// GetInfo 通过拉取 M3U8 播放列表实时探测在线状态。
// 仅当服务端返回 2xx 且正文包含有效 #EXTM3U 标记时判定为开播（Status: true）；
// 网络错误、非 2xx 或非 M3U8 正文均视为未开播（Status: false），不返回 error 以避免房间初始化失败或崩溃。
func (l *Live) GetInfo() (*live.Info, error) {
	opts := l.GetOptions()
	hostName, roomName := deriveDisplayNames(l.Url, opts, l.GetLiveId())
	audioOnly := false
	if opts != nil {
		audioOnly = opts.AudioOnly
	}
	info := &live.Info{
		Live:      l,
		HostName:  hostName,
		RoomName:  roomName,
		Status:    false,
		AudioOnly: audioOnly,
	}

	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.Url.String(), nil)
	if err != nil {
		if l.Logger != nil {
			l.Logger.Debugf("构造 M3U8 探测请求失败: %v", err)
		}
		return info, nil
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "application/vnd.apple.mpegurl, application/x-mpegURL, */*")

	client := l.probeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		if l.Logger != nil {
			l.Logger.Debugf("探测 M3U8 在线状态失败（视为离线）: %v", err)
		}
		return info, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		if l.Logger != nil {
			l.Logger.Debugf("M3U8 探测返回 HTTP %d（视为离线）", resp.StatusCode)
		}
		return info, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistProbeBytes))
	if err != nil {
		if l.Logger != nil {
			l.Logger.Debugf("读取 M3U8 响应内容失败（视为离线）: %v", err)
		}
		return info, nil
	}

	if !isValidM3U8Playlist(body) {
		if l.Logger != nil {
			l.Logger.Debug("M3U8 响应不包含有效的 #EXTM3U 标记（视为离线）")
		}
		return info, nil
	}

	info.Status = true
	return info, nil
}

// GetStreamInfos 返回原始 M3U8 流地址与 HLS 格式元数据，确保录制器使用 FFmpeg 拉流。
// 不把源站 Cookie 放入 HeadersForDownloader，避免 HLS 探测或 FFmpeg 将源站凭据透传给播放列表指向的第三方分片域名。
func (l *Live) GetStreamInfos() ([]*live.StreamUrlInfo, error) {
	streamURL := *l.Url
	return []*live.StreamUrlInfo{
		{
			Url:                  &streamURL,
			Name:                 "原画",
			Description:          "自定义 M3U8 流",
			Quality:              "原画",
			Format:               "hls",
			HeadersForDownloader: map[string]string{},
		},
	}, nil
}

// GetStreamUrls 兼容旧接口，直接返回原始 M3U8 URL。
func (l *Live) GetStreamUrls() ([]*url.URL, error) {
	streamURL := *l.Url
	return []*url.URL{&streamURL}, nil
}

// probeHTTPClient 返回用于在线探测的 HTTP 客户端。
// 若配置了 CookieJar，通过客户端的 Jar 自动遵守 RFC 6265 域名/路径/协议约束，避免跨域名重定向泄露 Cookie。
func (l *Live) probeHTTPClient() *http.Client {
	var base http.Client
	if l.RequestSession != nil && l.RequestSession.Client != nil {
		base = *l.RequestSession.Client
	} else {
		base = http.Client{Timeout: probeTimeout}
	}
	if opts := l.GetOptions(); opts != nil && opts.Cookies != nil {
		base.Jar = opts.Cookies
	}
	return &base
}

// isValidM3U8Playlist 判断响应体是否为有效的 M3U8 播放列表（RFC 8216）。
// 使用零分配 bytes 操作去除可选 UTF-8 BOM 与前导空白后检查 #EXTM3U 头部。
func isValidM3U8Playlist(body []byte) bool {
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	return bytes.HasPrefix(bytes.TrimSpace(body), []byte("#EXTM3U"))
}

// deriveDisplayNames 根据 URL、房间选项与 LiveId 生成清晰的 HostName 和 RoomName。
// 若用户设置了 nick_name，则优先将其作为 HostName 展示；
// 统一为自动生成的 RoomName 追加 8 位 LiveId 短后缀，避免同主机下不同路径（如 /channel1/news.m3u8 与 /channel2/news.m3u8）
// 或同路径不同 query 的频道在默认输出模板下发生文件名碰撞，同时不直接暴露 query 中的敏感 token。
func deriveDisplayNames(u *url.URL, opts *live.Options, liveID types.LiveID) (hostName, roomName string) {
	if opts != nil {
		if nick := strings.TrimSpace(opts.NickName); nick != "" {
			hostName = nick
		}
	}
	if hostName == "" && u != nil {
		hostName = u.Hostname()
		if hostName == "" {
			hostName = u.Host
		}
	}
	if hostName == "" {
		hostName = "M3U8"
	}

	roomName = extractRoomNameFromPath(u)
	if roomName == "" {
		roomName = hostName
	}
	if liveID != "" {
		suffix := string(liveID)
		if len(suffix) > 8 {
			suffix = suffix[:8]
		}
		roomName = roomName + "-" + suffix
	}
	return hostName, roomName
}

func extractRoomNameFromPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	rawPath := strings.Trim(u.Path, "/")
	if rawPath == "" {
		return ""
	}
	rawSegments := strings.Split(rawPath, "/")
	segments := make([]string, 0, len(rawSegments))
	for _, seg := range rawSegments {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	if len(segments) == 0 {
		return ""
	}

	last := segments[len(segments)-1]
	if strings.HasSuffix(strings.ToLower(last), ".m3u8") {
		last = last[:len(last)-len(".m3u8")]
	}

	if last == "" {
		if len(segments) >= 2 {
			return segments[len(segments)-2]
		}
		return ""
	}

	if _, isGeneric := genericPlaylistNames[strings.ToLower(last)]; isGeneric && len(segments) >= 2 {
		return segments[len(segments)-2] + "-" + last
	}
	return last
}
