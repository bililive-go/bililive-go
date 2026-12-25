package bilibili

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hr3lxphr6j/requests"
	"github.com/stretchr/testify/assert"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
)

// fakeBiliAPI 按请求路径模拟 B 站房间接口与主播信息接口，并记录收到的请求。
type fakeBiliAPI struct {
	mu sync.Mutex

	roomStatus int
	liveStatus int
	title      string
	// roomBody 非空时直接作为房间接口的响应体，用于模拟不完整的响应。
	roomBody string

	userStatus int
	uname      string

	roomRequests []*http.Request
	userRequests []*http.Request
}

func (f *fakeBiliAPI) roundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var (
		status int
		body   string
	)
	endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
	switch endpoint {
	case roomApiUrl:
		f.roomRequests = append(f.roomRequests, req)
		status = f.roomStatus
		body = fmt.Sprintf(`{"code":0,"data":{"title":%q,"live_status":%d}}`, f.title, f.liveStatus)
		if f.roomBody != "" {
			body = f.roomBody
		}
	case userApiUrl:
		f.userRequests = append(f.userRequests, req)
		status = f.userStatus
		body = fmt.Sprintf(`{"code":0,"data":{"info":{"uname":%q}}}`, f.uname)
	default:
		return nil, fmt.Errorf("意外的请求地址: %s", endpoint)
	}
	if status != http.StatusOK {
		body = "<html>412 Precondition Failed</html>"
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (f *fakeBiliAPI) set(update func(f *fakeBiliAPI)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	update(f)
}

func (f *fakeBiliAPI) counts() (room, user int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.roomRequests), len(f.userRequests)
}

func (f *fakeBiliAPI) lastUserRequest() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.userRequests) == 0 {
		return nil
	}
	return f.userRequests[len(f.userRequests)-1]
}

func newInfoTestLive(t *testing.T, api *fakeBiliAPI, opts ...live.Option) *Live {
	t.Helper()
	roomURL, err := url.Parse("https://live.bilibili.com/123456")
	if err != nil {
		t.Fatalf("解析测试房间 URL 失败: %v", err)
	}
	built, err := (&builder{}).Build(roomURL)
	if err != nil {
		t.Fatalf("构造 B 站 Live 实例失败: %v", err)
	}
	l := built.(*Live)
	l.realID = "123456"
	l.SetOptions(live.MustNewOptions(opts...))
	l.RequestSession = requests.NewSession(&http.Client{Transport: roundTripFunc(api.roundTrip)})
	return l
}

func newHealthyFakeAPI() *fakeBiliAPI {
	return &fakeBiliAPI{
		roomStatus: http.StatusOK,
		title:      "测试标题",
		userStatus: http.StatusOK,
		uname:      "测试主播",
	}
}

// expireHostNameRefresh 把上次请求主播信息的时间拨回到刷新间隔之前，模拟时间流逝。
func expireHostNameRefresh(l *Live) {
	l.hostMu.Lock()
	l.hostNameAttemptAt = time.Now().Add(-hostNameRefreshInterval - time.Second)
	l.hostMu.Unlock()
}

func TestGetInfo_UserAPICarriesCookiesAndModernUA(t *testing.T) {
	api := newHealthyFakeAPI()
	roomURL, _ := url.Parse("https://live.bilibili.com/123456")
	l := newInfoTestLive(t, api, live.WithKVStringCookies(roomURL, "SESSDATA=abc; buvid3=xyz"))

	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("GetInfo 返回错误: %v", err)
	}
	if info.HostName != "测试主播" || info.RoomName != "测试标题" {
		t.Fatalf("主播名/标题不正确: host=%q room=%q", info.HostName, info.RoomName)
	}

	req := api.lastUserRequest()
	if req == nil {
		t.Fatal("应请求主播信息接口")
	}
	for name, want := range map[string]string{"SESSDATA": "abc", "buvid3": "xyz"} {
		cookie, err := req.Cookie(name)
		if err != nil || cookie.Value != want {
			t.Fatalf("主播信息接口请求缺少 Cookie %s=%s（实际 Cookie 头: %q）", name, want, req.Header.Get("Cookie"))
		}
	}
	if ua := req.Header.Get("User-Agent"); ua != biliWebAgent {
		t.Fatalf("主播信息接口应使用 B 站专用 UA，实际为 %q", ua)
	}
	if ua := req.Header.Get("User-Agent"); strings.Contains(ua, "Chrome/59.") {
		t.Fatalf("不应再使用 2017 年的 Chrome 59 UA: %q", ua)
	}
}

