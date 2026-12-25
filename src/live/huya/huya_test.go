package huya

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/bililive-go/bililive-go/src/live/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestBuildValidStreamURL(t *testing.T) {
	tests := []struct {
		name        string
		sFlvUrl     string
		sStreamName string
		suffix      string
		query       string
		wantURL     string
		wantErr     bool
	}{
		{
			name:        "合法 http 流地址",
			sFlvUrl:     "http://tx.flv.huya.com/src",
			sStreamName: "123456-123456-0-2468-10057-A-0-1",
			suffix:      "flv",
			query:       "wsSecret=abc&wsTime=123",
			wantURL:     "http://tx.flv.huya.com/src/123456-123456-0-2468-10057-A-0-1.flv?wsSecret=abc&wsTime=123",
		},
		{
			name:        "合法 https 流地址且自动去除末尾多余斜杠",
			sFlvUrl:     "https://al.flv.huya.com/src/",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "wsSecret=xyz",
			wantURL:     "https://al.flv.huya.com/src/stream01.flv?wsSecret=xyz",
		},
		{
			name:        "大写 scheme 视为合法",
			sFlvUrl:     "HTTPS://al.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantURL:     "https://al.flv.huya.com/src/stream01.flv?k=v",
		},
		{
			name:        "空 suffix 默认回退为 flv",
			sFlvUrl:     "http://al.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "   ",
			query:       "k=v",
			wantURL:     "http://al.flv.huya.com/src/stream01.flv?k=v",
		},
		{
			name:        "空 query 不拼接多余问号",
			sFlvUrl:     "http://tx.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "",
			wantURL:     "http://tx.flv.huya.com/src/stream01.flv",
		},
		{
			name:        "纯空白 query 不拼接多余问号",
			sFlvUrl:     "https://tx.flv.huya.com/src/",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "  \t ",
			wantURL:     "https://tx.flv.huya.com/src/stream01.flv",
		},
		{
			name:        "空 sFlvUrl 应被拒绝",
			sFlvUrl:     "",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "纯空白 sFlvUrl 应被拒绝",
			sFlvUrl:     "  \t\n ",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "空 sStreamName 应被拒绝",
			sFlvUrl:     "http://al.flv.huya.com/src",
			sStreamName: "",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "纯空白 sStreamName 应被拒绝",
			sFlvUrl:     "http://al.flv.huya.com/src",
			sStreamName: " \t ",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "相对路径斜杠开头应被拒绝",
			sFlvUrl:     "/",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "相对路径子目录应被拒绝",
			sFlvUrl:     "/live/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "缺省协议相对地址应被拒绝",
			sFlvUrl:     "//al.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "非法 scheme ftp 应被拒绝",
			sFlvUrl:     "ftp://al.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "非法 scheme rtmp 应被拒绝",
			sFlvUrl:     "rtmp://al.flv.huya.com/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "非法 scheme javascript 应被拒绝",
			sFlvUrl:     "javascript:alert(1)",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "仅包含 http scheme 无主机名应被拒绝",
			sFlvUrl:     "http://",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
		{
			name:        "仅有端口无主机名应被拒绝",
			sFlvUrl:     "http://:8080/src",
			sStreamName: "stream01",
			suffix:      "flv",
			query:       "k=v",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := buildValidStreamURL(tt.sFlvUrl, tt.sStreamName, tt.suffix, tt.query)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, u)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, u)
			assert.Equal(t, tt.wantURL, u.String())
		})
	}
}

