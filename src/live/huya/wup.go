package huya

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/TarsCloud/TarsGo/tars/protocol"
	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
	"github.com/TarsCloud/TarsGo/tars/protocol/res/requestf"
	"github.com/TarsCloud/TarsGo/tars/protocol/tup"
	"github.com/TarsCloud/TarsGo/tars/util/tools"
	"github.com/hr3lxphr6j/requests"

	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/pkg/tarsutil"
)

const (
	wupUA      = "pc_exe&7000000&official"
	maxWUPSize = 64 << 10
)

// 多个分区的网页流会在约两分钟后被 CDN 关闭，小程序的 TX 流也可能返回 403。
// 两种取流路径都向虎牙申请当前流的播放参数，失败时保留各自原有的地址和请求头。
func (l *Live) streamInfos(urls []*url.URL, headers map[string]string) []*live.StreamUrlInfo {
	// 每条线路独立持有请求头，WUP 失败时也不与其他线路或平台默认值共享。
	infos := make([]*live.StreamUrlInfo, len(urls))
	for i, u := range urls {
		streamHeaders := make(map[string]string, len(headers)+1)
		maps.Copy(streamHeaders, headers)
		infos[i] = &live.StreamUrlInfo{Url: u, HeadersForDownloader: streamHeaders}
	}
	if len(urls) == 0 {
		return infos
	}
	file := path.Base(urls[0].Path)
	name, ok := strings.CutSuffix(file, ".flv")
	if !ok || name == "" {
		return infos
	}
	token, err := l.getFlvToken(name)
	if err != nil {
		l.Logger.Debugf("虎牙 WUP 取流失败，沿用原地址: %v", err)
		return infos
	}

	// 同名流的各条 CDN 线路共用一次请求。不同流名的候选保留自己的参数。
	for _, info := range infos {
		if path.Base(info.Url.Path) == file {
			info.Url.RawQuery = token
			info.HeadersForDownloader["User-Agent"] = wupUA
		}
	}
	return infos
}

func (l *Live) getFlvToken(name string) (string, error) {
	body, err := cdnTokenRequest(name)
	if err != nil {
		return "", err
	}
	resp, err := l.RequestSession.Post("https://wup.huya.com",
		requests.Body(bytes.NewReader(body)), requests.Timeout(5*time.Second),
		requests.ContentType("application/octet-stream"), requests.UserAgent(wupUA),
		requests.Header("Origin", "https://www.huya.com"), requests.Referer("https://www.huya.com/"))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WUP 返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxWUPSize+1))
	if err != nil {
		return "", err
	}
	token, err := decodeFlvToken(data)
	if err != nil {
		return "", err
	}
	return parseAntiCode(token, name)
}

// getCdnTokenInfoEx 接收一个 TUP v3 的 tReq 结构，其中包含流名和匿名用户信息。
func cdnTokenRequest(name string) ([]byte, error) {
	b := codec.NewBuffer()
	b.WriteHead(codec.StructBegin, 0)
	b.WriteString("", 0)
	b.WriteString(name, 1)
	b.WriteInt32(0, 2)
	b.WriteHead(codec.StructBegin, 3) // tId
	b.WriteInt64(0, 0)
	b.WriteString("", 1)
	b.WriteString("", 2)
	b.WriteString(wupUA, 3)
	b.WriteString("", 4)
	b.WriteInt32(0, 5)
	b.WriteString("", 6)
	b.WriteString("", 7)
	b.WriteHead(codec.StructEnd, 0)
	b.WriteInt32(66, 4) // iAppId
	b.WriteHead(codec.StructEnd, 0)

	attrs := tup.NewUniAttribute()
	attrs.PutBuffer("tReq", b.ToBytes())
	payload := codec.NewBuffer()
	if err := attrs.Encode(payload); err != nil {
		return nil, err
	}
	return (&protocol.TarsProtocol{}).RequestPack(&requestf.RequestPacket{
		IVersion: 3, IRequestId: 1, SServantName: "liveui", SFuncName: "getCdnTokenInfoEx",
		SBuffer: tools.ByteToInt8(payload.ToBytes()),
	})
}

// WUP 包的前四字节为总长度，字段 7 是 TUP 属性表。逐层校验长度，
// 避免通用解码器直接按上游声明的向量长度分配内存。
func decodeFlvToken(data []byte) (string, error) {
	if len(data) < 4 || len(data) > maxWUPSize || int(binary.BigEndian.Uint32(data)) != len(data) {
		return "", errors.New("WUP 响应长度异常")
	}
	r := codec.NewReader(data[4:])
	var version int16
	if err := r.ReadInt16(&version, 1, true); err != nil || version != 3 {
		return "", errors.New("WUP 响应版本异常")
	}
	payload, err := tarsutil.ReadBytes(r, 7)
	if err != nil {
		return "", err
	}
	attrs := codec.NewReader(payload)
	if _, err := attrs.SkipTo(codec.MAP, 0, true); err != nil {
		return "", err
	}
	var count int32
	if err := attrs.ReadInt32(&count, 0, true); err != nil {
		return "", err
	}
	for range count {
		key, err := tarsutil.ReadString(attrs, 0, true)
		if err != nil {
			return "", err
		}
		value, err := tarsutil.ReadBytes(attrs, 1)
		if err != nil {
			return "", err
		}
		if key == "tRsp" {
			return parseFlvToken(value)
		}
	}
	return "", errors.New("WUP 响应缺少 tRsp")
}

func parseFlvToken(data []byte) (string, error) {
	r := codec.NewReader(data)
	if _, err := r.SkipTo(codec.StructBegin, 0, true); err != nil {
		return "", err
	}
	token, err := tarsutil.ReadString(r, 0, true)
	if err != nil {
		return "", err
	}
	if err := r.SkipToStructEnd(); err != nil {
		return "", err
	}
	return token, nil
}
