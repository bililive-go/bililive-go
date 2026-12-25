package huya

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/hr3lxphr6j/requests"
	"github.com/tidwall/gjson"
)

const uaForLol = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"

var downloaderHeadersForLol = func() map[string]string {
	headers := getGeneralHeadersForDownloader()
	headers["User-Agent"] = uaForLol
	return headers
}()

func GetInfo_ForLol(l *Live, body string) (info *live.Info, err error) {
	var (
		strFilter = utils.NewStringFilterChain(utils.ParseUnicode, utils.UnescapeHTMLEntity)
		hostName  = strFilter.Do(utils.Match1(`"nick":"([^"]*)"`, body))
		roomName  = strFilter.Do(utils.Match1(`"introduction":"([^"]*)"`, body))
		status    = strFilter.Do(utils.Match1(`"isOn":([^,]*),`, body))
	)

	if hostName == "" || roomName == "" || status == "" {
		return nil, live.ErrInternalError
	}

	info = &live.Info{
		Live:     l,
		HostName: hostName,
		RoomName: roomName,
		Status:   status == "true",
	}
	return info, nil
}

func GetStreamInfos_ForLol(l *Live) (infos []*live.StreamUrlInfo, err error) {
	resp, err := l.RequestSession.Get(l.Url.String(), requests.UserAgent(uaForLol))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status code: %d", resp.StatusCode)
	}
	body, err := resp.Text()
	if err != nil {
		return nil, err
	}

	tmpStrings := strings.Split(body, `stream: `)
	if len(tmpStrings) < 2 {
		return nil, fmt.Errorf("stream json info not found")
	}
	tmpStreamJsonRawString := strings.Split(tmpStrings[1], `};`)
	if len(tmpStreamJsonRawString) < 1 {
		return nil, fmt.Errorf("stream json info end not found. stream text: %s", tmpStrings[1])
	}
	streamJsonRawString := tmpStreamJsonRawString[0]
	if !gjson.Valid(streamJsonRawString) {
		return nil, fmt.Errorf("streamJsonRawString not valid")
	}
	streamJson := gjson.Parse(streamJsonRawString)
	vMultiStreamInfoJson := streamJson.Get("vMultiStreamInfo").Array()
	if len(vMultiStreamInfoJson) == 0 {
		return nil, fmt.Errorf("vMultiStreamInfo not found")
	}

	streamInfoJsons := streamJson.Get("data.0.gameStreamInfoList").Array()
	if len(streamInfoJsons) == 0 {
		return nil, fmt.Errorf("gameStreamInfoList not found")
	}
	urls, nextCdnIndex, err := selectStreamUrlsFromGameStreamInfoList(streamInfoJsons, l.LastCdnIndex)
	if err != nil {
		return nil, err
	}
	l.setPresenterUID(streamJson.Get("data.0.gameLiveInfo"), streamInfoJsons)
	l.LastCdnIndex = nextCdnIndex
	return l.streamInfos(urls, downloaderHeadersForLol), nil
}

// selectStreamUrlsFromGameStreamInfoList 从 startIndex 开始轮询全部候选流条目，
// 跳过无效条目并收集所有有效流地址（首条保留按 startIndex 轮换语义，其余有效条目作为备用候选）；
// 若全部条目均无效则返回错误。
func selectStreamUrlsFromGameStreamInfoList(streamInfoJsons []gjson.Result, startIndex int) (urls []*url.URL, nextCdnIndex int, err error) {
	if len(streamInfoJsons) == 0 {
		return nil, 0, fmt.Errorf("gameStreamInfoList not found")
	}
	if startIndex < 0 || startIndex >= len(streamInfoJsons) {
		startIndex = 0
	}

	var lastErr error
	firstValidIdx := -1
	for offset := 0; offset < len(streamInfoJsons); offset++ {
		idx := (startIndex + offset) % len(streamInfoJsons)
		itemURLs, itemErr := getStreamUrlsFromGameStreamInfoJson(streamInfoJsons[idx])
		if itemErr != nil {
			lastErr = itemErr
			continue
		}
		if firstValidIdx == -1 {
			firstValidIdx = idx
		}
		urls = append(urls, itemURLs...)
	}

	if len(urls) == 0 {
		return nil, startIndex, fmt.Errorf("未找到有效的虎牙直播流地址（共 %d 条候选，最后错误: %w）", len(streamInfoJsons), lastErr)
	}
	return urls, (firstValidIdx + 1) % len(streamInfoJsons), nil
}

