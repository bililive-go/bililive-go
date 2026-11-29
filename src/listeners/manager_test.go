package listeners

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	evtmock "github.com/bililive-go/bililive-go/src/pkg/events/mock"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestManagerAddAndRemoveListener(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.WithValue(context.Background(), instance.Key, &instance.Instance{})
	m := NewManager(ctx)
	backup := newListener
	newListener = func(ctx context.Context, live live.Live) Listener {
		ln := NewMockListener(ctrl)
		ln.EXPECT().Start().Return(nil)
		ln.EXPECT().Close()
		return ln
	}
	defer func() { newListener = backup }()
	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLiveId().Return(types.LiveID("test")).Times(3)
	assert.NoError(t, m.AddListener(context.Background(), l))
	assert.Equal(t, ErrListenerExist, m.AddListener(context.Background(), l))
	ln, err := m.GetListener(context.Background(), "test")
	assert.NoError(t, err)
	assert.NotNil(t, ln)
	assert.True(t, m.HasListener(context.Background(), "test"))
	assert.NoError(t, m.RemoveListener(context.Background(), "test"))
	assert.Equal(t, ErrListenerNotExist, m.RemoveListener(context.Background(), "test"))
	_, err = m.GetListener(context.Background(), "test")
	assert.Equal(t, ErrListenerNotExist, err)
	assert.False(t, m.HasListener(context.Background(), "test"))
}

func TestManagerStartAndClose(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any())
	oldCfg := configs.GetCurrentConfig()
	defer configs.SetCurrentConfig(oldCfg)
	configs.SetCurrentConfig(&configs.Config{
		RPC:       configs.RPC{Enable: false},
		LiveRooms: []configs.LiveRoom{{Url: "https://live.bilibili.com/1", IsListening: true}},
	})
	inst := &instance.Instance{
		EventDispatcher: ed,
	}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	backup := newListener
	newListener = func(ctx context.Context, live live.Live) Listener {
		ln := NewMockListener(ctrl)
		ln.EXPECT().Start().Return(nil)
		ln.EXPECT().Close()
		return ln
	}
	defer func() { newListener = backup }()
	m := NewManager(ctx)
	assert.NoError(t, m.Start(ctx))
	// 确定性验证 Start 已注册生命周期计数，再恢复计数供 Close 解除。
	inst.WaitGroup.Add(-1)
	inst.WaitGroup.Add(1)
	waitDone := make(chan struct{})
	go func() {
		inst.WaitGroup.Wait()
		close(waitDone)
	}()
	for i := 0; i < 3; i++ {
		l := livemock.NewMockLive(ctrl)
		id := types.LiveID(fmt.Sprintf("test_%d", i))
		l.EXPECT().GetLiveId().Return(id).AnyTimes()
		assert.NoError(t, m.AddListener(ctx, l))
	}
	m.Close(ctx)
	assert.NotPanics(t, func() { m.Close(ctx) })
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("manager 关闭后仍未解除主进程等待")
	}
}

func TestShouldBlockMainProcess(t *testing.T) {
	assert.False(t, shouldBlockMainProcess(nil))
	assert.False(t, shouldBlockMainProcess(&configs.Config{
		LiveRooms: []configs.LiveRoom{{IsListening: false}},
	}))
	assert.True(t, shouldBlockMainProcess(&configs.Config{RPC: configs.RPC{Enable: true}}))
	assert.True(t, shouldBlockMainProcess(&configs.Config{
		LiveRooms: []configs.LiveRoom{{IsListening: true}},
	}))
}

func TestManagerCloseWithoutBlockingMainProcess(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any())
	oldCfg := configs.GetCurrentConfig()
	defer configs.SetCurrentConfig(oldCfg)
	configs.SetCurrentConfig(&configs.Config{
		LiveRooms: []configs.LiveRoom{{IsListening: false}},
	})
	inst := &instance.Instance{EventDispatcher: ed}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := NewManager(ctx)

	assert.NoError(t, m.Start(ctx))
	assert.False(t, m.(*manager).blocksMainProcess)
	assert.NotPanics(t, func() { m.Close(ctx) })
}

func TestReplaceListenerUsesSynchronousHandoverAndInitialInfo(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oldListener := NewMockListener(ctrl)
	oldListener.EXPECT().CloseSync()
	newListenerMock := NewMockListener(ctrl)
	info := &live.Info{Status: true}
	newListenerMock.EXPECT().StartWithInfo(info).Return(nil)

	oldLive := livemock.NewMockLive(ctrl)
	oldLive.EXPECT().GetLiveId().Return(types.LiveID("old"))
	newLive := livemock.NewMockLive(ctrl)
	newLive.EXPECT().GetLiveId().Return(types.LiveID("new")).Times(2)

	m := &manager{savers: map[types.LiveID]Listener{"old": oldListener}}
	backup := newListener
	newListener = func(context.Context, live.Live) Listener { return newListenerMock }
	defer func() { newListener = backup }()

	assert.NoError(t, m.replaceListener(context.Background(), oldLive, newLive, info))
	assert.Same(t, newListenerMock, m.savers["new"])
	assert.NotContains(t, m.savers, types.LiveID("old"))
}
