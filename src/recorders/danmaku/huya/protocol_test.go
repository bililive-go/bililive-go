package huya

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
	"github.com/stretchr/testify/require"
)

// 按网页端字段构造的最小消息，不含真实用户数据。
// 弹幕的聊天栏颜色为 -1，飘屏颜色为 0x123456。礼物本次数量为 3，连击数为 18。
const (
	chatBody   = "0a0c1c2605416c6963650b1c2c360568656c6c6f4c5a00ff0b6a02001234560b"
	giftBody   = "000420033c4c56006603426f629012f61406e8998ee7b2ae"
	chatFrame  = "00071d00002900051105782d000020" + chatBody
	giftFrame  = "00071d00002100051119652d000018" + giftBody
	batchFrame = "00161d0000590608636861743a3132331900020a0105781d000020" + chatBody +
		"2c0b0a0119651d000018" + giftBody + "2c0b"
)

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()
	data, err := hex.DecodeString(s)
	require.NoError(t, err)
	return data
}

func TestHuyaCommands(t *testing.T) {
	require.Equal(t, decodeHex(t, "00101d00000f0900010608636861743a3132331600"), registerGroup("123"))
	require.Equal(t, decodeHex(t, "00141d000c"), command(cmdHeartbeat, nil))
}

func TestHuyaPush(t *testing.T) {
	var chats, gifts int
	c := Client{
		OnDanmaku: func(name, text string, color int) {
			require.Equal(t, "Alice", name)
			require.Equal(t, "hello", text)
			require.Equal(t, 0x123456, color)
			chats++
		},
		OnGift: func(name, gift string, num int) {
			require.Equal(t, "Bob", name)
			require.Equal(t, "虎粮", gift)
			require.Equal(t, 3, num)
			gifts++
		},
	}
	for _, frame := range []string{chatFrame, giftFrame, batchFrame} {
		kind, data, err := readCommand(decodeHex(t, frame))
		require.NoError(t, err)
		c.handlePush(kind, data)
	}
	require.Equal(t, 2, chats)
	require.Equal(t, 2, gifts)

	// 一条弹幕声明的字符串长度超出本条消息时，同批后续的礼物仍应正常转发。
	broken := strings.Replace(batchFrame, "360568656c6c6f", "36ff68656c6c6f", 1)
	kind, data, err := readCommand(decodeHex(t, broken))
	require.NoError(t, err)
	c.handlePush(kind, data)
	require.Equal(t, 2, chats)
	require.Equal(t, 3, gifts)

	c.OnGift = nil
	c.handleMessage(uriGift, decodeHex(t, giftBody))
	c.handleMessage(6298, decodeHex(t, chatBody))
	require.Equal(t, 2, chats)
}

func TestHuyaInvalidFrames(t *testing.T) {
	for _, s := range []string{chatFrame, giftFrame, batchFrame} {
		frame := decodeHex(t, s)
		for i := range frame {
			_, _, err := readCommand(frame[:i])
			require.Error(t, err, "截断位置 %d", i)
		}
	}
	c := Client{
		OnDanmaku: func(_, _ string, _ int) { t.Fatal("不应转发无效弹幕") },
		OnGift:    func(_, _ string, _ int) { t.Fatal("不应转发无效礼物") },
	}
	c.handlePush(cmdPushV2, decodeHex(t, "1902"))   // 消息数量被截断
	c.handlePush(cmdPushV2, decodeHex(t, "1900ff")) // 消息数量为负
	c.handlePush(cmdPushV2, decodeHex(t, "19027fffffff"))
	// 即使内部弹幕有效，批量推送条目缺少结构结束标记时也不能转发。
	c.handlePush(cmdPushV2, decodeHex(t, "1900010a0105781d000020"+chatBody))
	c.handlePush(cmdPush, decodeHex(t, "00051105782d0000ff"))
	c.handleMessage(uriDanmaku, decodeHex(t, "0a0b3600"))
	c.handleMessage(uriGift, decodeHex(t, "2c6600f6140161"))
	c.handleMessage(uriGift, decodeHex(t, "20ff6600f6140161")) // 礼物数量为负
	c.handleMessage(uriGift, decodeHex(t, "22"))               // 礼物数量被截断
}

