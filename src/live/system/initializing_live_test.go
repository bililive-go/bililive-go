package system

import (
	"context"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
	"github.com/bililive-go/bililive-go/src/live/internal"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestInitializingLivePreservesOriginalLiveIDAndLoggerRoomID(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := new(builder)

	u1, err := url.Parse("https://cdn.example.com/live/stream.m3u8?channel=1")
	assert.NoError(t, err)
	u2, err := url.Parse("https://cdn.example.com/live/stream.m3u8?channel=2")
	assert.NoError(t, err)

	orig1 := livemock.NewMockLive(ctrl)
	orig1.EXPECT().GetLiveId().Return(types.LiveID("m3u8-channel-1-id"))
	orig2 := livemock.NewMockLive(ctrl)
	orig2.EXPECT().GetLiveId().Return(types.LiveID("m3u8-channel-2-id"))

	init1, err := b.Build(orig1, u1)
	assert.NoError(t, err)
	init2, err := b.Build(orig2, u2)
	assert.NoError(t, err)

	assert.Equal(t, types.LiveID("m3u8-channel-1-id"), init1.GetLiveId())
	assert.Equal(t, types.LiveID("m3u8-channel-2-id"), init2.GetLiveId())
	assert.NotEqual(t, init1.GetLiveId(), init2.GetLiveId())
	assert.Equal(t, string(init1.GetLiveId()), init1.GetLogger().GetRoomID(), "初始化包装对象的 Logger roomID 必须与保留后的 LiveId 一致")
	assert.Equal(t, string(init2.GetLiveId()), init2.GetLogger().GetRoomID(), "初始化包装对象的 Logger roomID 必须与保留后的 LiveId 一致")
}

// 初始化完成后会用 OriginalLive 顶掉包装对象，期间热应用的房间选项必须同时落到原始 Live，
// 否则表现为"改了设置/重新扫码，老房间仍按改前的状态取流"。
func TestInitializingLiveForwardsOptionsToOriginal(t *testing.T) {
	ctrl := gomock.NewController(t)
	original := livemock.NewMockLive(ctrl)
	u, err := url.Parse("https://www.douyu.com/123456")
	assert.NoError(t, err)
	room := &configs.LiveRoom{Url: "https://www.douyu.com/123456", AudioOnly: true, NickName: "主播"}
	original.EXPECT().UpdateLiveOptionsbyConfig(gomock.Any(), room).Return(nil)
	underlyingOptions := live.MustNewOptions(live.WithAudioOnly(true), live.WithNickName("主播"))
	original.EXPECT().GetOptions().Return(underlyingOptions)

	l := &InitializingLive{BaseLive: internal.NewBaseLive(u), OriginalLive: original}
	assert.NoError(t, l.UpdateLiveOptionsbyConfig(context.Background(), room))

	opts := l.GetOptions()
	if assert.NotNil(t, opts) {
		assert.True(t, opts.AudioOnly, "初始化期间必须使用实际取流对象的选项")
		assert.Equal(t, "主播", opts.NickName)
	}
	assert.True(t, l.BaseLive.GetOptions().AudioOnly)
}

type blockingOriginalOptionsLive struct {
	live.Live
	options atomic.Pointer[live.Options]
	started chan struct{}
	release chan struct{}
}

func (original *blockingOriginalOptionsLive) GetOptions() *live.Options {
	return original.options.Load()
}

func (original *blockingOriginalOptionsLive) UpdateLiveOptionsbyConfig(_ context.Context, room *configs.LiveRoom) error {
	close(original.started)
	<-original.release
	original.options.Store(live.MustNewOptions(live.WithAudioOnly(room.AudioOnly)))
	return nil
}

func TestInitializingLiveReadsOriginalOptionsDuringUpdate(t *testing.T) {
	u, err := url.Parse("https://live.bilibili.com/123")
	assert.NoError(t, err)
	original := &blockingOriginalOptionsLive{started: make(chan struct{}), release: make(chan struct{})}
	oldOptions := live.MustNewOptions(live.WithAudioOnly(false))
	original.options.Store(oldOptions)
	initializing := &InitializingLive{BaseLive: internal.NewBaseLive(u), OriginalLive: original}
	done := make(chan error, 1)
	go func() {
		done <- initializing.UpdateLiveOptionsbyConfig(context.Background(), &configs.LiveRoom{Url: u.String(), AudioOnly: true})
	}()
	<-original.started
	assert.Same(t, oldOptions, initializing.GetOptions())
	close(original.release)
	assert.NoError(t, <-done)
	assert.True(t, initializing.GetOptions().AudioOnly)
}

// 原始 Live 拒绝时错误必须原样返回，交给上层记日志，而不是静默只更新一半
func TestInitializingLivePropagatesOriginalUpdateError(t *testing.T) {
	ctrl := gomock.NewController(t)
	original := livemock.NewMockLive(ctrl)
	u, err := url.Parse("https://www.douyu.com/123456")
	assert.NoError(t, err)
	room := &configs.LiveRoom{Url: "https://www.douyu.com/123456"}
	original.EXPECT().UpdateLiveOptionsbyConfig(gomock.Any(), room).Return(context.DeadlineExceeded)

	l := &InitializingLive{BaseLive: internal.NewBaseLive(u), OriginalLive: original}
	assert.ErrorIs(t, l.UpdateLiveOptionsbyConfig(context.Background(), room), context.DeadlineExceeded)
}

// freshInfoOriginalLive 记录是否收到强制刷新请求。
type freshInfoOriginalLive struct {
	*livemock.MockLive
	requested atomic.Int32
}

func (l *freshInfoOriginalLive) RequestFreshInfo() { l.requested.Add(1) }

// 初始化期间 GetInfo 由原始 Live 发起，主播名等缓存也在原始 Live 上，强制刷新必须转发过去。
func TestInitializingLiveForwardsRequestFreshInfo(t *testing.T) {
	ctrl := gomock.NewController(t)
	u, err := url.Parse("https://live.bilibili.com/123")
	assert.NoError(t, err)
	original := &freshInfoOriginalLive{MockLive: livemock.NewMockLive(ctrl)}

	l := &InitializingLive{BaseLive: internal.NewBaseLive(u), OriginalLive: original}
	live.RequestFreshInfo(l)
	assert.Equal(t, int32(1), original.requested.Load())

	// 原始 Live 未实现该接口时静默忽略。
	plain := &InitializingLive{BaseLive: internal.NewBaseLive(u), OriginalLive: livemock.NewMockLive(ctrl)}
	assert.NotPanics(t, func() { live.RequestFreshInfo(plain) })
}
