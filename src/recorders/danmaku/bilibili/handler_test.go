package bilibili

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDanmakuDefaultColor(t *testing.T) {
	// B 站的颜色字段缺失时沿用白色，不能把 Go 零值传给将 0 视为黑色的字幕和实时面板。
	msg, ok := parseDanmaku([]byte(`{"info":[[],"测试弹幕"]}`))
	require.True(t, ok)
	require.Equal(t, 0xffffff, msg.Color)

	encoded := base64.StdEncoding.EncodeToString(buildTestDm("彩色弹幕", 0x123456))
	msg, ok = parseDanmaku([]byte(`{"info":[[]],"dm_v2":"` + encoded + `"}`))
	require.True(t, ok)
	require.Equal(t, 0x123456, msg.Color)
}
