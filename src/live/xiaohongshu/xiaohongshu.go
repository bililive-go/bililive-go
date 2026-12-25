package xiaohongshu

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"
)

const (
	domain = "www.xiaohongshu.com"
	cnName = "小红书"

	roomUrl    = "https://www.xiaohongshu.com/livestream"
	roomApiUrl = "https://www.xiaohongshu.com/api/sns/red/live/app/v1/ecology/outside/share_info"
	streamUrl  = "https://live-source-play-hw.xhscdn.com/live"

	userAgent = "Mozilla/5.0 (Linux; Android 11; SAMSUNG SM-G973U) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/14.2 Chrome/87.0.4280.141 Mobile Safari/537.36"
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

type Live struct {
	internal.BaseLive
}

func (l *Live) parseRoomID() (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	trimmed := strings.TrimRight(l.Url.Path, "/")
	pathParts := strings.Split(trimmed, "/")
	roomID := strings.TrimSpace(pathParts[len(pathParts)-1])
	if roomID == "" {
		return "", live.ErrRoomUrlIncorrect
	}
	return roomID, nil
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	roomId, err := l.parseRoomID()
	if err != nil {
		return nil, err
	}

	cookieKVs := make(map[string]string)
	if opts := l.GetOptions(); opts != nil && opts.Cookies != nil {
		for _, item := range opts.Cookies.Cookies(l.Url) {
			cookieKVs[item.Name] = item.Value
		}
	}

	headers := map[string]any{
		"User-Agent":      userAgent,
		"Accept":          "application/json, text/plain, */*",
		"Accept-Language": "zh-CN,zh;q=0.8,zh-TW;q=0.7,zh-HK;q=0.5,en-US;q=0.3,en;q=0.2",
		"Referer":         "https://www.xiaohongshu.com/hina/livestream/" + roomId,
	}

	resp, err := l.RequestSession.Get(
		roomApiUrl,
		requests.Query("room_id", roomId),
		requests.Cookies(cookieKVs),
		requests.Headers(headers),
	)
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
	if gjson.GetBytes(body, "code").Int() != 0 {
		return nil, live.ErrRoomNotExist
	}

	homeUrl := fmt.Sprintf("%s/%s", roomUrl, roomId)
	response, err := l.RequestSession.Get(homeUrl,
		requests.Cookies(cookieKVs),
		requests.Headers(headers),
	)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, live.ErrRoomNotExist
	}
	homeBody, err := response.Text()
	if err != nil {
		return nil, err
	}
	info = &live.Info{
		Live:     l,
		HostName: gjson.GetBytes(body, "data.host_info.nickname").String(),
		RoomName: gjson.GetBytes(body, "data.room.name").String(),
		// 小红书直播间开没开播，status都为0
		//Status:   gjson.GetBytes(body, "data.room.status").Int() == 0
		Status: !strings.Contains(homeBody, "直播已结束"),
	}

	return
}

func (l *Live) GetStreamUrls() (us []*url.URL, err error) {
	roomId, err := l.parseRoomID()
	if err != nil {
		return nil, err
	}

	// 不用appuid也能播
	//appUIDRegex := regexp.MustCompile(`appuid=(.*?)&`)
	//appUIDMatch := appUIDRegex.FindStringSubmatch(roomUrl)
	//if len(appUIDMatch) < 2 {
	//	return nil, live.ErrRoomUrlIncorrect
	//}
	//appuid := appUIDMatch[1]
	//flvURL := fmt.Sprintf("http://live-play.xhscdn.com/live/%s.flv?uid=%s", roomId, appuid)
	mobileUrl := fmt.Sprintf("%s/%s.flv", streamUrl, roomId)
	u, err := url.Parse(mobileUrl)
	if err != nil {
		return nil, err
	}

	return []*url.URL{u}, nil
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}
