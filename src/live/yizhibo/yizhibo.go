package yizhibo

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
)

const (
	domain = "www.yizhibo.com"
	cnName = "一直播"

	apiUrl = "http://www.yizhibo.com/live/h5api/get_basic_live_info"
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

func (l *Live) parseSCID() (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	paths := strings.Split(l.Url.Path, "/")
	if len(paths) < 3 || strings.TrimSpace(paths[1]) == "" || strings.TrimSpace(paths[2]) == "" {
		return "", live.ErrRoomUrlIncorrect
	}
	scid := strings.Split(paths[2], ".")[0]
	if strings.TrimSpace(scid) == "" {
		return "", live.ErrRoomUrlIncorrect
	}
	return scid, nil
}

func (l *Live) requestRoomInfo() ([]byte, error) {
	scid, err := l.parseSCID()
	if err != nil {
		return nil, err
	}
	resp, err := l.RequestSession.Get(apiUrl, live.CommonUserAgent, requests.Query("scid", scid))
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
	if gjson.GetBytes(body, "result").Int() != 1 {
		return nil, live.ErrRoomNotExist
	}
	return body, nil
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	data, err := l.requestRoomInfo()
	if err != nil {
		return nil, err
	}
	info = &live.Info{
		Live:     l,
		HostName: gjson.GetBytes(data, "data.nickname").String(),
		RoomName: gjson.GetBytes(data, "data.live_title").String(),
		Status:   gjson.GetBytes(data, "data.status").Int() == 10,
	}
	return info, nil
}

func (l *Live) GetStreamUrls() (us []*url.URL, err error) {
	if _, err := l.parseSCID(); err != nil {
		return nil, err
	}
	resp, err := l.RequestSession.Get(l.GetRawUrl(), live.CommonUserAgent)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := resp.Text()
	if err != nil {
		return nil, err
	}
	return utils.GenUrls(utils.Match1(`play_url:"(.*?)",?`, body))
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}
