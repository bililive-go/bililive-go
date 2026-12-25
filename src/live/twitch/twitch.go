package twitch

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/singleflight"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
)

const (
	domain = "www.twitch.tv"
	cnName = "twitch"

	clientId      = "jzkbprff40iqj646a697cyrvl0zt2m6"
	channelApiUrl = "https://api.twitch.tv/kraken/channels/%s"
	liveBaseUrl   = "https://usher.ttvnw.net/api/channel/hls/%s.m3u8"
	streamApiUrl  = "https://api.twitch.tv/kraken/streams/%s"
	tokenApiUrl   = "https://api.twitch.tv/api/channels/%s/access_token"

	v5Header   = "application/vnd.twitchtv.v5+json"
	userApiUrl = "https://api.twitch.tv/kraken/users?login=%s"
)

func init() {
	live.Register(domain, new(builder))
}

type builder struct{}

func (b *builder) Build(url *url.URL) (live.Live, error) {
	return &Live{
		BaseLive: internal.NewBaseLive(url),
	}, nil
}

type twitchIdentity struct {
	userID   string
	hostName string
	roomName string
}

type Live struct {
	internal.BaseLive
	// mu 保护 userId、hostName 与 roomName 并发读写；infoGroup 合并并发初始化请求且不持锁跨网络 I/O。
	mu                         sync.RWMutex
	infoGroup                  singleflight.Group
	userId, hostName, roomName string
}

func (l *Live) getCachedIdentity() twitchIdentity {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return twitchIdentity{
		userID:   l.userId,
		hostName: l.hostName,
		roomName: l.roomName,
	}
}

func (l *Live) fetchInfo() (twitchIdentity, error) {
	if l == nil || l.Url == nil {
		return twitchIdentity{}, live.ErrRoomUrlIncorrect
	}
	paths := strings.Split(l.Url.Path, "/")
	if len(paths) < 2 || strings.TrimSpace(paths[1]) == "" {
		return twitchIdentity{}, live.ErrRoomUrlIncorrect
	}
	chanId := paths[1]
	userResp, err := l.RequestSession.Get(fmt.Sprintf(userApiUrl, chanId), live.CommonUserAgent,
		requests.Header("client-id", clientId), requests.Header("Accept", v5Header))
	if err != nil {
		return twitchIdentity{}, err
	}
	defer userResp.Body.Close()
	body, err := userResp.Bytes()
	if err != nil {
		return twitchIdentity{}, err
	}
	if userResp.StatusCode != http.StatusOK {
		return twitchIdentity{}, live.ErrRoomNotExist
	}
	if gjson.GetBytes(body, "_total").Int() < 1 {
		return twitchIdentity{}, live.ErrRoomNotExist
	}
	users := gjson.GetBytes(body, "users").Array()
	if len(users) == 0 {
		return twitchIdentity{}, live.ErrRoomNotExist
	}
	userID := strings.TrimSpace(users[0].Get("_id").String())
	if userID == "" {
		return twitchIdentity{}, live.ErrRoomNotExist
	}

	resp, err := l.RequestSession.Get(fmt.Sprintf(channelApiUrl, userID), live.CommonUserAgent,
		requests.Header("client-id", clientId), requests.Header("Accept", v5Header))
	if err != nil {
		return twitchIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return twitchIdentity{}, live.ErrRoomNotExist
	}
	body, err = resp.Bytes()
	if err != nil {
		return twitchIdentity{}, err
	}
	hostName := strings.TrimSpace(gjson.GetBytes(body, "name").String())
	if hostName == "" {
		return twitchIdentity{}, live.ErrRoomNotExist
	}
	return twitchIdentity{
		userID:   userID,
		hostName: hostName,
		roomName: gjson.GetBytes(body, "status").String(),
	}, nil
}

// 在稳定身份字段（userId 或 hostName）为空时执行，在 live 有效时再从 stream api 解析实时标题。
func (l *Live) ensureInfo() (twitchIdentity, error) {
	if l == nil || l.Url == nil {
		return twitchIdentity{}, live.ErrRoomUrlIncorrect
	}
	cached := l.getCachedIdentity()
	if cached.userID != "" && cached.hostName != "" {
		return cached, nil
	}

	v, err, _ := l.infoGroup.Do("info", func() (any, error) {
		cached := l.getCachedIdentity()
		if cached.userID != "" && cached.hostName != "" {
			return cached, nil
		}
		resolved, err := l.fetchInfo()
		if err != nil {
			return twitchIdentity{}, err
		}
		l.mu.Lock()
		l.userId = resolved.userID
		l.hostName = resolved.hostName
		// 仅在尚未记录标题时填入初始标题，避免覆盖 GetInfo 并发写入的最新直播标题。
		if l.roomName == "" {
			l.roomName = resolved.roomName
		} else {
			resolved.roomName = l.roomName
		}
		l.mu.Unlock()
		return resolved, nil
	})
	if err != nil {
		return twitchIdentity{}, err
	}
	return v.(twitchIdentity), nil
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	id, err := l.ensureInfo()
	if err != nil {
		return nil, err
	}
	resp, err := l.RequestSession.Get(fmt.Sprintf(streamApiUrl, id.userID), live.CommonUserAgent,
		requests.Header("client-id", clientId), requests.Header("Accept", v5Header))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, live.ErrRoomNotExist
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}
	roomName := id.roomName
	status := gjson.GetBytes(body, "stream").String() != ""
	if status {
		roomName = gjson.GetBytes(body, "stream.channel.status").String()
		l.mu.Lock()
		l.roomName = roomName
		l.mu.Unlock()
	}
	info = &live.Info{
		Live:     l,
		HostName: id.hostName,
		RoomName: roomName,
		Status:   status,
	}
	return info, nil
}

func (l *Live) GetStreamUrls() (us []*url.URL, err error) {
	id, err := l.ensureInfo()
	if err != nil {
		return nil, err
	}
	resp, err := l.RequestSession.Get(fmt.Sprintf(tokenApiUrl, id.hostName), live.CommonUserAgent, requests.Header("client-id", clientId))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, live.ErrRoomNotExist
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}
	var (
		token = gjson.GetBytes(body, "token").String()
		sig   = gjson.GetBytes(body, "sig").String()
		p     = fmt.Sprintf("%d", rand.Intn(9000000)+1000000)
	)
	u, err := url.Parse(fmt.Sprintf(liveBaseUrl, id.hostName))
	if err != nil {
		return nil, err
	}
	v := url.Values{}
	v.Add("allow_source", "true")
	v.Add("allow_audio_only", "true")
	v.Add("allow_spectre", "true")
	v.Add("p", p)
	v.Add("player", "twitchweb")
	v.Add("segment_preference", "4")
	v.Add("sig", sig)
	v.Add("token", token)
	u.RawQuery = v.Encode()
	return []*url.URL{u}, nil
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}
