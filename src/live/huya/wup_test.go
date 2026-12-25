package huya

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
	"github.com/TarsCloud/TarsGo/tars/protocol/res/requestf"
	"github.com/TarsCloud/TarsGo/tars/protocol/tup"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/live/internal"
)

type huyaTransport func(*http.Request) (*http.Response, error)

func (fn huyaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

// 使用虚构的播放参数，保留响应中的空键返回值和 tRsp 结构。
func wupResponse(t *testing.T, token string) []byte {
	t.Helper()
	b := codec.NewBuffer()
	b.WriteHead(codec.StructBegin, 0)
	b.WriteString(token, 0)
	b.WriteInt64(300, 1)
	b.WriteHead(codec.StructEnd, 0)
	attrs := tup.NewUniAttribute()
	attrs.PutBuffer("", []byte{codec.ZeroTag})
	attrs.PutBuffer("tRsp", b.ToBytes())
	payload := codec.NewBuffer()
	require.NoError(t, attrs.Encode(payload))
	p := codec.NewBuffer()
	p.WriteBytes(make([]byte, 4))
	p.WriteInt16(3, 1)
	p.WriteInt32(1, 4)
	p.WriteHead(codec.SimpleList, 7)
	p.WriteHead(codec.BYTE, 0)
	p.WriteInt32(int32(len(payload.ToBytes())), 0)
	p.WriteBytes(payload.ToBytes())
	data := p.ToBytes()
	binary.BigEndian.PutUint32(data, uint32(len(data)))
	return data
}

func TestHuyaWUPStreamInfos(t *testing.T) {
	const token = "wsSecret=new&wsTime=abc&ctype=huya_pc_exe&extra=a%2Bb"
	templateToken := token + "&fm=" + url.QueryEscape(base64.StdEncoding.EncodeToString([]byte("prefix_$0_$1_$2_$3")))
	streams := strings.Join(strings.Fields(`[
		{"sCdnType":"AL","sFlvUrl":"http://al.example/src","sStreamName":"room","sFlvAntiCode":"wsSecret=old&wsTime=aaa&ctype=tars_mp&fs=bhct"},
		{"sCdnType":"TX","sFlvUrl":"https://tx.example/live","sStreamName":"room","sFlvAntiCode":"wsSecret=old&wsTime=aaa&ctype=tars_mp&fs=bhct"},
		{"sCdnType":"HS","sFlvUrl":"https://hs.example/live","sStreamName":"other","sFlvAntiCode":"wsSecret=other&wsTime=aaa"}
	]`), "")
	for _, tc := range []struct {
		name     string
		gid      int
		status   int
		token    string
		fallback bool
	}{
		{"星秀", 1663, 200, templateToken, false},
		{"英雄联盟", 1, 200, templateToken, false},
		{"一起看", 2135, 200, templateToken, false},
		{"王者荣耀无需展开的参数", 2336, 200, token, false},
		{"接口失败保留原线路", 1663, 503, token, true},
		{"模板损坏保留原线路", 1, 200, token + "&fm=bad", true},
		{"参数缺失保留原线路", 2135, 200, "wsTime=abc", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room, err := url.Parse("https://www.huya.com/123")
			require.NoError(t, err)
			l := &Live{BaseLive: internal.NewBaseLive(room)}
			var calls int
			l.RequestSession.Transport = huyaTransport(func(r *http.Request) (*http.Response, error) {
				var body []byte
				status := http.StatusOK
				switch r.URL.Host {
				case "www.huya.com":
					body = fmt.Appendf(nil, `stream: {"data":[{"gameLiveInfo":{"profileRoom":123,"uid":456,"gid":%d},"gameStreamInfoList":%s}],"iWebDefaultBitRate":0,"vMultiStreamInfo":[{}]}};`, tc.gid, streams)
				case "mp.huya.com":
					require.Equal(t, "123", r.URL.Query().Get("roomid"))
					body = fmt.Appendf(nil, `{"data":{"liveData":{"uid":456,"gid":%d},"stream":{"baseSteamInfoList":%s}}}`, tc.gid, streams)
				case "wup.huya.com":
					calls++
					require.Equal(t, http.MethodPost, r.Method)
					require.Equal(t, wupUA, r.UserAgent())
					require.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
					requireWUPRequest(t, r, "room")
					status = tc.status
					body = wupResponse(t, tc.token)
				default:
					t.Fatalf("意外请求: %s", r.URL.Host)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})
			// 首次请求小程序，重试走网页，两条路径都要处理。各条同名线路只申请一次。
			for i, host := range []string{"tx.example", "al.example"} {
				infos, err := l.GetStreamInfos()
				require.NoError(t, err)
				require.Len(t, infos, 3)
				require.Equal(t, host, infos[0].Url.Host)
				require.Equal(t, "456", l.GetRoomID())
				headers := []map[string]string{downloaderHeadersForXingXiu, downloaderHeadersForLol}[i]
				ua := []string{uaForXingXiu, uaForLol}[i]
				require.Equal(t, i+1, calls)
				for _, info := range infos[:2] {
					q := info.Url.Query()
					if tc.fallback {
						require.Equal(t, "old", q.Get("wsSecret"))
						require.Equal(t, "aaa", q.Get("wsTime"))
						require.Equal(t, ua, info.HeadersForDownloader["User-Agent"])
						continue
					}
					require.Equal(t, wupUA, info.HeadersForDownloader["User-Agent"])
					require.Equal(t, "264", q.Get("codec"))
					require.Equal(t, "abc", q.Get("wsTime"))
					require.Equal(t, "a+b", q.Get("extra"))
					require.Equal(t, "huya_pc_exe", q.Get("ctype"))
					if tc.token == templateToken {
						require.NotEmpty(t, q.Get("u"))
						require.NotEmpty(t, q.Get("seqid"))
						require.Equal(t, "100", q.Get("t"))
						require.False(t, q.Has("fm"))
						ss := getMD5Hash(q.Get("seqid") + "|huya_pc_exe|100")
						require.Equal(t, getMD5Hash("prefix_"+q.Get("u")+"_room_"+ss+"_abc"), q.Get("wsSecret"))
					} else {
						require.Equal(t, "new", q.Get("wsSecret"))
						require.False(t, q.Has("seqid"))
					}
				}
				if !tc.fallback {
					require.Equal(t, infos[0].Url.RawQuery, infos[1].Url.RawQuery)
				}
				require.Equal(t, "other", infos[2].Url.Query().Get("wsSecret"))
				require.Equal(t, ua, infos[2].HeadersForDownloader["User-Agent"])

				// 允许下载器单独修改某条线路的请求头，不能影响其他线路或公共默认值。
				infos[0].HeadersForDownloader["X-Test"] = "first"
				require.NotContains(t, infos[1].HeadersForDownloader, "X-Test")
				require.NotContains(t, infos[2].HeadersForDownloader, "X-Test")
				infos[2].HeadersForDownloader["X-Test"] = "other"
				require.NotContains(t, headers, "X-Test")
				require.Equal(t, ua, headers["User-Agent"])
			}
		})
	}
}

func TestWUPWithoutDownloaderHeaders(t *testing.T) {
	room, err := url.Parse("https://www.huya.com/123")
	require.NoError(t, err)
	l := &Live{BaseLive: internal.NewBaseLive(room)}
	l.RequestSession.Transport = huyaTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "wup.huya.com", r.URL.Host)
		body := wupResponse(t, "wsSecret=new&wsTime=abc")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	stream, err := url.Parse("https://tx.example/live/room.flv")
	require.NoError(t, err)
	infos := l.streamInfos([]*url.URL{stream}, nil)
	require.Len(t, infos, 1)
	require.Equal(t, wupUA, infos[0].HeadersForDownloader["User-Agent"])
	require.Equal(t, "new", infos[0].Url.Query().Get("wsSecret"))
}

