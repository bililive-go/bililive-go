package live

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

type handoverMockLive struct {
	Live
	rawURL    string
	liveID    types.LiveID
	opts      *Options
	logger    *livelogger.LiveLogger
	onGetInfo func()
}

func (m *handoverMockLive) GetLiveId() types.LiveID           { return m.liveID }
func (m *handoverMockLive) GetRawUrl() string                 { return m.rawURL }
func (m *handoverMockLive) GetPlatformCNName() string         { return "测试平台" }
func (m *handoverMockLive) GetOptions() *Options              { return m.opts }
func (m *handoverMockLive) GetLogger() *livelogger.LiveLogger { return m.logger }
func (m *handoverMockLive) GetInfo() (*Info, error) {
	if m.onGetInfo != nil {
		m.onGetInfo()
	}
	return &Info{Live: m, HostName: "新主播", RoomName: "新房间", Status: true}, nil
}

// TestWrappedLiveEvictCachePreventsReinsertAfterHandover 验证初始化交接期间在 GetInfo 内部
// 同步调用 EvictCache 后，外层 WrappedLive.GetInfo 返回时不会把已废弃的旧包装器重新写回缓存。
func TestWrappedLiveEvictCachePreventsReinsertAfterHandover(t *testing.T) {
	cache := simplecache.New[Live, *Info]()
	inner := &handoverMockLive{
		rawURL: "https://live.bilibili.com/10001",
		liveID: types.LiveID("live-handover-10001"),
		opts:   MustNewOptions(),
		logger: livelogger.New(1024, nil),
	}
	wrapped := NewWrappedLive(context.Background(), inner, cache).(*WrappedLive)
	defer wrapped.Close()

	// 先写入一条初始占位缓存
	cache.Set(wrapped, &Info{Live: wrapped, HostName: "旧占位", Initializing: true})
	require.True(t, cache.Has(wrapped))

	// 模拟 InitializingLive.GetInfo 在返回前同步派发初始化完成回调并驱逐旧包装器缓存
	inner.onGetInfo = func() {
		wrapped.EvictCache()
	}

	info, err := wrapped.GetInfo()
	require.NoError(t, err)
	require.NotNil(t, info)

	assert.False(t, cache.Has(wrapped), "交接驱逐后，旧 WrappedLive 不得重新写回缓存")
	assert.Equal(t, 0, cache.Len(), "缓存中不应残留已驱逐的旧包装器条目")

	// 后续 updateCachedInfo 也应为空操作
	wrapped.updateCachedInfo(func(i *Info) {
		i.HostName = "不应写回"
	})
	assert.False(t, cache.Has(wrapped))
}
