package huya

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/tidwall/gjson"
)

const (
	domain = "www.huya.com"
	cnName = "虎牙"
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
	getInfoMethodIndex        int
	getStreamInfosMethodIndex int
	LastCdnIndex              int
	presenterUID              atomic.Int64
}

// GetRoomID 返回虎牙弹幕订阅使用的主播 UID。网址里的房间号或别名不能用于订阅。
func (l *Live) GetRoomID() string {
	if uid := l.presenterUID.Load(); uid > 0 {
		return strconv.FormatInt(uid, 10)
	}
	return ""
}

// 两种取流接口都带有主播信息，复用当前取流结果，避免为弹幕再次请求房间页。
func (l *Live) setPresenterUID(info gjson.Result, streams []gjson.Result) {
	uid := info.Get("uid").Int()
	if uid <= 0 {
		for _, stream := range streams {
			if uid = stream.Get("lPresenterUid").Int(); uid > 0 {
				break
			}
		}
	}
	l.presenterUID.Store(uid)
}

type GetInfoMethod func(l *Live, body string) (*live.Info, error)
type GetStreamInfosMethod func(l *Live) ([]*live.StreamUrlInfo, error)

var GetInfoMethodList = []GetInfoMethod{
	GetInfo_ForXingXiu,
	GetInfo_ForLol,
}

var GetStreamInfosMethodList = []GetStreamInfosMethod{
	GetStreamInfos_ForXingXiu,
	GetStreamInfos_ForLol,
}

func (l *Live) GetHtmlBody() (htmlBody string, err error) {
	html, err := l.RequestSession.Get(l.Url.String(), live.CommonUserAgent)
	if err != nil {
		return
	}
	defer html.Body.Close()
	if html.StatusCode != http.StatusOK {
		err = fmt.Errorf("status code: %d", html.StatusCode)
		return
	}
	htmlBody, err = html.Text()
	return
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	body, err := l.GetHtmlBody()
	if err != nil {
		return nil, err
	}

	if res := utils.Match1("哎呀，虎牙君找不到这个主播，要不搜索看看？", body); res != "" {
		return nil, live.ErrRoomNotExist
	}

	if strings.Contains(body, "该主播涉嫌违规，正在整改中") {
		return &live.Info{
			Live:     l,
			HostName: "该主播涉嫌违规，正在整改中",
			RoomName: "该主播涉嫌违规，正在整改中",
			Status:   false,
		}, nil
	}

	getInfoMethodCount := len(GetInfoMethodList)
	if getInfoMethodCount == 0 {
		return nil, fmt.Errorf("no GetInfoMethod")
	}

	if l.getInfoMethodIndex >= getInfoMethodCount {
		l.getInfoMethodIndex = 0
	}

	info, err = GetInfoMethodList[l.getInfoMethodIndex](l, body)
	l.getInfoMethodIndex++
	return
}

func (l *Live) GetStreamInfos() (infos []*live.StreamUrlInfo, err error) {
	getStreamUrlsMethodCount := len(GetStreamInfosMethodList)
	if getStreamUrlsMethodCount == 0 {
		return nil, fmt.Errorf("no GetStreamUrlsMethod")
	}

	if l.getStreamInfosMethodIndex >= getStreamUrlsMethodCount {
		l.getStreamInfosMethodIndex = 0
	}

	infos, err = GetStreamInfosMethodList[l.getStreamInfosMethodIndex](l)
	l.getStreamInfosMethodIndex++
	return
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}

func getGeneralHeadersForDownloader() map[string]string {
	return map[string]string{
		"Accept":          `text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8`,
		"Accept-Encoding": `gzip, deflate`,
		"Accept-Language": `zh-CN,zh;q=0.8,en-US;q=0.5,en;q=0.3`,
	}
}

// validateStreamURL 校验流地址必须为合法的 http 或 https URL，且包含非空主机名，
// 防止 "/.flv?..." 等相对路径或非法 scheme 流入下载器。
func validateStreamURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("解析虎牙流地址失败: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("无效的虎牙流地址: %q", rawURL)
	}
	return u, nil
}

// buildValidStreamURL 校验流核心字段并拼接解析为合法的 http/https 流地址。
// sFlvUrl 或 sStreamName 为空（含纯空白）时返回错误；suffix 为空时默认回退为 "flv"；
// query 为空（含纯空白）时不拼接多余的 "?"。
func buildValidStreamURL(sFlvUrl, sStreamName, suffix, query string) (*url.URL, error) {
	baseURL := strings.TrimSpace(sFlvUrl)
	streamName := strings.TrimSpace(sStreamName)
	if baseURL == "" || streamName == "" {
		return nil, fmt.Errorf("无效的虎牙流信息: sFlvUrl=%q, sStreamName=%q", sFlvUrl, sStreamName)
	}
	cleanSuffix := strings.TrimSpace(suffix)
	if cleanSuffix == "" {
		cleanSuffix = "flv"
	}

	rawURL := fmt.Sprintf("%s/%s.%s", strings.TrimRight(baseURL, "/"), streamName, cleanSuffix)
	if cleanQuery := strings.TrimSpace(query); cleanQuery != "" {
		rawURL = fmt.Sprintf("%s?%s", rawURL, cleanQuery)
	}
	return validateStreamURL(rawURL)
}
