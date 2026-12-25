package bilibili

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/singleflight"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
)

const (
	domain = "live.bilibili.com"
	cnName = "哔哩哔哩"

	roomInitUrl     = "https://api.live.bilibili.com/room/v1/Room/room_init"
	roomApiUrl      = "https://api.live.bilibili.com/room/v1/Room/get_info"
	userApiUrl      = "https://api.live.bilibili.com/live_user/v1/UserInfo/get_anchor_in_room"
	liveApiUrlv2    = "https://api.live.bilibili.com/xlive/web-room/v2/index/getRoomPlayInfo"
	appLiveApiUrlv2 = "https://api.live.bilibili.com/xlive/app-room/v2/index/getRoomPlayInfo"
	biliAppAgent    = "Bilibili Freedoooooom/MarkII BiliDroid/5.49.0 os/android model/MuMu mobi_app/android build/5490400 channel/dw090 innerVer/5490400 osVer/6.0.1 network/2"
	// biliWebAgent 是访问 B 站 Web 接口和 CDN 时使用的浏览器 UA。
	// 过旧的 UA（如 2017 年的 Chrome 59）更容易被风控识别为脚本请求，因此单独维护，
	// 不改动其他平台共用的 live.CommonUserAgent。
	biliWebAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

	// hostNameRefreshInterval 是主播名的常规刷新间隔。
	// 主播名几乎不会变化，没必要每次轮询都多请求一次主播信息接口；
	// 减少请求量也能降低 api.live.bilibili.com 触发 412 风控的概率。
	hostNameRefreshInterval = 10 * time.Minute
)

var biliWebUserAgent = requests.UserAgent(biliWebAgent)

func init() {
	live.Register(domain, new(builder))
}

type builder struct{}

func (b *builder) Build(url *url.URL) (live.Live, error) {
	return &Live{
		BaseLive: internal.NewBaseLive(url),
	}, nil
}

type Live struct {
	internal.BaseLive
	// realIDMu 保护 realID 读写，realIDGroup 合并并发首次解析请求且不持锁跨网络 I/O。
	realIDMu    sync.RWMutex
	realIDGroup singleflight.Group
	realID      string

	// hostMu 保护下面的主播名缓存字段。
	hostMu sync.Mutex
	// hostName 是最近一次成功获取到的主播名。
	hostName string
	// hostNameAttemptAt 是最近一次尝试请求主播信息接口的时间（不论成败），
	// 用于在接口持续失败时也按刷新间隔重试，而不是每次轮询都重试。
	hostNameAttemptAt time.Time
	// lastLiveStatus/liveStatusKnown 记录上一次获取到的开播状态，用于在开播瞬间刷新主播名，
	// 确保录制文件名使用最新的主播名。
	lastLiveStatus  bool
	liveStatusKnown bool
	// forceHostNameRefresh 由用户手动强制刷新设置，下一次 GetInfo 必须重新请求主播名。
	forceHostNameRefresh bool
}

// cookieKVs 把配置中当前直播间域名下的 Cookie 转成键值对，供 requests 使用。
func (l *Live) cookieKVs(options *live.Options) map[string]string {
	cookieKVs := make(map[string]string)
	if l == nil || l.Url == nil || options == nil || options.Cookies == nil {
		return cookieKVs
	}
	for _, item := range options.Cookies.Cookies(l.Url) {
		cookieKVs[item.Name] = item.Value
	}
	return cookieKVs
}

