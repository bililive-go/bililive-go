package recorders

import (
	"context"
	"testing"

	"go.uber.org/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	evtmock "github.com/bililive-go/bililive-go/src/pkg/events/mock"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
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