func TestGetInfo_ReusesCachedHostNameWithinRefreshInterval(t *testing.T) {
	api := newHealthyFakeAPI()
	l := newInfoTestLive(t, api)

	for i := 0; i < 3; i++ {
		info, err := l.GetInfo()
		if err != nil {
			t.Fatalf("第 %d 次 GetInfo 返回错误: %v", i+1, err)
		}
		if info.HostName != "测试主播" {
			t.Fatalf("第 %d 次 GetInfo 主播名不正确: %q", i+1, info.HostName)
		}
	}

	room, user := api.counts()
	if room != 3 || user != 1 {
		t.Fatalf("刷新间隔内应只请求一次主播信息接口：room=%d user=%d", room, user)
	}

	// 超过刷新间隔后重新请求，并采用新的主播名。
	api.set(func(f *fakeBiliAPI) { f.uname = "改名后的主播" })
	expireHostNameRefresh(l)
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("刷新主播名时 GetInfo 返回错误: %v", err)
	}
	if info.HostName != "改名后的主播" {
		t.Fatalf("超过刷新间隔后应采用新主播名，实际为 %q", info.HostName)
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("超过刷新间隔后应重新请求主播信息接口，实际请求 %d 次", user)
	}
}

func TestGetInfo_UserAPIFailureKeepsStatusWithCachedHostName(t *testing.T) {
	api := newHealthyFakeAPI()
	l := newInfoTestLive(t, api)

	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("首次 GetInfo 返回错误: %v", err)
	}

	// 主播信息接口开始返回 412，同时直播间开播：开播状态必须照常返回。
	api.set(func(f *fakeBiliAPI) {
		f.userStatus = http.StatusPreconditionFailed
		f.liveStatus = 1
		f.title = "开播标题"
	})
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("主播信息接口 412 时不应丢弃本次结果，实际返回错误: %v", err)
	}
	if !info.Status || info.RoomName != "开播标题" {
		t.Fatalf("开播状态或标题丢失: status=%v room=%q", info.Status, info.RoomName)
	}
	if info.HostName != "测试主播" {
		t.Fatalf("应沿用上次的主播名，实际为 %q", info.HostName)
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("刚开播时应尝试刷新主播名，实际请求主播信息接口 %d 次", user)
	}

	// 刷新失败后不应在每次轮询都重试，避免风控期间放大请求量。
	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("持续 412 期间 GetInfo 返回错误: %v", err)
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("刷新失败后应等到下一个刷新间隔再重试，实际请求主播信息接口 %d 次", user)
	}

	// 到了下一个刷新间隔仍然失败，也继续沿用旧主播名。
	expireHostNameRefresh(l)
	info, err = l.GetInfo()
	if err != nil {
		t.Fatalf("刷新间隔到期后 412 时 GetInfo 返回错误: %v", err)
	}
	if info.HostName != "测试主播" {
		t.Fatalf("刷新失败时应沿用上次的主播名，实际为 %q", info.HostName)
	}
	if _, user := api.counts(); user != 3 {
		t.Fatalf("刷新间隔到期后应重试主播信息接口，实际请求 %d 次", user)
	}
}

func TestGetInfo_UserAPIFailureWithoutCachedHostNameReturnsError(t *testing.T) {
	api := newHealthyFakeAPI()
	api.userStatus = http.StatusPreconditionFailed
	l := newInfoTestLive(t, api)

	// 从未拿到过主播名时不能返回空主播名，否则录制文件路径会缺少主播名。
	for i := 0; i < 2; i++ {
		_, err := l.GetInfo()
		if err == nil || !strings.Contains(err.Error(), "412") {
			t.Fatalf("第 %d 次：从未拿到主播名时应返回 412 错误，实际为 %v", i+1, err)
		}
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("没有主播名缓存时每次轮询都应重试主播信息接口，实际请求 %d 次", user)
	}

	// 接口恢复后立即拿到主播名。
	api.set(func(f *fakeBiliAPI) { f.userStatus = http.StatusOK })
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("接口恢复后 GetInfo 返回错误: %v", err)
	}
	if info.HostName != "测试主播" {
		t.Fatalf("接口恢复后主播名不正确: %q", info.HostName)
	}
}