func getStreamUrlsFromGameStreamInfoJson(gameStreamInfoJson gjson.Result) (us []*url.URL, err error) {
	// get streamName
	sStreamName := gameStreamInfoJson.Get("sStreamName").String()
	// get sFlvAntiCode
	sFlvAntiCode := gameStreamInfoJson.Get("sFlvAntiCode").String()
	// get sFlvUrl
	sFlvUrl := gameStreamInfoJson.Get("sFlvUrl").String()

	// 先校验必填字段，避免空值参与签名计算或拼出 "/.flv?..." 等非法地址
	cleanFlvUrl := strings.TrimSpace(sFlvUrl)
	cleanStreamName := strings.TrimSpace(sStreamName)
	if cleanFlvUrl == "" || cleanStreamName == "" {
		return nil, fmt.Errorf("无效的虎牙流信息: sFlvUrl=%q, sStreamName=%q", sFlvUrl, sStreamName)
	}

	query, err := parseAntiCode(sFlvAntiCode, cleanStreamName)
	if err != nil {
		return nil, err
	}
	u, err := buildValidStreamURL(cleanFlvUrl, cleanStreamName, "flv", query)
	if err != nil {
		return nil, err
	}
	return []*url.URL{u}, nil
}

// 网页和 WUP 都可能返回带 fm 的模板。此时 wsSecret 还不是本次播放的最终参数，
// 直接取用可能只收到开头几秒缓存。没有模板时保留上游已生成的完整参数。
func parseAntiCode(anticode, streamName string) (string, error) {
	q, err := url.ParseQuery(anticode)
	if err != nil {
		return "", fmt.Errorf("解析虎牙播放参数失败: %w", err)
	}
	if q.Get("wsTime") == "" {
		return "", fmt.Errorf("虎牙播放参数缺少 wsTime")
	}
	if !q.Has("codec") {
		q.Set("codec", "264")
	}
	if !q.Has("fm") {
		if q.Get("wsSecret") == "" {
			return "", fmt.Errorf("虎牙播放参数缺少 wsSecret")
		}
		return q.Encode(), nil
	}

	decoded, err := base64.StdEncoding.DecodeString(q.Get("fm"))
	if err != nil {
		return "", fmt.Errorf("虎牙播放参数模板解码失败: %w", err)
	}
	fm := string(decoded)
	if q.Get("ctype") == "" || !strings.Contains(fm, "$0") || !strings.Contains(fm, "$1") ||
		!strings.Contains(fm, "$2") || !strings.Contains(fm, "$3") {
		return "", fmt.Errorf("虎牙播放参数模板无效")
	}
	uid := rand.Int63n(99999999999) + 1200000000000
	u := strconv.FormatInt(uid, 10)
	seqid := strconv.FormatInt(time.Now().UnixMilli()+uid, 10)
	const platform = "100"
	ss := getMD5Hash(seqid + "|" + q.Get("ctype") + "|" + platform)
	plain := strings.NewReplacer("$0", u, "$1", streamName, "$2", ss, "$3", q.Get("wsTime")).Replace(fm)
	q.Del("fm")
	q.Set("wsSecret", getMD5Hash(plain))
	q.Set("seqid", seqid)
	q.Set("ver", "1")
	q.Set("u", u)
	q.Set("t", platform)
	q.Set("sv", "2405220949")
	q.Set("sdk_sid", u)
	return q.Encode(), nil
}

func getMD5Hash(text string) string {
	hash := md5.Sum([]byte(text))
	return hex.EncodeToString(hash[:])
}
