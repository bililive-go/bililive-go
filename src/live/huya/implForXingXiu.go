package huya

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"
)

const uaForXingXiu = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.49(0x18003137) NetType/WIFI Language/zh_CN WeChat/8.0.49.33 CFNetwork/1474 Darwin/23.0.0"

var downloaderHeadersForXingXiu = func() map[string]string {
	headers := getGeneralHeadersForDownloader()
	headers["User-Agent"] = uaForXingXiu
	return headers
}()

func GetInfo_ForXingXiu(l *Live, body string) (info *live.Info, err error) {
	res, err := l.getJsonFromBody(body)
	if err != nil {
		return nil, err
	}

	if res := utils.Match1("该主播不存在！", res.String()); res != "" {
		return nil, live.ErrRoomNotExist
	}

	var (
		hostName = res.Get("data.liveData.nick").String()
		roomName = res.Get("data.liveData.introduction").String()
		status   = res.Get("data.realLiveStatus").String()
	)

	if hostName == "" || roomName == "" || status == "" {
		return nil, live.ErrInternalError
	}

	info = &live.Info{
		Live:     l,
		HostName: hostName,
		RoomName: roomName,
		Status:   status == "ON",
	}
	return info, nil
}

func GetStreamInfos_ForXingXiu(l *Live) (infos []*live.StreamUrlInfo, err error) {
	body, err := l.GetHtmlBody()
	if err != nil {
		return nil, err
	}

	data, err := l.getJsonFromBody(body)
	if err != nil {
		return nil, err
	}

	streamInfoList := data.Get("data.stream.baseSteamInfoList").Array()
	res, err := getStreamUrlsFromXingXiuStreamInfoList(streamInfoList)
	if err != nil {
		return nil, err
	}
	l.setPresenterUID(data.Get("data.liveData"), streamInfoList)
	infos = utils.GenUrlInfos(res, downloaderHeadersForXingXiu)
	return infos, nil
}

// getStreamUrlsFromXingXiuStreamInfoList 遍历星秀接口返回的候选流列表，
// 跳过无效条目并优先将有效的 TX CDN 流排在前面；若全部条目均无效则返回错误。
func getStreamUrlsFromXingXiuStreamInfoList(streamInfoList []gjson.Result) ([]*url.URL, error) {
	if len(streamInfoList) == 0 {
		return nil, fmt.Errorf("streamInfoList 为空")
	}

	var (
		txUrls    []*url.URL
		otherUrls []*url.URL
		lastErr   error
	)
	for _, info := range streamInfoList {
		u, err := buildXingXiuStreamURL(info)
		if err != nil {
			lastErr = err
			continue
		}
		// 优先使用 TX cdn
		if info.Get("sCdnType").String() == "TX" {
			txUrls = append(txUrls, u)
		} else {
			otherUrls = append(otherUrls, u)
		}
	}

	total := len(txUrls) + len(otherUrls)
	if total == 0 {
		return nil, fmt.Errorf("未找到有效的虎牙直播流地址（共 %d 条候选，最后错误: %w）", len(streamInfoList), lastErr)
	}
	urls := make([]*url.URL, 0, total)
	urls = append(urls, txUrls...)
	urls = append(urls, otherUrls...)
	return urls, nil
}

func buildXingXiuStreamURL(streamInfoObj gjson.Result) (*url.URL, error) {
	sFlvUrl := streamInfoObj.Get("sFlvUrl").String()
	sStreamName := streamInfoObj.Get("sStreamName").String()
	sFlvUrlSuffix := streamInfoObj.Get("sFlvUrlSuffix").String()
	sFlvAntiCode := streamInfoObj.Get("sFlvAntiCode").String()

	// 如果选择的是 TX，执行额外的字符串替换
	if streamInfoObj.Get("sCdnType").String() == "TX" {
		sFlvAntiCode = strings.Replace(sFlvAntiCode, "&ctype=tars_mp", "&ctype=huya_webh5", 1)
		sFlvAntiCode = strings.Replace(sFlvAntiCode, "&fs=bhct", "&fs=bgct", 1)
	}

	return buildValidStreamURL(sFlvUrl, sStreamName, sFlvUrlSuffix, sFlvAntiCode)
}

func (l *Live) getJsonFromBody(htmlBody string) (result *gjson.Result, err error) {
	strFilter := utils.NewStringFilterChain(utils.ParseUnicode, utils.UnescapeHTMLEntity)
	rjson := strFilter.Do(utils.Match1(`stream: (\{"data".*?),"iWebDefaultBitRate"`, htmlBody)) + "}"
	gj := gjson.Parse(rjson)

	roomId := gj.Get("data.0.gameLiveInfo.profileRoom").String()
	params := make(map[string]string)
	params["m"] = "Live"
	params["do"] = "profileRoom"
	params["roomid"] = roomId
	params["showSecret"] = "1"

	headers := make(map[string]any)
	headers["User-Agent"] = uaForXingXiu
	headers["xweb_xhr"] = "1"
	headers["referer"] = "https://servicewechat.com/wx74767bf0b684f7d3/301/page-frame.html"
	headers["accept-language"] = "zh-CN,zh;q=0.9"
	resp, err := l.RequestSession.Get("https://mp.huya.com/cache.php", requests.Headers(headers), requests.Queries(params), requests.UserAgent(uaForXingXiu))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, live.ErrRoomNotExist
	}
	body, err := resp.Text()
	if err != nil {
		return nil, err
	}
	res := gjson.Parse(body)
	return &res, nil
}