func TestGetInfo_EmptyUnameIsTreatedAsFailure(t *testing.T) {
	api := newHealthyFakeAPI()
	api.uname = ""
	api.liveStatus = 1
	l := newInfoTestLive(t, api)

	// 接口返回成功但缺少主播名时，没有缓存就必须报错，不能让正在直播的房间带着空主播名去录制。
	if _, err := l.GetInfo(); err == nil || !strings.Contains(err.Error(), "empty uname") {
		t.Fatalf("首次获取到空主播名时应返回错误，实际为 %v", err)
	}

	api.set(func(f *fakeBiliAPI) { f.uname = "测试主播" })
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("拿到主播名后 GetInfo 返回错误: %v", err)
	}
	if info.HostName != "测试主播" {
		t.Fatalf("主播名不正确: %q", info.HostName)
	}

	// 已有缓存后接口再返回空主播名，沿用缓存而不是覆盖为空。
	api.set(func(f *fakeBiliAPI) { f.uname = "" })
	expireHostNameRefresh(l)
	info, err = l.GetInfo()
	if err != nil {
		t.Fatalf("已有缓存时空主播名不应导致 GetInfo 失败: %v", err)
	}
	if info.HostName != "测试主播" || !info.Status {
		t.Fatalf("应沿用缓存的主播名并保留开播状态: host=%q status=%v", info.HostName, info.Status)
	}
	if _, user := api.counts(); user != 3 {
		t.Fatalf("主播信息接口请求次数不符，实际 %d 次", user)
	}
}

func TestGetInfo_RefreshesHostNameWhenGoingLive(t *testing.T) {
	api := newHealthyFakeAPI()
	l := newInfoTestLive(t, api)

	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("首次 GetInfo 返回错误: %v", err)
	}

	// 未开播期间主播改名，刷新间隔未到，不会立即反映。
	api.set(func(f *fakeBiliAPI) { f.uname = "改名后的主播" })
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("GetInfo 返回错误: %v", err)
	}
	if info.HostName != "测试主播" {
		t.Fatalf("刷新间隔内应复用缓存的主播名，实际为 %q", info.HostName)
	}

	// 开播瞬间刷新主播名，保证录制文件名使用最新主播名。
	api.set(func(f *fakeBiliAPI) { f.liveStatus = 1 })
	info, err = l.GetInfo()
	if err != nil {
		t.Fatalf("开播时 GetInfo 返回错误: %v", err)
	}
	if !info.Status || info.HostName != "改名后的主播" {
		t.Fatalf("开播时应刷新主播名: status=%v host=%q", info.Status, info.HostName)
	}

	// 持续开播期间不再额外请求。
	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("持续开播时 GetInfo 返回错误: %v", err)
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("只应在首次和开播瞬间请求主播信息接口，实际请求 %d 次", user)
	}
}

func TestGetInfo_RequestFreshInfoBypassesHostNameCacheOnce(t *testing.T) {
	api := newHealthyFakeAPI()
	l := newInfoTestLive(t, api)

	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("首次 GetInfo 返回错误: %v", err)
	}

	// 主播刚改名、开播状态未变、刷新间隔未到：手动强制刷新也要拿到新主播名。
	api.set(func(f *fakeBiliAPI) { f.uname = "改名后的主播" })
	live.RequestFreshInfo(l)
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("强制刷新时 GetInfo 返回错误: %v", err)
	}
	if info.HostName != "改名后的主播" {
		t.Fatalf("强制刷新应绕过主播名缓存，实际为 %q", info.HostName)
	}

	// 强制刷新只生效一次，之后的定时轮询恢复复用缓存。
	if _, err := l.GetInfo(); err != nil {
		t.Fatalf("强制刷新后的轮询返回错误: %v", err)
	}
	if _, user := api.counts(); user != 2 {
		t.Fatalf("强制刷新只应额外请求一次主播信息接口，实际请求 %d 次", user)
	}

	// 强制刷新时主播接口失败，仍沿用缓存，不影响本次结果。
	api.set(func(f *fakeBiliAPI) { f.userStatus = http.StatusPreconditionFailed })
	live.RequestFreshInfo(l)
	info, err = l.GetInfo()
	if err != nil {
		t.Fatalf("强制刷新时主播接口 412 不应导致失败: %v", err)
	}
	if info.HostName != "改名后的主播" {
		t.Fatalf("强制刷新失败时应沿用缓存的主播名，实际为 %q", info.HostName)
	}
	if _, user := api.counts(); user != 3 {
		t.Fatalf("强制刷新应尝试请求主播信息接口，实际请求 %d 次", user)
	}
}

func TestGetInfo_RoomAPIRiskControlReportsStatusCode(t *testing.T) {
	api := newHealthyFakeAPI()
	api.roomStatus = http.StatusPreconditionFailed
	l := newInfoTestLive(t, api)

	_, err := l.GetInfo()
	if err == nil {
		t.Fatal("房间接口返回 412 时应返回错误")
	}
	if errors.Is(err, live.ErrRoomNotExist) {
		t.Fatalf("房间接口 412 不应被误报为房间不存在: %v", err)
	}
	if !strings.Contains(err.Error(), "412") {
		t.Fatalf("错误信息应包含状态码 412，实际为 %v", err)
	}
	if _, user := api.counts(); user != 0 {
		t.Fatalf("房间接口失败时不应继续请求主播信息接口，实际请求 %d 次", user)
	}
}