func requireWUPRequest(t *testing.T, r *http.Request, name string) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Greater(t, len(data), 4)
	require.Equal(t, len(data), int(binary.BigEndian.Uint32(data)))
	var packet requestf.RequestPacket
	require.NoError(t, packet.ReadFrom(codec.NewReader(data[4:])))
	require.EqualValues(t, 3, packet.IVersion)
	require.Equal(t, "liveui", packet.SServantName)
	require.Equal(t, "getCdnTokenInfoEx", packet.SFuncName)
	attrs := tup.NewUniAttribute()
	require.NoError(t, attrs.Decode(codec.NewReader(codec.FromInt8(packet.SBuffer))))
	var req []byte
	require.NoError(t, attrs.GetBuffer("tReq", &req))
	b := codec.NewReader(req)
	_, err = b.SkipTo(codec.StructBegin, 0, true)
	require.NoError(t, err)
	var stream, ua string
	require.NoError(t, b.ReadString(&stream, 1, true))
	require.Equal(t, name, stream)
	_, err = b.SkipTo(codec.StructBegin, 3, true)
	require.NoError(t, err)
	require.NoError(t, b.ReadString(&ua, 3, true))
	require.Equal(t, r.UserAgent(), ua)
	require.NoError(t, b.SkipToStructEnd())
	var appID int32
	require.NoError(t, b.ReadInt32(&appID, 4, true))
	require.EqualValues(t, 66, appID)
}

