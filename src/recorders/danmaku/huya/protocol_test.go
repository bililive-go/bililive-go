package huya

import (
	"encoding/hex"
	"testing"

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
	c.handlePush(cmdPushV2, decodeHex(t, "19027fffffff"))
	c.handlePush(cmdPush, decodeHex(t, "00051105782d0000ff"))
	c.handleMessage(uriDanmaku, decodeHex(t, "0a0b3600"))
	c.handleMessage(uriGift, decodeHex(t, "2c6600f6140161"))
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
