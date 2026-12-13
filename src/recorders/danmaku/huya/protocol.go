package huya

import (
	"fmt"
	"io"

	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
)

// 虎牙网页端 WebSocketCommand 和推送 URI，消息体使用 Tars 编码。
const (
	cmdPush          = 7
	cmdRegisterGroup = 16
	cmdRegisterRsp   = 17
	cmdHeartbeat     = 20
	cmdPushV2        = 22

	uriDanmaku = 1400
	uriGift    = 6501
)

func command(kind int32, payload []byte) []byte {
	b := codec.NewBuffer()
	b.WriteInt32(kind, 0)
	b.WriteHead(codec.SimpleList, 1)
	b.WriteHead(codec.BYTE, 0)
	b.WriteInt32(int32(len(payload)), 0)
	b.WriteBytes(payload)
	return b.ToBytes()
}

func registerGroup(presenterUID string) []byte {
	// 弹幕与送礼都在 chat 分组，匿名订阅使用空令牌。
	b := codec.NewBuffer()
	b.WriteHead(codec.LIST, 0)
	b.WriteInt32(1, 0)
	b.WriteString("chat:"+presenterUID, 0)
	b.WriteString("", 1)
	return command(cmdRegisterGroup, b.ToBytes())
}

// readBytes 读取 Tars 的 byte 向量。Next 在数据不足时会返回剩余部分，需核对长度。
func readBytes(r *codec.Reader, tag byte) ([]byte, error) {
	if _, err := r.SkipTo(codec.SimpleList, tag, true); err != nil {
		return nil, err
	}
	if _, err := r.SkipTo(codec.BYTE, 0, true); err != nil {
		return nil, err
	}
	var size int32
	if err := r.ReadInt32(&size, 0, true); err != nil {
		return nil, err
	}
	if size < 0 || int(size) > r.Len() {
		return nil, fmt.Errorf("虎牙消息长度异常: %d", size)
	}
	data := r.Next(int(size))
	if len(data) != int(size) {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}

func readCommand(frame []byte) (int32, []byte, error) {
	r := codec.NewReader(frame)
	var kind int32
	if err := r.ReadInt32(&kind, 0, true); err != nil {
		return 0, nil, err
	}
	data, err := readBytes(r, 1)
	return kind, data, err
}

func (c *Client) handlePush(kind int32, data []byte) {
	r := codec.NewReader(data)
	switch kind {
	case cmdPush:
		// WSPushMessage 的 tag 0 是推送类型，后面才是 URI 和消息体。
		var uri int64
		if r.ReadInt64(&uri, 1, true) != nil {
			return
		}
		if msg, err := readBytes(r, 2); err == nil {
			c.handleMessage(uri, msg)
		}
	case cmdPushV2:
		// WSPushMessage_V2 一次下发多个 WSMsgItem，各自有独立的 URI。
		if _, err := r.SkipTo(codec.LIST, 1, true); err != nil {
			return
		}
		var count int32
		if r.ReadInt32(&count, 0, true) != nil || count < 0 || int(count) > len(data) {
			return
		}
		for range count {
			if _, err := r.SkipTo(codec.StructBegin, 0, true); err != nil {
				return
			}
			var uri int64
			if r.ReadInt64(&uri, 0, true) != nil {
				return
			}
			msg, err := readBytes(r, 1)
			if err != nil || r.SkipToStructEnd() != nil {
				return
			}
			c.handleMessage(uri, msg)
		}
	}
}

func (c *Client) handleMessage(uri int64, data []byte) {
	r := codec.NewReader(data)
	var name, text string
	switch uri {
	case uriDanmaku:
		if c.OnDanmaku == nil {
			return
		}
		// MessageNotice.tUserInfo.sNickName、sContent。
		if _, err := r.SkipTo(codec.StructBegin, 0, true); err != nil {
			return
		}
		if r.ReadString(&name, 2, false) != nil || r.SkipToStructEnd() != nil ||
			r.ReadString(&text, 3, true) != nil || text == "" {
			return
		}
		c.OnDanmaku(name, text, readColor(r))
	case uriGift:
		// SendItemSubBroadcastPacket.iItemCount 为本次赠送数量，不能用累计连击数。
		var num int32
		if c.OnGift == nil || r.ReadInt32(&num, 2, true) != nil || num <= 0 ||
			r.ReadString(&name, 6, false) != nil || r.ReadString(&text, 20, true) != nil || text == "" {
			return
		}
		c.OnGift(name, text, int(num))
	}
}

func readColor(r *codec.Reader) int {
	// 优先采用飘屏颜色，其次是聊天栏颜色。虎牙用 -1 表示默认颜色。
	color := 0xffffff
	for _, tag := range []byte{5, 6} {
		ok, err := r.SkipTo(codec.StructBegin, tag, false)
		if err != nil {
			break
		}
		if !ok {
			continue
		}
		var rgb int32
		if r.ReadInt32(&rgb, 0, false) != nil || r.SkipToStructEnd() != nil {
			break
		}
		if rgb > 0 && rgb <= 0xffffff {
			color = int(rgb)
		}
	}
	return color
}
