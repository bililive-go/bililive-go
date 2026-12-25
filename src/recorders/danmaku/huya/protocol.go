package huya

import (
	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
	"github.com/bililive-go/bililive-go/src/pkg/tarsutil"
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

func readCommand(frame []byte) (int32, []byte, error) {
	r := codec.NewReader(frame)
	var kind int32
	if err := r.ReadInt32(&kind, 0, true); err != nil {
		return 0, nil, err
	}
	data, err := tarsutil.ReadBytes(r, 1)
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
		if msg, err := tarsutil.ReadBytes(r, 2); err == nil {
			c.handleMessage(uri, msg)
		}
	case cmdPushV2:
		// WSPushMessage_V2 一次下发多个 WSMsgItem，各自有独立的 URI。
		if _, err := r.SkipTo(codec.LIST, 1, true); err != nil {
			return
		}
		var count int32
		err := r.ReadInt32(&count, 0, true)
		if err != nil || count < 0 || int(count) > len(data) {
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
			msg, err := tarsutil.ReadBytes(r, 1)
			if err != nil {
				return
			}
			if r.SkipToStructEnd() != nil {
				return
			}
			c.handleMessage(uri, msg)
		}
	}
}

func (c *Client) handleMessage(uri int64, data []byte) {
	r := codec.NewReader(data)
	switch uri {
	case uriDanmaku:
		if c.OnDanmaku == nil {
			return
		}
		// MessageNotice.tUserInfo.sNickName、sContent。
		if _, err := r.SkipTo(codec.StructBegin, 0, true); err != nil {
			return
		}
		name, err := tarsutil.ReadString(r, 2, false)
		if err != nil {
			return
		}
		if r.SkipToStructEnd() != nil {
			return
		}
		text, err := tarsutil.ReadString(r, 3, true)
		if err != nil || text == "" {
			return
		}
		c.OnDanmaku(name, text, readColor(r))
	case uriGift:
		if c.OnGift == nil {
			return
		}
		// SendItemSubBroadcastPacket.iItemCount 为本次赠送数量，不能用累计连击数。
		var num int32
		err := r.ReadInt32(&num, 2, true)
		if err != nil || num <= 0 {
			return
		}
		name, err := tarsutil.ReadString(r, 6, false)
		if err != nil {
			return
		}
		text, err := tarsutil.ReadString(r, 20, true)
		if err != nil || text == "" {
			return
		}
		c.OnGift(name, text, int(num))
	}
}

func readColor(r *codec.Reader) int {
	// 先读聊天栏 tFormat，再用飘屏 tBulletFormat 的有效颜色覆盖。
	const chatFormat, bulletFormat = 5, 6
	color := 0xffffff
	for _, tag := range []byte{chatFormat, bulletFormat} {
		ok, err := r.SkipTo(codec.StructBegin, tag, false)
		if err != nil {
			break
		}
		if !ok {
			continue
		}
		// 虎牙以 -1 表示未指定颜色，可选字段缺失时保留初值。
		rgb := int32(-1)
		if r.ReadInt32(&rgb, 0, false) != nil {
			break
		}
		if r.SkipToStructEnd() != nil {
			break
		}
		// 网页端聊天栏仅应用正数颜色，飘屏则允许显式指定黑色。
		if (rgb > 0 && rgb <= 0xffffff) || (tag == bulletFormat && rgb == 0) {
			color = int(rgb)
		}
	}
	return color
}