func TestGetInfo_MissingLiveStatusIsNotTreatedAsOffline(t *testing.T) {
	api := newHealthyFakeAPI()
	api.liveStatus = 1
	l := newInfoTestLive(t, api)

	info, err := l.GetInfo()
	if err != nil || !info.Status {
		t.Fatalf("首次 GetInfo 应返回直播中: info=%+v err=%v", info, err)
	}

	// 房间接口返回不完整的响应，同时主播信息接口在 412：不能因为有主播名缓存就返回「未开播」，
	// 否则监听器会误发下播事件并中断录制。
	for _, body := range []string{
		`{"code":0,"data":{}}`,
		`{"code":0,"data":{"title":"标题","live_status":null}}`,
		`{"code":0,"data":{"title":"标题","live_status":"1"}}`,
	} {
		api.set(func(f *fakeBiliAPI) {
			f.roomBody = body
			f.userStatus = http.StatusPreconditionFailed
		})
		info, err := l.GetInfo()
		if err == nil {
			t.Fatalf("房间接口缺少有效 live_status 时应返回错误，响应 %s 却得到 status=%v", body, info.Status)
		}
		if !strings.Contains(err.Error(), "live_status") {
			t.Fatalf("错误信息应指出 live_status 无效，实际为 %v", err)
		}
	}
}

func TestParseRealId_InvalidRoomURLs(t *testing.T) {
	for _, rawURL := range []string{
		"https://live.bilibili.com",
		"https://live.bilibili.com/",
		"https://live.bilibili.com/%20",
	} {
		t.Run(rawURL, func(t *testing.T) {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				t.Fatalf("解析 URL 失败: %v", err)
			}
			built, err := (&builder{}).Build(parsed)
			if err != nil {
				t.Fatalf("构造 Live 失败: %v", err)
			}
			l := built.(*Live)
			l.RequestSession = requests.NewSession(&http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					t.Fatalf("非法 URL 不应发起网络请求: %s", req.URL.String())
					return nil, nil
				}),
			})
			if _, err := l.GetInfo(); !errors.Is(err, live.ErrRoomUrlIncorrect) {
				t.Fatalf("期望返回 ErrRoomUrlIncorrect，实际得到: %v", err)
			}
		})
	}
}

func TestNilOptionsDoesNotPanic(t *testing.T) {
	api := newHealthyFakeAPI()
	parsed, err := url.Parse("https://live.bilibili.com/123456")
	if err != nil {
		t.Fatalf("解析测试 URL 失败: %v", err)
	}
	built, err := (&builder{}).Build(parsed)
	if err != nil {
		t.Fatalf("构造 Live 失败: %v", err)
	}
	l := built.(*Live)
	l.realID = "123456"
	l.RequestSession = requests.NewSession(&http.Client{Transport: roundTripFunc(api.roundTrip)})

	// 未设置 Options 时 GetOptions() 为 nil，GetInfo、getHeadersForDownloader 与 parseStreamInfos 均不应 panic。
	info, err := l.GetInfo()
	if err != nil {
		t.Fatalf("nil Options 下 GetInfo 不应失败: %v", err)
	}
	if info.AudioOnly {
		t.Fatalf("nil Options 下 AudioOnly 应为 false")
	}

	headers := l.getHeadersForDownloader(nil)
	if headers["User-Agent"] != biliWebAgent {
		t.Fatalf("nil Options 下应使用 Web User-Agent，实际为 %q", headers["User-Agent"])
	}

	fallbackBody := []byte(`{
		"data": {
			"playurl_info": {
				"playurl": {
					"stream": [{
						"protocol_name": "http_stream",
						"format": [{
							"format_name": "flv",
							"codec": [{
								"codec_name": "avc",
								"base_url": "/live-bvc/test.flv",
								"url_info": [{"host": "https://cdn.example", "extra": "?k=1"}]
							}]
						}]
					}]
				}
			}
		}
	}`)
	infos, err := l.parseStreamInfos(fallbackBody, nil)
	if err != nil {
		t.Fatalf("nil Options 下 fallback 解析不应失败: %v", err)
	}
	if len(infos) != 1 || infos[0].Url.String() != "https://cdn.example/live-bvc/test.flv?k=1" {
		t.Fatalf("fallback 解析结果不符: %+v", infos)
	}
}

