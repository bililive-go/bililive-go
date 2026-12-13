package douyin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/tools"
)

var btoolsConsts = struct {
	port      int
	authToken string
}{
	port:      tools.BToolsPort,
	authToken: tools.BToolsAuthToken,
}

// btoolsClient 访问本地 bililive-tools 服务的专用客户端。
//
// 不能用 http.DefaultClient：它没有超时，本地服务一旦卡住（而不是报错），
// 调用方会永久阻塞，直播间轮询 goroutine 会不断堆积。
// 本地接口还会等待抖音上游及端点回退；15 秒是整次调用的预算。
var btoolsClient = &http.Client{
	Timeout: 15 * time.Second,
}

// doBToolsRequest 向本地 bililive-tools 服务发起一次带鉴权的 GET 请求。
// 返回的 body 已经读取完毕并关闭，调用方直接解析即可。
func doBToolsRequest(endpoint string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", btoolsConsts.authToken)

	resp, err := btoolsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readBToolsError(resp)
	}

	return io.ReadAll(resp.Body)
}

type ChannelInfo struct {
	Id     string `json:"id"`
	Title  string `json:"title"`
	Owner  string `json:"owner"`
	Avatar string `json:"avatar"`
	Uid    string `json:"uid"`
}

type liveInfoResp struct {
	Title  string `json:"title"`
	Owner  string `json:"owner"`
	Living bool   `json:"living"`
}

type streamInfoResp struct {
	Stream  string         `json:"stream"`
	Streams []btoolsStream `json:"streams"`
}

type btoolsStream struct {
	Quality    string  `json:"quality"`
	Name       string  `json:"name"`
	Format     string  `json:"format"`
	URL        string  `json:"url"`
	OnlyAudio  bool    `json:"onlyAudio"`
	Codec      string  `json:"codec"`
	Resolution string  `json:"resolution"`
	BitRate    int     `json:"bitRate"` // 抖音返回 bit/s
	FPS        float64 `json:"fps"`
}

func NewBtoolsLive(live *Live) *btoolsLive {
	return &btoolsLive{Live: live}
}

type btoolsLive struct {
	*Live
	mu     sync.Mutex
	roomId string
}

// 首次状态查询、录制和手动刷新可能并发请求同一个短链。只缓存成功解析的房间号。
func (l *btoolsLive) ensureChannelInfo() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.roomId != "" {
		return nil
	}
	channelInfo, err := l.fetchChannelInfo()
	if err != nil {
		return err
	}
	if channelInfo.Id == "" {
		return fmt.Errorf("无法获取频道信息")
	}
	l.roomId = channelInfo.Id
	return nil
}

func (l *btoolsLive) fetchChannelInfo() (channelInfo ChannelInfo, err error) {
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/bgo/channel-info?url=%s", btoolsConsts.port, url.QueryEscape(l.Url.String()))
	body, err := doBToolsRequest(endpoint)
	if err != nil {
		return
	}
	err = json.Unmarshal(body, &channelInfo)
	return
}

func (l *btoolsLive) fetchLiveInfo() (liveInfo liveInfoResp, err error) {
	if err = l.ensureChannelInfo(); err != nil {
		return
	}

	endpoint := fmt.Sprintf("http://127.0.0.1:%d/bgo/live-info?platform=douyin&roomId=%s", btoolsConsts.port, url.QueryEscape(l.roomId))
	body, err := doBToolsRequest(endpoint)
	if err != nil {
		return liveInfo, err
	}
	if err = json.Unmarshal(body, &liveInfo); err != nil {
		return liveInfo, err
	}
	return liveInfo, nil
}

func (l *btoolsLive) fetchStreamInfo() (streamInfo streamInfoResp, err error) {
	if err = l.ensureChannelInfo(); err != nil {
		return
	}

	endpoint := fmt.Sprintf("http://127.0.0.1:%d/bgo/stream-info?platform=douyin&streams=1&roomId=%s", btoolsConsts.port, url.QueryEscape(l.roomId))
	body, err := doBToolsRequest(endpoint)
	if err != nil {
		return streamInfo, err
	}
	if err = json.Unmarshal(body, &streamInfo); err != nil {
		return streamInfo, err
	}
	return streamInfo, nil
}

func (l *btoolsLive) GetInfo() (*live.Info, error) {
	info, err := l.fetchLiveInfo()
	if err != nil {
		return nil, err
	}
	return &live.Info{Live: l.Live, Status: info.Living, HostName: info.Owner, RoomName: info.Title}, nil
}

func (l *btoolsLive) GetStreamInfos() ([]*live.StreamUrlInfo, error) {
	resp, err := l.fetchStreamInfo()
	if err != nil {
		return nil, err
	}
	return resp.streamInfos()
}

func parseStreamURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	return u
}

// 两个维度都有效时才采用标称值，确保在 32 位平台及计算总像素时也不会溢出。
func parseStreamResolution(resolution string) (int, int) {
	w, h, _ := strings.Cut(resolution, "x")
	width, wErr := strconv.ParseUint(w, 10, 31)
	height, hErr := strconv.ParseUint(h, 10, 31)
	if wErr != nil || hErr != nil || width == 0 || height == 0 {
		return 0, 0
	}
	return int(width), int(height)
}

func (resp streamInfoResp) streamInfos() ([]*live.StreamUrlInfo, error) {
	streams := make([]*live.StreamUrlInfo, 0, len(resp.Streams))
	seen := make(map[string]bool)
	indices := make(map[string]int)
	for _, s := range resp.Streams {
		if s.Quality == "" || (s.Format != "flv" && s.Format != "hls") {
			continue
		}
		u := parseStreamURL(s.URL)
		if u == nil || ((s.OnlyAudio || u.Query().Get("only_audio") == "1") && s.Quality != "ao") {
			continue
		}
		key := s.Quality + "/" + s.Format
		if seen[key+s.URL] {
			continue
		}
		seen[key+s.URL] = true
		// 首条线路也要显式给出 0，房间偏好才能覆盖从平台继承的其他线路。
		attrs := map[string]string{"画质": s.Quality, "format_name": s.Format, "index": strconv.Itoa(indices[key])}
		indices[key]++
		codec := strings.ToLower(s.Codec)
		switch codec {
		case "264", "avc":
			codec = "h264"
		case "265", "hevc":
			codec = "h265"
		}
		if codec != "" {
			attrs["codec"] = codec
		}
		width, height := parseStreamResolution(s.Resolution)
		streams = append(streams, &live.StreamUrlInfo{
			Url: u, Name: s.Name, Description: s.Name, Quality: s.Quality, Format: s.Format,
			Codec: codec, Width: width, Height: height, FrameRate: s.FPS, Bitrate: s.BitRate / 1000,
			AttributesForStreamSelect: attrs,
		})
	}
	if len(streams) != 0 {
		return streams, nil
	}

	// 固定旧工具时只有 stream，无法推断档位和编码。不要把新接口明确排除的音频地址重新带回。
	if u := parseStreamURL(resp.Stream); u != nil && len(resp.Streams) == 0 {
		return []*live.StreamUrlInfo{{Url: u}}, nil
	}
	return nil, fmt.Errorf("抖音未返回可用的直播流")
}
