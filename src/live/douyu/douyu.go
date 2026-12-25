package douyu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/hr3lxphr6j/requests"
	"golang.org/x/sync/singleflight"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/bililive-go/bililive-go/src/pkg/utils"

	"github.com/robertkrimen/otto"
	uuid "github.com/satori/go.uuid"
	"github.com/tidwall/gjson"
)

/*
From https://github.com/zhangn1985/ykdl

Thanks
*/
const (
	domain = "www.douyu.com"
	cnName = "斗鱼"

	liveInfoUrl = "https://www.douyu.com/betard"
	liveEncUrl  = "https://www.douyu.com/swf_api/homeH5Enc"
	liveAPIUrl  = "https://www.douyu.com/lapi/live/getH5Play"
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

var (
	cryptoJS          []byte
	cryptoJSMu        sync.RWMutex
	cryptoJSLoadGroup singleflight.Group
	// cryptoJSRequestTimeout 单个 CryptoJS CDN 请求的超时上限，避免挂死连接拖慢降级切换。
	cryptoJSRequestTimeout = 10 * time.Second
	// cryptoJSCDNURLs 为可替换变量，便于测试全部 CDN 不可用与后续重试。
	cryptoJSCDNURLs = []string{
		"https://cdnjs.cloudflare.com/ajax/libs/crypto-js/3.1.9-1/crypto-js.min.js",
		"https://cdn.jsdelivr.net/npm/crypto-js@3.1.9-1/crypto-js.min.js",
		"https://cdn.staticfile.org/crypto-js/3.1.9-1/crypto-js.min.js",
		"https://cdn.bootcdn.net/ajax/libs/crypto-js/3.1.9-1/crypto-js.min.js",
	}

	douyuRoomIDRegs = []string{
		`\$ROOM\.room_id\s*=\s*(\d+)`,
		`room_id\s*=\s*(\d+)`,
		`"room_id.?":(\d+)`,
		`data-onlineid=(\d+)`,
	}
	workflowReg = `function ub98484234\(.+?\Weval\((\w+)\);`
	jsDomTmpl   = template.Must(template.New("jsDom").Parse(`
		{{.DebugMessages}} = { {{.DecryptedCodes}}: []};
		if (!this.window) {window = {};}
		if (!this.document) {document = {};}
	`))
	jsPatchTmpl = template.Must(template.New("jsPatch").Parse(`
		{{.DebugMessages}}.{{.DecryptedCodes}}.push({{.Workflow}});
		var patchCode = function(workflow) {
			var testVari = /(\w+)=(\w+)\([\w\+]+\);.*?(\w+)="\w+";/.exec(workflow);
			if (testVari && testVari[1] == testVari[2]) {
				{{.Workflow}} += testVari[1] + "[" + testVari[3] + "] = function() {return true;};";
			}
		};
		patchCode({{.Workflow}});
		var subWorkflow = /(?:\w+=)?eval\((\w+)\)/.exec({{.Workflow}});
		if (subWorkflow) {
			var subPatch = (
				"{{.DebugMessages}}.{{.DecryptedCodes}}.push('sub workflow: ' + subWorkflow);" +
				"patchCode(subWorkflow);"
			).replace(/subWorkflow/g, subWorkflow[1]) + subWorkflow[0];
			{{.Workflow}} = {{.Workflow}}.replace(subWorkflow[0], subPatch);
		}
		eval({{.Workflow}});
	`))
	jsDebugTmpl = template.Must(template.New("jsDebug").Parse(`
		var {{.Ub98484234}} = ub98484234;
		ub98484234 = function(p1, p2, p3) {
			try {
				var resoult = {{.Ub98484234}}(p1, p2, p3);
				{{.DebugMessages}}.{{.Resoult}} = resoult;
			} catch(e) {
				{{.DebugMessages}}.{{.Resoult}} = e.message;
			}
			return {{.DebugMessages}};
		};
	`))
)

func render(tmpl *template.Template, data any) (string, error) {
	buf := bytes.NewBuffer(nil)
	if err := tmpl.Execute(buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (l *Live) loadCryptoJS() ([]byte, error) {
	// 快路径：仅短暂持读锁读取内存缓存，绝不持锁跨网络 I/O。
	cryptoJSMu.RLock()
	if len(cryptoJS) > 0 {
		script := cryptoJS
		cryptoJSMu.RUnlock()
		return script, nil
	}
	cryptoJSMu.RUnlock()

	// 使用 singleflight 合并并发的 CDN 下载，避免多个斗鱼房间同时回退或串行排队阻塞。
	v, err, _ := cryptoJSLoadGroup.Do("cryptojs", func() (any, error) {
		cryptoJSMu.RLock()
		if len(cryptoJS) > 0 {
			script := cryptoJS
			cryptoJSMu.RUnlock()
			return script, nil
		}
		cdnURLs := append([]string(nil), cryptoJSCDNURLs...)
		timeout := cryptoJSRequestTimeout
		cryptoJSMu.RUnlock()

		var reqOpts []requests.RequestOption
		if timeout > 0 {
			reqOpts = append(reqOpts, requests.Timeout(timeout))
		}
		session := l.RequestSession
		if session == nil {
			session = requests.DefaultSession
		}

		var lastErr error
		for _, cdnURL := range cdnURLs {
			resp, reqErr := session.Get(cdnURL, reqOpts...)
			if reqErr != nil {
				lastErr = reqErr
				continue
			}
			if resp.StatusCode != http.StatusOK {
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
				continue
			}
			body, readErr := resp.Bytes()
			if readErr != nil {
				lastErr = readErr
				continue
			}
			if len(body) == 0 {
				lastErr = errors.New("empty response body")
				continue
			}
			cryptoJSMu.Lock()
			cryptoJS = body
			cryptoJSMu.Unlock()
			return body, nil
		}
		if lastErr != nil {
			return nil, fmt.Errorf("failed to load CryptoJS from all configured CDNs: %w", lastErr)
		}
		return nil, errors.New("failed to load CryptoJS: no CDN configured")
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (l *Live) getEngineWithCryptoJS() (*otto.Otto, error) {
	script, err := l.loadCryptoJS()
	if err != nil {
		return nil, err
	}
	engine := otto.New()
	if _, err := engine.Eval(script); err != nil {
		return nil, err
	}
	return engine, nil
}

type Live struct {
	internal.BaseLive
	// roomIDMu 保护 roomID 并发读写；roomIDGroup 合并并发首次解析请求且不持锁跨网络 I/O。
	roomIDMu    sync.RWMutex
	roomIDGroup singleflight.Group
	roomID      string
	// did 在 Live 生命周期内固定，避免每次签名都换新设备号触发风控；
	// 读取自签名路径、重置自配置热更新，故需加锁。
	didMu sync.Mutex
	did   string
}

// GetRoomID 返回已解析的数字房间号（由 ensureRoomID 解析）。
// 如果 URL 本身就是数字房间号，也会在 ensureRoomID 中缓存。
func (l *Live) GetRoomID() string {
	if l == nil {
		return ""
	}
	l.roomIDMu.RLock()
	defer l.roomIDMu.RUnlock()
	return l.roomID
}

// loginCookieUsable 报告当前这份斗鱼登录 cookie 是否还值得作为"登录态"发出去。
// 自动续期一旦已不可能把这份 cookie 救回来（见 LoginCookieKnownExpired），就主动停用，
// 让取流请求回到"从未登录过"那条行为已验证的路径上，而不是继续赌服务端会忽略非法登录字段。
func loginCookieUsable() bool {
	cfg := configs.GetCurrentConfig()
	if cfg == nil {
		return true
	}
	return !LoginCookieKnownExpired(cfg.DouyuAuth.LTP0, cfg.DouyuAuth.LastRenewSuccessAt, time.Now())
}

// getCookieString 从 Options cookie jar 中读取斗鱼域名的 cookie 字符串（"k1=v1; k2=v2"）。
// 未配置 cookie、或这份登录态已确凿失效时返回空串，调用方据此决定是否附加 Cookie 头。
func (l *Live) getCookieString() string {
	options := l.GetOptions()
	if options == nil || options.Cookies == nil || !loginCookieUsable() {
		return ""
	}
	cookies := options.Cookies.Cookies(l.Url)
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// deviceIDCookieKeys 是斗鱼侧设备标识字段，按优先级排列（cookiejar 返回顺序不稳定，不能"取先命中的"）。
// 这张表同时供续期写回侧判定设备号该丢还是该补种（见 ApplyDeviceIDPolicy）：
// "取来签名"与"续期时取舍"必须共用同一处定义，否则加一个字段就要漏改一处。
var deviceIDCookieKeys = []string{"dy_did", "acf_did", "acf_devid"}

// isDeviceIDCookieKey 报告字段名是否为设备标识字段。
func isDeviceIDCookieKey(name string) bool {
	for _, k := range deviceIDCookieKeys {
		if k == name {
			return true
		}
	}
	return false
}

// HasStoredDeviceID 报告这份 cookie 串里是否已有非空的设备标识字段。
func HasStoredDeviceID(cookie string) bool {
	fields := configs.ParseCookieFields(cookie)
	for _, k := range deviceIDCookieKeys {
		if fields[k] != "" {
			return true
		}
	}
	return false
}

// ApplyDeviceIDPolicy 决定一次续期换到的字段里，设备号该丢掉还是该落盘（唯一决策点，返回副本）。
//   - 现有登录 cookie 里已经有设备号：挡掉换票链这次签发的新值。设备号在扫码那次就定下并长期沿用，
//     跟着续期轮换等于每 3 天换一台"新设备"，是签名侧最要避免的风控诱因。
//   - 现有 cookie 里一个设备号都没有（手改配置删掉了整行、或那次扫码未下发）：把新值补种进去。
//     否则签名侧只能自行生成随机 did，而续期热应用会作废该缓存，实测表现为每次续期换一个设备号——
//     带着登录 cookie 却每次换设备，比"设备号来自续期"更可疑。补种一次之后即落入上一条分支，自动稳定。
func ApplyDeviceIDPolicy(storedCookie string, fields map[string]string) map[string]string {
	hasStored := HasStoredDeviceID(storedCookie)
	out := make(map[string]string, len(fields))
	for k, v := range fields {
		if hasStored && isDeviceIDCookieKey(k) {
			continue
		}
		out[k] = v
	}
	return out
}

// getDID 返回固定的设备号：优先复用用户 cookie 中的斗鱼设备号
// （扫码链是纯 HTTP、不执行页面 JS，拿不到浏览器用的 dy_did，实际下发的设备号是 acf_devid；
// 浏览器自己登录时则通常有 dy_did），使签名 did
// 与登录 cookie 保持一致、更接近浏览器行为；否则生成一次并在该 Live 生命周期内复用。
// 注意：设备号与"登录态是否还可用"无关（斗鱼侧设备号本身不过期），所以即使登录 cookie 已被
// 停用（getCookieString 返回空），这里仍延用它——换成一个随机 did 反而更像一台新设备。
func (l *Live) getDID() string {
	l.didMu.Lock()
	defer l.didMu.Unlock()
	if l.did != "" {
		return l.did
	}
	options := l.GetOptions()
	if options != nil && options.Cookies != nil {
		found := make(map[string]string, len(deviceIDCookieKeys))
		for _, c := range options.Cookies.Cookies(l.Url) {
			if c.Value != "" {
				found[c.Name] = c.Value
			}
		}
		for _, name := range deviceIDCookieKeys {
			if v := found[name]; v != "" {
				l.did = v
				return l.did
			}
		}
	}
	l.did = strings.ReplaceAll(uuid.Must(uuid.NewV4()).String(), "-", "")
	return l.did
}

// UpdateLiveOptionsbyConfig 热更新房间选项（重新扫码、自动续期换了 cookie）后作废已缓存的设备号。
// did 优先复用登录 cookie 里的斗鱼设备号，若一直沿用首次的值，换号之后签名里的 did
// 仍是上一份登录态的设备号，与新 cookie 不匹配（表现为偶发签名被拒、退回匿名录制）。
func (l *Live) UpdateLiveOptionsbyConfig(ctx context.Context, room *configs.LiveRoom) error {
	previousOptions := l.GetOptions()
	if err := l.BaseLive.UpdateLiveOptionsbyConfig(ctx, room); err != nil {
		return err
	}
	if live.SameRecordingOptions(previousOptions, l.GetOptions()) && !live.IsForcedAuthRefresh(ctx) {
		return nil
	}
	l.didMu.Lock()
	defer l.didMu.Unlock()
	l.did = ""
	return nil
}

// cookieRequestOption 返回带 Cookie 头的请求选项；无 cookie 时返回 nil，调用方需过滤。
func (l *Live) cookieRequestOption() requests.RequestOption {
	if ck := l.getCookieString(); ck != "" {
		return requests.Header("Cookie", ck)
	}
	return nil
}

func (l *Live) requestOpts(opts ...requests.RequestOption) []requests.RequestOption {
	if opt := l.cookieRequestOption(); opt != nil {
		opts = append(opts, opt)
	}
	return opts
}

func (l *Live) fetchRoomIDFromPage() (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	var body []byte
	resp, err := l.RequestSession.Get(l.Url.String(), l.requestOpts(live.CommonUserAgent)...)
	if err != nil {
		return "", errors.New("request failed. error: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("response code is " + strconv.Itoa(resp.StatusCode))
	}
	body, err = resp.Bytes()
	if err != nil {
		return "", errors.New("failed to read response body. error: " + err.Error())
	}
	for _, reg := range douyuRoomIDRegs {
		if str := utils.Match1(reg, string(body)); str != "" {
			return str, nil
		}
	}
	if strings.Contains(string(body), "该房间目前没有开放") {
		errorMessage := "房间未开放"
		return "", errors.New(errorMessage)
	}
	if strings.Contains(string(body), "您观看的房间已被关闭，请选择其他直播进行观看哦！") {
		errorMessage := "房间被关闭"
		return "", errors.New(errorMessage)
	}
	showedBodyMaxLength := 20
	bodyLen := len(body)
	if bodyLen < 20 {
		showedBodyMaxLength = bodyLen
	}
	errorMessage := "unexcepted error. body: " + string(body[:showedBodyMaxLength])
	if bodyLen > showedBodyMaxLength {
		errorMessage += "... "
	}
	return "", errors.New(errorMessage)
}

func (l *Live) ensureRoomID() (string, error) {
	if l == nil || l.Url == nil {
		return "", live.ErrRoomUrlIncorrect
	}
	l.roomIDMu.RLock()
	id := l.roomID
	l.roomIDMu.RUnlock()
	if id != "" {
		return id, nil
	}

	v, err, _ := l.roomIDGroup.Do("roomID", func() (any, error) {
		l.roomIDMu.RLock()
		if l.roomID != "" {
			cached := l.roomID
			l.roomIDMu.RUnlock()
			return cached, nil
		}
		l.roomIDMu.RUnlock()

		resolvedID, err := l.fetchRoomIDFromPage()
		if err != nil {
			return "", err
		}
		l.roomIDMu.Lock()
		l.roomID = resolvedID
		l.roomIDMu.Unlock()
		return resolvedID, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func (l *Live) GetInfo() (info *live.Info, err error) {
	roomID, err := l.ensureRoomID()
	if err != nil {
		if err.Error() == "房间未开放" {
			return nil, errors.New("room not exists, fetchRoomID failed")
		} else if err.Error() == "房间被关闭" {
			return &live.Info{
				Live:     l,
				HostName: "您观看的房间已被关闭",
				RoomName: "您观看的房间已被关闭",
				Status:   false,
			}, nil
		} else {
			return nil, err
		}

	}
	resp, err := l.RequestSession.Get(fmt.Sprintf("%s/%s", liveInfoUrl, roomID), l.requestOpts(live.CommonUserAgent)...)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GetInfo() failed, response code: %d", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}
	info = &live.Info{
		Live:         l,
		HostName:     gjson.GetBytes(body, "room.owner_name").String(),
		RoomName:     gjson.GetBytes(body, "room.room_name").String(),
		Status:       gjson.GetBytes(body, "room.show_status").Int() == 1 && gjson.GetBytes(body, "room.videoLoop").Int() == 0,
		CustomLiveId: "douyu/" + roomID,
	}
	return info, nil
}

func (l *Live) getSignParams(roomID string) (map[string]string, error) {
	resp, err := l.RequestSession.Get(liveEncUrl, l.requestOpts(live.CommonUserAgent, requests.Query("rids", roomID))...)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getSignParams() failed, response code: %d", resp.StatusCode)
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}

	jsEnc := gjson.GetBytes(body, "data.room"+roomID).String()

	workflow := utils.Match1(workflowReg, jsEnc)

	context := struct {
		DebugMessages  string
		DecryptedCodes string
		Resoult        string
		Ub98484234     string
		Workflow       string
	}{
		DebugMessages:  utils.GenRandomName(8),
		DecryptedCodes: utils.GenRandomName(8),
		Resoult:        utils.GenRandomName(8),
		Ub98484234:     utils.GenRandomName(8),
		Workflow:       workflow,
	}
	jsDom, err := render(jsDomTmpl, context)
	if err != nil {
		return nil, err
	}
	jsPatch, err := render(jsPatchTmpl, context)
	if err != nil {
		return nil, err
	}
	jsDebug, err := render(jsDebugTmpl, context)
	if err != nil {
		return nil, err
	}

	jsEnc = strings.ReplaceAll(jsEnc, fmt.Sprintf("eval(%s);", context.Workflow), jsPatch)
	engine, err := l.getEngineWithCryptoJS()
	if err != nil {
		return nil, err
	}
	if _, err := engine.Eval(jsDom); err != nil {
		return nil, err
	}
	if _, err := engine.Eval(jsEnc); err != nil {
		return nil, err
	}
	if _, err := engine.Eval(jsDebug); err != nil {
		return nil, err
	}
	did := l.getDID()
	ts := time.Now()
	res, err := engine.Call("ub98484234", nil, roomID, did, ts.Unix())
	if err != nil {
		return nil, err
	}
	obj := res.Object()
	if obj == nil {
		return nil, errors.New("douyu sign result is not an object")
	}
	resoult, err := obj.Get(context.Resoult)
	if err != nil {
		return nil, err
	}
	return parseSignQuery(resoult.String())
}

func parseSignQuery(raw string) (map[string]string, error) {
	values := map[string]string{
		"cdn":  "",
		"iar":  "0",
		"ive":  "0",
		"rate": "0",
	}
	parsed := 0
	for _, entry := range strings.Split(raw, "&") {
		if entry == "" {
			continue
		}
		strs := strings.SplitN(entry, "=", 2)
		if len(strs) != 2 || strings.TrimSpace(strs[0]) == "" {
			return nil, fmt.Errorf("invalid douyu sign result: %q", raw)
		}
		values[strs[0]] = strs[1]
		parsed++
	}
	if parsed == 0 {
		return nil, errors.New("empty douyu sign result")
	}
	return values, nil
}

func (l *Live) GetStreamInfos() (infos []*live.StreamUrlInfo, err error) {
	roomID, err := l.ensureRoomID()
	if err != nil {
		return nil, err
	}
	params, err := l.getSignParams(roomID)
	if err != nil {
		return nil, err
	}
	resp, err := l.RequestSession.Post(
		fmt.Sprintf("%s/%s", liveAPIUrl, roomID),
		l.requestOpts(
			requests.Form(params),
			requests.Header("origin", "https://www.douyu.com"),
			requests.Referer(l.GetRawUrl()),
			live.CommonUserAgent,
		)...,
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, live.ErrInternalError
	}
	body, err := resp.Bytes()
	if err != nil {
		return nil, err
	}
	if errorInt := gjson.GetBytes(body, "error").Int(); errorInt != 0 {
		return nil, fmt.Errorf("GetStreamInfos() failed, error: %d", errorInt)
	}
	us, err := utils.GenUrls(
		fmt.Sprintf("%s/%s",
			gjson.GetBytes(body, "data.rtmp_url").String(),
			gjson.GetBytes(body, "data.rtmp_live").String(),
		),
	)
	if err != nil {
		return nil, err
	}

	// 下载直播流时同样携带 Cookie/Referer：带登录态 cookie 时斗鱼 CDN 不再
	// 按约 5 分钟周期性切断匿名流，从而避免一次直播被切成大量碎片分段。
	headers := map[string]string{
		"Referer": l.GetRawUrl(),
	}
	if ck := l.getCookieString(); ck != "" {
		headers["Cookie"] = ck
	}

	for _, u := range us {
		format := "flv"
		if strings.Contains(u.Path, "m3u8") {
			format = "hls"
		}
		infos = append(infos, &live.StreamUrlInfo{
			Url:                  u,
			Name:                 "原画",
			Quality:              "原画",
			Format:               format,
			HeadersForDownloader: headers,
			AttributesForStreamSelect: map[string]string{
				"画质": "原画",
			},
		})
	}
	return infos, nil
}

// Deprecated: 使用 GetStreamInfos 代替
func (l *Live) GetStreamUrls() (us []*url.URL, err error) {
	infos, err := l.GetStreamInfos()
	if err != nil {
		return nil, err
	}
	us = make([]*url.URL, 0, len(infos))
	for _, info := range infos {
		us = append(us, info.Url)
	}
	return us, nil
}

func (l *Live) GetPlatformCNName() string {
	return cnName
}