func TestConcurrentRealIDResolutionNoDataRace(t *testing.T) {
	previousCfg := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousCfg) })
	configs.SetCurrentConfig(configs.NewConfig())

	parsed, err := url.Parse("https://live.bilibili.com/777")
	if err != nil {
		t.Fatalf("解析 URL 失败: %v", err)
	}
	built, err := (&builder{}).Build(parsed)
	if err != nil {
		t.Fatalf("构造 Live 失败: %v", err)
	}
	l := built.(*Live)
	l.SetOptions(live.MustNewOptions())

	var initCalls atomic.Int32
	initStarted := make(chan struct{}, 1)
	releaseInit := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseInit) })
	}

	l.RequestSession = requests.NewSession(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/room/v1/Room/room_init":
				if initCalls.Add(1) == 1 {
					initStarted <- struct{}{}
				}
				<-releaseInit
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"room_id":998877}}`)),
				}, nil
			case "/room/v1/Room/get_info":
				assert.Equal(t, "998877", req.URL.Query().Get("room_id"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"title":"并发标题","live_status":1}}`)),
				}, nil
			case "/live_user/v1/UserInfo/get_anchor_in_room":
				assert.Equal(t, "998877", req.URL.Query().Get("roomid"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"info":{"uname":"并发主播"}}}`)),
				}, nil
			case "/xlive/web-room/v2/index/getRoomPlayInfo":
				assert.Equal(t, "998877", req.URL.Query().Get("room_id"))
				body := `{"code":0,"data":{"playurl_info":{"playurl":{"stream":[{"protocol_name":"http_stream","format":[{"format_name":"flv","codec":[{"codec_name":"avc","current_qn":10000,"accept_qn":[10000],"base_url":"/live-bvc/concurrent.flv","url_info":[{"host":"https://cdn.example","extra":"?k=1"}]}]}]}]}}}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected path: %s", req.URL.Path)
			}
		}),
	})

	var ready sync.WaitGroup
	var wg sync.WaitGroup
	// defer 早于 t.Cleanup 执行，确保即使中途 t.Fatal 也会先放行并等全部 goroutine 退出再恢复全局配置。
	defer func() {
		release()
		wg.Wait()
	}()

	start := make(chan struct{})
	for i := 0; i < 3; i++ {
		ready.Add(3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			info, err := l.GetInfo()
			if !assert.NoError(t, err) || !assert.NotNil(t, info) {
				return
			}
			assert.Equal(t, "并发主播", info.HostName)
			assert.Equal(t, "并发标题", info.RoomName)
			assert.True(t, info.Status)
		}()
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			streams, err := l.GetStreamInfos()
			if !assert.NoError(t, err) {
				return
			}
			assert.NotEmpty(t, streams)
		}()
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			assert.Equal(t, "998877", l.GetRealID())
		}()
	}

	ready.Wait()
	close(start)

	select {
	case <-initStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("等待 room_init 请求超时")
	}

	// 网络请求期间不应持有 hostMu 或 realIDMu（使用带超时的阻塞 Lock/Unlock，避免与瞬时 RLock 竞态误报）。
	lockDone := make(chan struct{})
	var cachedHostName, cachedRealID string
	go func() {
		l.hostMu.Lock()
		cachedHostName = l.hostName
		l.hostMu.Unlock()
		l.realIDMu.Lock()
		cachedRealID = l.realID
		l.realIDMu.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
		assert.Empty(t, cachedHostName)
		assert.Empty(t, cachedRealID)
	case <-time.After(time.Second):
		t.Fatal("room_init 网络请求期间不应持有 hostMu 或 realIDMu")
	}

	release()
	wg.Wait()

	assert.Equal(t, int32(1), initCalls.Load(), "并发首次解析 realID 应由 singleflight 合并为 1 次请求")
}

func TestNilReceiverDoesNotPanic(t *testing.T) {
	var l *Live
	l.RequestFreshInfo()
	if _, err := l.GetInfo(); !errors.Is(err, live.ErrRoomUrlIncorrect) {
		t.Fatalf("nil Live 调用 GetInfo 应返回 ErrRoomUrlIncorrect，实际得到: %v", err)
	}
	if _, err := l.GetStreamInfos(); !errors.Is(err, live.ErrRoomUrlIncorrect) {
		t.Fatalf("nil Live 调用 GetStreamInfos 应返回 ErrRoomUrlIncorrect，实际得到: %v", err)
	}
	if got := l.GetRealID(); got != "" {
		t.Fatalf("nil Live 调用 GetRealID 应返回空串，实际得到: %q", got)
	}
}