func (l *Live) fetchRealID(options *live.Options) (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	paths := strings.Split(l.Url.Path, "/")
	if len(paths) < 2 || strings.TrimSpace(paths[1]) == "" {
		return "", live.ErrRoomUrlIncorrect
	}
	resp, err := l.RequestSession.Get(roomInitUrl, biliWebUserAgent, requests.Query("id", paths[1]), requests.Cookies(l.cookieKVs(options)))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 412 等非 200 响应通常是风控拦截，如实报告状态码，避免误报为「房间不存在」。
		return "", fmt.Errorf("response code %d from room init api", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil || gjson.GetBytes(body, "code").Int() != 0 {
		return "", live.ErrRoomNotExist
	}
	resolvedID := strings.TrimSpace(gjson.GetBytes(body, "data.room_id").String())
	if resolvedID == "" {
		return "", live.ErrRoomNotExist
	}
	return resolvedID, nil
}

func (l *Live) ensureRealID(options *live.Options) (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	l.realIDMu.RLock()
	id := l.realID
	l.realIDMu.RUnlock()
	if id != "" {
		return id, nil
	}

	v, err, _ := l.realIDGroup.Do("realID", func() (any, error) {
		l.realIDMu.RLock()
		if l.realID != "" {
			cached := l.realID
			l.realIDMu.RUnlock()
			return cached, nil
		}
		l.realIDMu.RUnlock()

		resolvedID, err := l.fetchRealID(options)
		if err != nil {
			return "", err
		}
		l.realIDMu.Lock()
		l.realID = resolvedID
		l.realIDMu.Unlock()
		return resolvedID, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	if l == nil {
		return nil, live.ErrRoomUrlIncorrect
	}
	options := l.GetOptions()
	// Parse the short id from URL to full id
	realID, err := l.ensureRealID(options)
	if err != nil {
		return nil, err
	}
	cookieKVs := l.cookieKVs(options)
	resp, err := l.RequestSession.Get(
		roomApiUrl,
		biliWebUserAgent,
		requests.Query("room_id", realID),
		requests.Query("from", "room"),
		requests.Cookies(cookieKVs),
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 412 等非 200 响应通常是风控拦截，如实报告状态码，避免误报为「房间不存在」。
		return nil, fmt.Errorf("response code %d from room api", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}
	if gjson.GetBytes(body, "code").Int() != 0 {
		return nil, live.ErrRoomNotExist
	}
	// 缺失的字段会被 gjson 读成 0，等同于「未开播」。响应不完整时必须报错让监听器保留上次状态，
	// 否则正在录制的房间会被误判为下播而中断录制。
	liveStatus := gjson.GetBytes(body, "data.live_status")
	if liveStatus.Type != gjson.Number {
		return nil, fmt.Errorf("invalid live_status %q from room api", liveStatus.Raw)
	}

	info = &live.Info{
		Live:      l,
		RoomName:  gjson.GetBytes(body, "data.title").String(),
		Status:    liveStatus.Int() == 1,
		AudioOnly: options != nil && options.AudioOnly,
	}

	hostName, err := l.resolveHostName(realID, cookieKVs, info.Status)
	if err != nil {
		return nil, err
	}
	info.HostName = hostName
	return info, nil
}

// RequestFreshInfo 让下一次 GetInfo 重新请求主播信息接口，供用户手动强制刷新使用；
// 请求失败时仍沿用缓存的主播名。
func (l *Live) RequestFreshInfo() {
	if l == nil {
		return
	}
	l.hostMu.Lock()
	l.forceHostNameRefresh = true
	l.hostMu.Unlock()
}

// resolveHostName 返回主播名，按需请求主播信息接口。
//
// 开播状态和标题已经由房间接口拿到，主播信息接口只用来补充主播名，因此：
//   - 已有主播名时，只在超过刷新间隔、刚开播或用户手动强制刷新时重新请求，其余轮询直接复用缓存；
//   - 已有主播名但刷新失败（如偶发 412）时，沿用旧主播名，不丢弃本次的开播状态；
//   - 从未拿到主播名时仍返回错误：录制文件名模板依赖主播名，宁可这次不更新状态，
//     也不能用空主播名生成录制路径。
func (l *Live) resolveHostName(realID string, cookieKVs map[string]string, living bool) (string, error) {
	now := time.Now()

	l.hostMu.Lock()
	cached := l.hostName
	justWentLive := living && (!l.liveStatusKnown || !l.lastLiveStatus)
	l.lastLiveStatus = living
	l.liveStatusKnown = true
	needRefresh := cached == "" || justWentLive || l.forceHostNameRefresh ||
		now.Sub(l.hostNameAttemptAt) >= hostNameRefreshInterval
	if needRefresh {
		l.hostNameAttemptAt = now
		l.forceHostNameRefresh = false
	}
	l.hostMu.Unlock()

	if !needRefresh {
		return cached, nil
	}

	hostName, err := l.fetchHostName(realID, cookieKVs)
	if err != nil {
		if cached == "" {
			return "", err
		}
		l.GetLogger().WithError(err).Warn("获取主播名失败，沿用上次获取的主播名")
		return cached, nil
	}

	l.hostMu.Lock()
	l.hostName = hostName
	l.hostMu.Unlock()
	return hostName, nil
}

// fetchHostName 请求主播信息接口获取主播名。
func (l *Live) fetchHostName(realID string, cookieKVs map[string]string) (string, error) {
	resp, err := l.RequestSession.Get(
		userApiUrl,
		biliWebUserAgent,
		requests.Query("roomid", realID),
		requests.Cookies(cookieKVs),
	)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("response code %d from user api", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil {
		return "", err
	}
	if code := gjson.GetBytes(body, "code").Int(); code != 0 {
		return "", fmt.Errorf("error code %d from user api", code)
	}
	hostName := gjson.GetBytes(body, "data.info.uname").String()
	if hostName == "" {
		// 接口成功但没有主播名同样视为失败，交给调用方沿用缓存或报错，
		// 不能让空主播名进入录制路径。
		return "", errors.New("empty uname from user api")
	}
	return hostName, nil
}

func (l *Live) GetStreamInfos() (infos []*live.StreamUrlInfo, err error) {
	if l == nil {
		return nil, live.ErrRoomUrlIncorrect
	}
	options := l.GetOptions()
	realID, err := l.ensureRealID(options)
	if err != nil {
		return nil, err
	}
	cookieKVs := l.cookieKVs(options)

	config := configs.GetCurrentConfig()
	if config == nil {
		return nil, live.ErrRoomNotExist
	}

	qn := 10000
	resolvedConfig := config.GetEffectiveConfigForRoom(l.GetRawUrl())
	if resolvedConfig.StreamPreference.Quality != nil {
		preferredQn := getQnFromQuality(*resolvedConfig.StreamPreference.Quality)
		if preferredQn > 0 {
			qn = preferredQn
		}
	}
	apiUrl := liveApiUrlv2
	query := fmt.Sprintf("?room_id=%s&protocol=0,1&format=0,1,2&codec=0,1&qn=%d&platform=web&ptype=8&dolby=5&panorama=1", realID, qn)
	agent := biliWebUserAgent

	// for audio only use android api
	if options != nil && options.AudioOnly {
		params := map[string]string{
			"appkey":      "iVGUTjsxvpLeuDCf",
			"build":       "6310200",
			"codec":       "0,1",
			"device":      "android",
			"device_name": "ONEPLUS",
			"dolby":       "5",
			"format":      "0,2",
			"only_audio":  "1",
			"platform":    "android",
			"protocol":    "0,1",
			"room_id":     realID,
			"qn":          strconv.Itoa(options.Quality),
		}
		values := url.Values{}
		for key, value := range params {
			values.Add(key, value)
		}
		query = "?" + values.Encode()
		apiUrl = appLiveApiUrlv2
		agent = requests.UserAgent(biliAppAgent)
	}

	resp, err := l.RequestSession.Get(apiUrl+query, agent, requests.Cookies(cookieKVs))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("response code %d from play info api", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}

	return l.parseStreamInfos(body, options)
}

// resolveStreamFormat 根据 B 站流协议名与格式名推导规范化的流格式。
// 返回空字符串表示无法识别或不支持的格式（如 bilipc 等非标准协议流）。
func resolveStreamFormat(protocolName, formatName string) string {
	if protocolName == "http_hls" || formatName == "fmp4" {
		return "hls"
	}
	if formatName == "flv" {
		return "flv"
	}
	return ""
}

// isSupportedStreamURL 判断流地址是否为受支持的 http/https 协议且包含有效主机名。
// 用于过滤 bilipc:// 等非标准协议，避免传入下载器后立即失败并残留 0 字节文件。
func isSupportedStreamURL(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return true
	default:
		return false
	}
}

// parseSupportedStreamURLs 拼装并解析 url_info 列表，仅保留受支持的 http/https 流地址。
// 返回合法流地址列表以及被过滤/跳过的无效条目数量。
func parseSupportedStreamURLs(baseURL string, urlInfos []gjson.Result) (urls []*url.URL, filteredCount int) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil, len(urlInfos)
	}
	urls = make([]*url.URL, 0, len(urlInfos))
	for _, urlInfo := range urlInfos {
		host := strings.TrimSpace(urlInfo.Get("host").String())
		extra := urlInfo.Get("extra").String()
		if host == "" {
			filteredCount++
			continue
		}
		u, err := url.Parse(host + baseURL + extra)
		if err != nil || !isSupportedStreamURL(u) {
			filteredCount++
			continue
		}
		urls = append(urls, u)
	}
	return urls, filteredCount
}

func (l *Live) parseStreamInfos(body []byte, options *live.Options) (infos []*live.StreamUrlInfo, err error) {
	// 获取所有可用流
	infos = make([]*live.StreamUrlInfo, 0)
	skippedUnsupported := 0

	// 解析所有stream、format、codec组合
	gjson.GetBytes(body, "data.playurl_info.playurl.stream").ForEach(func(_, streamValue gjson.Result) bool {
		protocolName := streamValue.Get("protocol_name").String() // "http_stream" or "http_hls"

		streamValue.Get("format").ForEach(func(_, formatValue gjson.Result) bool {
			formatName := formatValue.Get("format_name").String() // "flv" "ts" or "fmp4"
			_ = formatValue.Get("master_url").String()            // 可能为空（HLS没有此字段）

			formatValue.Get("codec").ForEach(func(_, codecValue gjson.Result) bool {
				codecName := codecValue.Get("codec_name").String() // "avc" or "hevc"
				currentQn := int(codecValue.Get("current_qn").Int())
				acceptQns := codecValue.Get("accept_qn").Array() // 可用的其他清晰度
				baseURL := codecValue.Get("base_url").String()
				urlInfos := codecValue.Get("url_info").Array()

				if len(urlInfos) == 0 {
					return true // 继续下一个codec
				}

				// 确定格式类型，跳过无法识别格式的流（format 为空，通常为 bilipc 等非标准协议流）
				format := resolveStreamFormat(protocolName, formatName)
				if format == "" {
					skippedUnsupported += len(urlInfos)
					return true // 继续下一个codec
				}

				// 解析编码
				var codec string
				switch codecName {
				case "avc":
					codec = "h264"
				case "hevc":
					codec = "h265"
				}

				// 构建并过滤受支持的 http/https URLs
				urls, filtered := parseSupportedStreamURLs(baseURL, urlInfos)
				skippedUnsupported += filtered
				if len(urls) == 0 {
					return true
				}

				// 创建StreamUrlInfo
				for urlIndex, u := range urls {
					for _, acceptQnObj := range acceptQns {
						acceptQn := int(acceptQnObj.Int())
						// 确定清晰度
						quality := getQualityName(acceptQn)
						info := &live.StreamUrlInfo{
							Url:                  u,
							Name:                 fmt.Sprintf("%s - %s", quality, format),
							Quality:              quality,
							Format:               format,
							Codec:                codec,
							HeadersForDownloader: l.getHeadersForDownloader(options),

							// 填充用于前端流选择的属性
							AttributesForStreamSelect: map[string]string{
								"画质":          quality,
								"协议":          protocolName,
								"codec":       codec,
								"format_name": formatName,
								"index":       strconv.Itoa(urlIndex),
							},

							IsPlaceHolder: acceptQn != currentQn,
						}

						// 添加到结果
						infos = append(infos, info)
					}
				}

				return true // 继续下一个codec
			})
			return true // 继续下一个format
		})
		return true // 继续下一个stream
	})

	// 如果没有获取到任何流，但响应中确实存在 stream 节点，尝试单流逻辑作为 fallback（例如响应缺失 accept_qn）。
	// fallback 同样校验格式与 http/https 协议，防止已过滤的 bilipc 等非标准流重新漏出。
	if len(infos) == 0 && gjson.GetBytes(body, "data.playurl_info.playurl.stream.#").Int() > 0 {
		if logger := l.GetLogger(); logger != nil {
			logger.Warn("主解析逻辑未获取到任何流，使用 fallback 逻辑")
		}
		if (options == nil || options.Quality == 0) && gjson.GetBytes(body, "data.playurl_info.playurl.stream.1.format.1.codec.#").Int() > 1 {
			if logger := l.GetLogger(); logger != nil {
				logger.Debug("fallback: 尝试 HEVC M3U8 流")
			}
			infos = l.extractFallbackStreamInfos(
				body,
				"data.playurl_info.playurl.stream.1",
				"data.playurl_info.playurl.stream.1.format.1",
				"data.playurl_info.playurl.stream.1.format.1.codec.1",
				options,
			)
		}
		if len(infos) == 0 {
			if logger := l.GetLogger(); logger != nil {
				logger.Debug("fallback: 尝试 AVC FLV 流")
			}
			infos = l.extractFallbackStreamInfos(
				body,
				"data.playurl_info.playurl.stream.0",
				"data.playurl_info.playurl.stream.0.format.0",
				"data.playurl_info.playurl.stream.0.format.0.codec.0",
				options,
			)
		}
	}

	if len(infos) == 0 {
		if skippedUnsupported > 0 {
			return nil, fmt.Errorf("未找到受支持的哔哩哔哩 HTTP/HTTPS 直播流（已过滤 %d 个不支持格式或协议的候选）", skippedUnsupported)
		}
		return nil, fmt.Errorf("未获取到可用的哔哩哔哩直播流")
	}

	return infos, nil
}

// extractFallbackStreamInfos 从指定节点提取受支持的单流 fallback 列表。
func (l *Live) extractFallbackStreamInfos(body []byte, streamPath, formatPath, codecPath string, options *live.Options) []*live.StreamUrlInfo {
	protocolName := gjson.GetBytes(body, streamPath+".protocol_name").String()
	formatName := gjson.GetBytes(body, formatPath+".format_name").String()
	fallbackFormat := resolveStreamFormat(protocolName, formatName)
	if fallbackFormat == "" {
		return nil
	}
	baseURL := gjson.GetBytes(body, codecPath+".base_url").String()
	urlInfos := gjson.GetBytes(body, codecPath+".url_info").Array()
	urls, _ := parseSupportedStreamURLs(baseURL, urlInfos)
	if len(urls) == 0 {
		return nil
	}
	infos := utils.GenUrlInfos(urls, l.getHeadersForDownloader(options))
	for _, info := range infos {
		info.Format = fallbackFormat
	}
	return infos
}

// getQualityName 根据清晰度代码返回清晰度名称
func getQualityName(qn int) string {
	qualityMap := map[int]string{
		30000: "杜比",
		20000: "4K",
		15000: "2K",
		10000: "原画",
		400:   "蓝光",
		250:   "超清",
		150:   "高清",
		80:    "流畅",
	}

	if name, ok := qualityMap[qn]; ok {
		return name
	}
	return fmt.Sprintf("qn%d", qn)
}

func getQnFromQuality(quality string) int {
	qnMap := map[string]int{
		"杜比": 30000,
		"4K": 20000,
		"2K": 15000,
		"原画": 10000,
		"蓝光": 400,
		"超清": 250,
		"高清": 150,
		"流畅": 80,
	}

	if qn, ok := qnMap[quality]; ok {
		return qn
	}
	return 0
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}

// GetRealID returns the resolved real room ID, resolving short IDs if necessary.
func (l *Live) GetRealID() string {
	if l == nil {
		return ""
	}
	realID, err := l.ensureRealID(l.GetOptions())
	if err != nil {
		return ""
	}
	return realID
}

func (l *Live) getHeadersForDownloader(options *live.Options) map[string]string {
	agent := biliWebAgent
	referer := l.GetRawUrl()
	if options != nil && options.AudioOnly {
		agent = biliAppAgent
		referer = ""
	}
	return map[string]string{
		"User-Agent": agent,
		"Referer":    referer,
	}
}
