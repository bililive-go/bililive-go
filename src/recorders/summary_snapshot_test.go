package recorders

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	evtmock "github.com/bililive-go/bililive-go/src/pkg/events/mock"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

// TestRecorderSummaryHostNameSurvivesCacheEviction 验证删除房间提前清理共享缓存后，
// recorder 仍能通过内部快照获取主播名用于最终录制摘要。
func TestRecorderSummaryHostNameSurvivesCacheEviction(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cache := simplecache.New[live.Live, *live.Info]()
	mockLive := livemock.NewMockLive(ctrl)
	ed := evtmock.NewMockDispatcher(ctrl)

	cache.Set(mockLive, &live.Info{
		Live:     mockLive,
		HostName: "测试主播",
		RoomName: "测试房间",
	})

	ctx := context.WithValue(context.Background(), instance.Key, &instance.Instance{
		Cache:           cache,
		EventDispatcher: ed,
	})

	rec, err := NewRecorder(ctx, mockLive)
	require.NoError(t, err)
	r := rec.(*recorder)

	// 模拟删除房间时提前从共享缓存中移除了该 Live
	cache.Remove(mockLive)
	require.False(t, cache.Has(mockLive))

	hostName, ok := r.resolveSummaryHostName()
	assert.True(t, ok, "共享缓存已被移除时仍应命中录制器内的主播名快照")
	assert.Equal(t, "测试主播", hostName)
}

// TestTryRecordSkipsGracefullyWhenCacheMissing 验证并发删除房间清理缓存后，
// tryRecord 在缓存缺失时应记录警告并安全返回，而不是对 nil *live.Info 解引用 panic。
func TestTryRecordSkipsGracefullyWhenCacheMissing(t *testing.T) {
	prevCfg := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(prevCfg) })
	configs.SetCurrentConfig(configs.NewConfig())

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cache := simplecache.New[live.Live, *live.Info]()
	mockLive := livemock.NewMockLive(ctrl)
	ed := evtmock.NewMockDispatcher(ctrl)
	opts := live.MustNewOptions()
	logger := livelogger.New(1024, nil)
	streamURL, err := url.Parse("https://example.invalid/live.flv")
	require.NoError(t, err)

	mockLive.EXPECT().GetRawUrl().Return("https://live.bilibili.com/10001").AnyTimes()
	mockLive.EXPECT().GetLiveId().Return(types.LiveID("bilibili-10001")).AnyTimes()
	mockLive.EXPECT().GetPlatformCNName().Return("哔哩哔哩").AnyTimes()
	mockLive.EXPECT().GetOptions().Return(opts).AnyTimes()
	mockLive.EXPECT().GetLogger().Return(logger).AnyTimes()
	mockLive.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{Url: streamURL}}, nil)

	ctx := context.WithValue(context.Background(), instance.Key, &instance.Instance{
		Cache:           cache,
		EventDispatcher: ed,
	})

	rec, err := NewRecorder(ctx, mockLive)
	require.NoError(t, err)
	r := rec.(*recorder)

	// 共享缓存中不包含 mockLive 条目（模拟房间已被移除）
	require.False(t, cache.Has(mockLive))
	assert.NotPanics(t, func() {
		r.tryRecord(ctx)
	}, "缓存缺失时 tryRecord 不应因 nil info panic")
}