func TestDecodeFlvToken(t *testing.T) {
	token := "wsSecret=key&wsTime=abc&codec=265&long=" + strings.Repeat("x", 256)
	response := wupResponse(t, token)
	got, err := decodeFlvToken(response)
	require.NoError(t, err)
	require.Equal(t, token, got)
	for i := range response {
		_, err := decodeFlvToken(response[:i])
		require.Error(t, err)
	}
	// 字段 7 声明了异常的向量长度，不能据此分配内存。
	for _, size := range []uint32{0x7fffffff, 0xffffffff, 20} {
		bad := []byte{0, 0, 0, 14, 0x10, 3, 0x7d, 0, 2, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(bad[9:], size)
		_, err := decodeFlvToken(bad)
		require.Error(t, err)
	}
}

func TestParseAntiCodeQueryErrors(t *testing.T) {
	_, err := parseAntiCode("wsSecret=key&wsTime=%", "room")
	var escapeErr url.EscapeError
	require.ErrorAs(t, err, &escapeErr)
	require.NotContains(t, err.Error(), "wsSecret=key")

	for _, query := range []string{"", "wsSecret=key", "wsSecret=key&wsTime="} {
		_, err := parseAntiCode(query, "room")
		require.EqualError(t, err, "虎牙播放参数缺少 wsTime")
	}
}

func TestParseAntiCode(t *testing.T) {
	for _, invalid := range []string{"wsSecret=&wsTime=abc",
		"wsTime=abc&wsSecret=old&ctype=huya_pc_exe&fm=YQ=="} {
		_, err := parseAntiCode(invalid, "room")
		require.Error(t, err)
	}
	// 解码器可以同时返回部分数据和错误，不能继续解析损坏的模板。
	_, err := parseAntiCode("wsTime=abc&wsSecret=old&ctype=huya_pc_exe&fm=YWJj!!", "room")
	var decodeErr base64.CorruptInputError
	require.ErrorAs(t, err, &decodeErr)

	token := "wsSecret=key&wsTime=abc&codec=265&extra=a%2Bb"
	query, err := parseAntiCode(token, "room")
	require.NoError(t, err)
	require.Equal(t, "codec=265&extra=a%2Bb&wsSecret=key&wsTime=abc", query)
}