func TestGetStreamUrlsFromGameStreamInfoJson(t *testing.T) {
	validAntiCode := "wsTime=66500000&ctype=huya_live&fs=bgct&fm=RFdxOEJjSjNoNkRKdDZUWV8kMF8kMV8kMl8kMw=="

	t.Run("合法条目正常解析", func(t *testing.T) {
		raw := fmt.Sprintf(`{"sFlvUrl":"https://tx.flv.huya.com/src","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode)
		urls, err := getStreamUrlsFromGameStreamInfoJson(gjson.Parse(raw))
		require.NoError(t, err)
		require.Len(t, urls, 1)
		assert.Equal(t, "https", urls[0].Scheme)
		assert.Equal(t, "tx.flv.huya.com", urls[0].Host)
		assert.Equal(t, "/src/room123.flv", urls[0].Path)
		assert.Contains(t, urls[0].RawQuery, "wsSecret=")
		assert.Contains(t, urls[0].RawQuery, "ctype=huya_live")
	})

	t.Run("带首尾空白的合法字段自动清理后解析", func(t *testing.T) {
		raw := fmt.Sprintf(`{"sFlvUrl":"  https://tx.flv.huya.com/src/  ","sStreamName":" room123 ","sFlvAntiCode":%q}`, validAntiCode)
		urls, err := getStreamUrlsFromGameStreamInfoJson(gjson.Parse(raw))
		require.NoError(t, err)
		require.Len(t, urls, 1)
		assert.Equal(t, "https", urls[0].Scheme)
		assert.Equal(t, "tx.flv.huya.com", urls[0].Host)
		assert.Equal(t, "/src/room123.flv", urls[0].Path)
		assert.Contains(t, urls[0].RawQuery, "wsSecret=")
	})

	invalidCases := []struct {
		name string
		raw  string
	}{
		{
			name: "空 sFlvUrl",
			raw:  fmt.Sprintf(`{"sFlvUrl":"","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "纯空白 sFlvUrl",
			raw:  fmt.Sprintf(`{"sFlvUrl":"   ","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "空 sStreamName",
			raw:  fmt.Sprintf(`{"sFlvUrl":"http://tx.flv.huya.com/src","sStreamName":"","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "纯空白 sStreamName",
			raw:  fmt.Sprintf(`{"sFlvUrl":"http://tx.flv.huya.com/src","sStreamName":" \t ","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "相对路径 sFlvUrl",
			raw:  fmt.Sprintf(`{"sFlvUrl":"/","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "非法 scheme",
			raw:  fmt.Sprintf(`{"sFlvUrl":"rtmp://tx.flv.huya.com/src","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode),
		},
		{
			name: "缺少 Host",
			raw:  fmt.Sprintf(`{"sFlvUrl":"http://","sStreamName":"room123","sFlvAntiCode":%q}`, validAntiCode),
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			urls, err := getStreamUrlsFromGameStreamInfoJson(gjson.Parse(tc.raw))
			assert.Error(t, err)
			assert.Nil(t, urls)
		})
	}
}

func TestSelectStreamUrlsFromGameStreamInfoList(t *testing.T) {
	antiCode := "wsTime=66500000&ctype=huya_live&fs=bgct&fm=RFdxOEJjSjNoNkRKdDZUWV8kMF8kMV8kMl8kMw=="

	t.Run("空列表返回错误", func(t *testing.T) {
		urls, _, err := selectStreamUrlsFromGameStreamInfoList(nil, 0)
		assert.Error(t, err)
		assert.Nil(t, urls)
	})

	t.Run("混合有效与无效条目时跳过无效项并保留轮换顺序", func(t *testing.T) {
		raw := fmt.Sprintf(`[
			{"sFlvUrl":"","sStreamName":"invalid1","sFlvAntiCode":%q},
			{"sFlvUrl":"http://al.flv.huya.com/src","sStreamName":"valid1","sFlvAntiCode":%q},
			{"sFlvUrl":"/relative","sStreamName":"invalid2","sFlvAntiCode":%q},
			{"sFlvUrl":"https://tx.flv.huya.com/src","sStreamName":"valid2","sFlvAntiCode":%q}
		]`, antiCode, antiCode, antiCode, antiCode)
		items := gjson.Parse(raw).Array()

		// 从 index 0 开始，跳过 index 0/2，先命中 index 1 再命中 index 3
		urls, nextIdx, err := selectStreamUrlsFromGameStreamInfoList(items, 0)
		require.NoError(t, err)
		require.Len(t, urls, 2)
		assert.Equal(t, "al.flv.huya.com", urls[0].Host)
		assert.Equal(t, "/src/valid1.flv", urls[0].Path)
		assert.Equal(t, "tx.flv.huya.com", urls[1].Host)
		assert.Equal(t, "/src/valid2.flv", urls[1].Path)
		assert.Equal(t, 2, nextIdx)

		// 从 nextIdx=2 开始，跳过 index 2/0，先命中 index 3 再回绕命中 index 1
		urls2, nextIdx2, err := selectStreamUrlsFromGameStreamInfoList(items, nextIdx)
		require.NoError(t, err)
		require.Len(t, urls2, 2)
		assert.Equal(t, "tx.flv.huya.com", urls2[0].Host)
		assert.Equal(t, "al.flv.huya.com", urls2[1].Host)
		assert.Equal(t, 0, nextIdx2)
	})

	t.Run("全部条目无效时返回清晰错误", func(t *testing.T) {
		raw := fmt.Sprintf(`[
			{"sFlvUrl":"","sStreamName":"a","sFlvAntiCode":%q},
			{"sFlvUrl":"   ","sStreamName":"b","sFlvAntiCode":%q},
			{"sFlvUrl":"ftp://cdn.huya.com/src","sStreamName":"c","sFlvAntiCode":%q},
			{"sFlvUrl":"http://cdn.huya.com/src","sStreamName":"   ","sFlvAntiCode":%q}
		]`, antiCode, antiCode, antiCode, antiCode)
		urls, _, err := selectStreamUrlsFromGameStreamInfoList(gjson.Parse(raw).Array(), 0)
		require.Error(t, err)
		assert.Nil(t, urls)
		assert.Contains(t, err.Error(), "未找到有效的虎牙直播流地址")
	})
}

func TestGetStreamUrlsFromXingXiuStreamInfoList(t *testing.T) {
	t.Run("空列表返回错误", func(t *testing.T) {
		urls, err := getStreamUrlsFromXingXiuStreamInfoList(nil)
		assert.Error(t, err)
		assert.Nil(t, urls)
	})

	t.Run("优先使用有效的 TX CDN 并保留 TX 参数替换", func(t *testing.T) {
		raw := `[
			{
				"sCdnType":"AL",
				"sFlvUrl":"http://al.flv.huya.com/src",
				"sStreamName":"stream_al",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=1&ctype=tars_mp&fs=bhct"
			},
			{
				"sCdnType":"TX",
				"sFlvUrl":"https://tx.flv.huya.com/src",
				"sStreamName":"stream_tx",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=2&ctype=tars_mp&fs=bhct"
			}
		]`
		urls, err := getStreamUrlsFromXingXiuStreamInfoList(gjson.Parse(raw).Array())
		require.NoError(t, err)
		require.Len(t, urls, 2)
		assert.Equal(t, "https://tx.flv.huya.com/src/stream_tx.flv?wsSecret=2&ctype=huya_webh5&fs=bgct", urls[0].String())
		assert.Equal(t, "http://al.flv.huya.com/src/stream_al.flv?wsSecret=1&ctype=tars_mp&fs=bhct", urls[1].String())
	})

	t.Run("TX CDN 条目无效时自动跳过并回退到其余有效条目", func(t *testing.T) {
		raw := `[
			{
				"sCdnType":"TX",
				"sFlvUrl":"",
				"sStreamName":"broken_tx",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=1"
			},
			{
				"sCdnType":"WS",
				"sFlvUrl":"/relative/path",
				"sStreamName":"broken_ws",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=2"
			},
			{
				"sCdnType":"AL",
				"sFlvUrl":"http://al.flv.huya.com/src",
				"sStreamName":"valid_al",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=3"
			}
		]`
		urls, err := getStreamUrlsFromXingXiuStreamInfoList(gjson.Parse(raw).Array())
		require.NoError(t, err)
		require.Len(t, urls, 1)
		assert.Equal(t, "http://al.flv.huya.com/src/valid_al.flv?wsSecret=3", urls[0].String())
	})

	t.Run("sFlvAntiCode 为空时不拼接多余问号", func(t *testing.T) {
		raw := `[
			{
				"sCdnType":"TX",
				"sFlvUrl":"https://tx.flv.huya.com/src",
				"sStreamName":"stream_no_query",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":""
			}
		]`
		urls, err := getStreamUrlsFromXingXiuStreamInfoList(gjson.Parse(raw).Array())
		require.NoError(t, err)
		require.Len(t, urls, 1)
		assert.Equal(t, "https://tx.flv.huya.com/src/stream_no_query.flv", urls[0].String())
	})

	t.Run("全部条目无效时返回清晰错误", func(t *testing.T) {
		raw := `[
			{
				"sCdnType":"TX",
				"sFlvUrl":"",
				"sStreamName":"",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=1"
			},
			{
				"sCdnType":"AL",
				"sFlvUrl":"http://al.flv.huya.com/src",
				"sStreamName":"   ",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=2"
			},
			{
				"sCdnType":"HS",
				"sFlvUrl":"rtmp://hs.flv.huya.com/src",
				"sStreamName":"stream_hs",
				"sFlvUrlSuffix":"flv",
				"sFlvAntiCode":"wsSecret=3"
			}
		]`
		urls, err := getStreamUrlsFromXingXiuStreamInfoList(gjson.Parse(raw).Array())
		require.Error(t, err)
		assert.Nil(t, urls)
		assert.Contains(t, err.Error(), "未找到有效的虎牙直播流地址")
	})
}

func TestGetStreamInfosForLolHTTP(t *testing.T) {
	antiCode := "wsTime=66500000&ctype=huya_live&fs=bgct&fm=RFdxOEJjSjNoNkRKdDZUWV8kMF8kMV8kMl8kMw=="

	buildHTML := func(streamListJSON string) string {
		return fmt.Sprintf(
			`<html><script>var hyPlayerConfig = {stream: {"vMultiStreamInfo":[{"sDisplayName":"蓝光"}],"data":[{"gameLiveInfo":{"uid":"1234567890123","profileRoom":1234},"gameStreamInfoList":%s}]}}; </script></html>`,
			streamListJSON,
		)
	}

	t.Run("响应含无效与有效条目时仅返回有效流", func(t *testing.T) {
		html := buildHTML(fmt.Sprintf(`[
			{"sFlvUrl":"","sStreamName":"","sFlvAntiCode":%q},
			{"sFlvUrl":"https://tx.flv.huya.com/src","sStreamName":"lol_room","sFlvAntiCode":%q}
		]`, antiCode, antiCode))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(html))
		}))
		defer srv.Close()

		roomURL, err := url.Parse(srv.URL)
		require.NoError(t, err)
		l := &Live{BaseLive: internal.NewBaseLive(roomURL)}
		// 让 WUP 不可用，验证网页流的回退路径，测试期间不访问外网。
		l.RequestSession.Transport = huyaTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "wup.huya.com" {
				return nil, fmt.Errorf("WUP 不可用")
			}
			return srv.Client().Transport.RoundTrip(req)
		})

		infos, err := GetStreamInfos_ForLol(l)
		require.NoError(t, err)
		require.Len(t, infos, 1)
		assert.True(t, strings.HasPrefix(infos[0].Url.String(), "https://tx.flv.huya.com/src/lol_room.flv?"))
		assert.Equal(t, uaForLol, infos[0].HeadersForDownloader["User-Agent"])
		assert.Equal(t, "1234567890123", l.GetRoomID())
	})

	t.Run("响应中全部条目无效时返回错误", func(t *testing.T) {
		html := buildHTML(fmt.Sprintf(`[
			{"sFlvUrl":"","sStreamName":"lol_room","sFlvAntiCode":%q},
			{"sFlvUrl":"/","sStreamName":"lol_room","sFlvAntiCode":%q}
		]`, antiCode, antiCode))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(html))
		}))
		defer srv.Close()

		roomURL, err := url.Parse(srv.URL)
		require.NoError(t, err)
		l := &Live{BaseLive: internal.NewBaseLive(roomURL)}

		infos, err := GetStreamInfos_ForLol(l)
		require.Error(t, err)
		assert.Nil(t, infos)
		assert.Contains(t, err.Error(), "未找到有效的虎牙直播流地址")
	})
}

func TestDanmakuPresenterUID(t *testing.T) {
	l := &Live{}
	streams := gjson.Parse(`[{},{"lPresenterUid":"9876543210"}]`).Array()
	l.setPresenterUID(gjson.Parse(`{"uid":1234567890,"profileRoom":8888}`), streams)
	assert.Equal(t, "1234567890", l.GetRoomID())
	l.setPresenterUID(gjson.Result{}, streams)
	assert.Equal(t, "9876543210", l.GetRoomID())
	l.setPresenterUID(gjson.Parse(`{"profileRoom":8888}`), nil)
	assert.Empty(t, l.GetRoomID(), "不能沿用旧主播 UID 或把房间号当成 UID")
}