func FuzzHuyaFrame(f *testing.F) {
	for _, sample := range []string{chatFrame, giftFrame, batchFrame} {
		frame, _ := hex.DecodeString(sample)
		f.Add(frame)
	}
	c := Client{OnDanmaku: func(_, _ string, _ int) {}, OnGift: func(_, _ string, _ int) {}}
	f.Fuzz(func(t *testing.T, frame []byte) {
		if kind, data, err := readCommand(frame); err == nil {
			c.handlePush(kind, data)
		}
	})
}

func TestHuyaLongMessage(t *testing.T) {
	// 超过 255 字节时使用四字节长度前缀，长度按字节而非字符计算。
	text := strings.Repeat("弹", 90)
	b := codec.NewBuffer()
	b.WriteHead(codec.StructBegin, 0)
	b.WriteHead(codec.StructEnd, 0)
	b.WriteString(text, 3)
	var got string
	c := Client{OnDanmaku: func(_, content string, _ int) { got = content }}
	c.handleMessage(uriDanmaku, b.ToBytes())
	require.Equal(t, text, got)
}

func TestHuyaTruncatedStrings(t *testing.T) {
	// 外层推送完整，只有消息内部的字符串长度与内容不符。
	for _, tc := range []struct {
		name string
		uri  int64
		body string
	}{
		{"短弹幕", uriDanmaku, "0a0b360568"},
		{"缺少短字符串长度", uriDanmaku, "0a0b36"},
		{"长弹幕", uriDanmaku, "0a0b370000010068"},
		{"长度字段不完整", uriDanmaku, "0a0b37000001"},
		{"长度溢出", uriDanmaku, "0a0b37ffffffff68"},
		{"弹幕类型错误", uriDanmaku, "0a0b3001"},
		{"短礼物名", uriGift, "20016600f6140668"},
		{"长礼物名", uriGift, "20016600f7140000010068"},
		{"弹幕昵称", uriDanmaku, "0a260568"},
		{"送礼昵称", uriGift, "2001660568"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Client{
				OnDanmaku: func(_, _ string, _ int) { t.Fatal("不应转发截断的弹幕") },
				OnGift:    func(_, _ string, _ int) { t.Fatal("不应转发截断的礼物") },
			}
			c.handleMessage(tc.uri, decodeHex(t, tc.body))
		})
	}
}

func TestHuyaDanmakuColor(t *testing.T) {
	for _, tc := range []struct {
		name, formats string
		want          int
	}{
		{"没有颜色", "", 0xffffff},
		{"仅飘屏", "6a02001234560b", 0x123456},
		{"飘屏优先于聊天栏", "5a02001234560b6a02006543210b", 0x654321},
		{"飘屏黑色", "5a02001234560b6a0c0b", 0},
		{"聊天栏零值不覆盖默认色", "5a0c0b6a00ff0b", 0xffffff},
		{"聊天栏和飘屏都是零值", "5a0c0b6a0c0b", 0},
		{"飘屏未指定颜色", "5a02001234560b6a10040b", 0x123456},
		{"飘屏颜色不完整", "5a02001234560b6a0200", 0x123456},
		{"飘屏结构缺少结束标记", "5a02001234560b6a0c", 0x123456},
		{"颜色超出范围", "6a02010000000b", 0xffffff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := -1
			c := Client{OnDanmaku: func(_, _ string, color int) { got = color }}
			c.handleMessage(uriDanmaku, decodeHex(t, "0a0b360168"+tc.formats))
			require.Equal(t, tc.want, got)
		})
	}
}
