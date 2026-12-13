package servers

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
)

func TestHuyaGiftConfigUpdates(t *testing.T) {
	cfg := configs.NewConfig()
	fields := map[string]interface{}{"record_huya_gift": false}
	updates := map[string]interface{}{"danmaku": fields}
	require.NoError(t, applyConfigUpdates(cfg, updates))
	require.Equal(t, configs.BoolPtr(false), cfg.Danmaku.RecordHuyaGift)

	var override configs.OverridableConfig
	delete(fields, "record_huya_gift")
	require.NoError(t, applyOverridableConfigUpdates(&override, updates))
	require.Nil(t, override.Danmaku.RecordHuyaGift)
	fields["record_huya_gift"] = true
	require.NoError(t, applyOverridableConfigUpdates(&override, updates))
	require.NoError(t, override.Danmaku.ValidateWithPlatform("huya"))
	require.Equal(t, configs.BoolPtr(true), override.Danmaku.RecordHuyaGift)
	require.Nil(t, override.Danmaku.RecordDouyuGift)
	require.Nil(t, override.Danmaku.RecordGift)

	fields["record_huya_gift"] = nil
	require.NoError(t, applyOverridableConfigUpdates(&override, updates))
	require.NoError(t, override.Danmaku.ValidateWithPlatform("huya"))
	require.Nil(t, override.Danmaku.RecordHuyaGift)
	require.NoError(t, applyConfigUpdates(cfg, updates))
	require.Equal(t, configs.BoolPtr(true), cfg.Danmaku.RecordHuyaGift)
}
