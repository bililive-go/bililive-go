package listeners

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	evtmock "github.com/bililive-go/bililive-go/src/pkg/events/mock"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
	"github.com/sirupsen/logrus"
)

func setupManagerTestConfig(t *testing.T, rooms []configs.LiveRoom) *configs.Config {
	t.Helper()
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = rooms
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())
	return cfg
}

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
	l.EXPECT().GetLiveId().Return(types.LiveID("test")).AnyTimes()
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
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })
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
		inst.Lives.Set(id, l)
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
	newLive.EXPECT().GetLiveId().Return(types.LiveID("new"))
	inst := &instance.Instance{}
	inst.Lives.Set("new", newLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)

	m := &manager{savers: map[types.LiveID]Listener{"old": oldListener}}
	backup := newListener
	newListener = func(context.Context, live.Live) Listener { return newListenerMock }
	defer func() { newListener = backup }()

	assert.NoError(t, m.replaceListener(ctx, oldLive, newLive, info))
	assert.Same(t, newListenerMock, m.savers["new"])
	assert.NotContains(t, m.savers, types.LiveID("old"))
}

// TestReplaceListenerPreservesListenerStartedByNewLiveSameID 验证初始化前后 LiveID 不变时，
// 若用户在 LiveMap 替换为 newLive 后、replaceListener 之前启动了 newLive 的监听，
// replaceListener 会将其视为有效状态直接保留，而不是误判为过期结果并删除房间。
func TestReplaceListenerPreservesListenerStartedByNewLiveSameID(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const sharedID types.LiveID = "same-id"
	oldLive := livemock.NewMockLive(ctrl)
	oldLive.EXPECT().GetLiveId().Return(sharedID)
	newLive := livemock.NewMockLive(ctrl)
	newLive.EXPECT().GetLiveId().Return(sharedID)
	// 新 listener 已由用户启动，不应被 Close 或 CloseSync
	startedNewListener := NewMockListener(ctrl)

	inst := &instance.Instance{}
	inst.Lives.Set(sharedID, newLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)

	m := &manager{
		savers:     map[types.LiveID]Listener{sharedID: startedNewListener},
		saverLives: map[types.LiveID]live.Live{sharedID: newLive},
	}

	assert.NoError(t, m.replaceListener(ctx, oldLive, newLive, &live.Info{Status: true}))
	assert.Same(t, startedNewListener, m.savers[sharedID])
	assert.Same(t, newLive, m.saverLives[sharedID])
	got, ok := inst.Lives.Get(sharedID)
	require.True(t, ok)
	assert.Same(t, newLive, got)
}

// TestReplaceListenerPreservesExistingNewLiveListenerWhenIDChanged 验证 LiveID 变化且 newLive 已并发启动监听时，
// replaceListener 会同步关闭残留的旧 listener 并保留新 listener。
func TestReplaceListenerPreservesExistingNewLiveListenerWhenIDChanged(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	oldLive := livemock.NewMockLive(ctrl)
	oldLive.EXPECT().GetLiveId().Return(types.LiveID("old-id"))
	newLive := livemock.NewMockLive(ctrl)
	newLive.EXPECT().GetLiveId().Return(types.LiveID("new-id"))

	oldLn := NewMockListener(ctrl)
	oldLn.EXPECT().CloseSync()
	startedNewLn := NewMockListener(ctrl)

	inst := &instance.Instance{}
	inst.Lives.Set("new-id", newLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)

	m := &manager{
		savers: map[types.LiveID]Listener{
			"old-id": oldLn,
			"new-id": startedNewLn,
		},
		saverLives: map[types.LiveID]live.Live{
			"old-id": oldLive,
			"new-id": newLive,
		},
	}

	assert.NoError(t, m.replaceListener(ctx, oldLive, newLive, &live.Info{Status: true}))
	assert.NotContains(t, m.savers, types.LiveID("old-id"))
	assert.Same(t, startedNewLn, m.savers["new-id"])
	assert.Same(t, newLive, m.saverLives["new-id"])
}

// TestInitializingFinishedKeepsLiveWhenNewListenerStartFails 验证新 listener StartWithInfo 失败时，
// 若房间配置仍存在，会降级保留已完成初始化的 Live（避免配置在而列表消失），并清理旧 listener 与旧初始化对象。
func TestInitializingFinishedKeepsLiveWhenNewListenerStartFails(t *testing.T) {
	const rawURL = "https://example.com/start-fail"
	const oldID types.LiveID = "init-start-fail"
	const newID types.LiveID = "real-start-fail"
	setupManagerTestConfig(t, []configs.LiveRoom{{Url: rawURL, LiveId: oldID, IsListening: true}})

	ctrl := gomock.NewController(t)
	oldLive := livemock.NewMockLive(ctrl)
	oldLive.EXPECT().GetLiveId().Return(oldID).AnyTimes()
	oldLive.EXPECT().Close()

	originalLive := livemock.NewMockLive(ctrl)
	originalLive.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()
	originalLive.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	originalLive.EXPECT().SetLiveIdByString("real-start-fail")
	originalLive.EXPECT().GetLiveId().Return(newID).AnyTimes()
	originalLive.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	oldLn := NewMockListener(ctrl)
	oldLn.EXPECT().CloseSync()
	newLn := NewMockListener(ctrl)
	newLn.EXPECT().StartWithInfo(gomock.Any()).Return(errors.New("start failed"))
	newLn.EXPECT().Close()

	backup := newListener
	newListener = func(context.Context, live.Live) Listener { return newLn }
	t.Cleanup(func() { newListener = backup })

	cache := simplecache.New[live.Live, *live.Info]()
	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(oldID, oldLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := &manager{
		savers:     map[types.LiveID]Listener{oldID: oldLn},
		saverLives: map[types.LiveID]live.Live{oldID: oldLive},
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)

	registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
		InitializingLive: oldLive,
		Live:             originalLive,
		Info:             &live.Info{Live: originalLive, CustomLiveId: "real-start-fail", HostName: "主播"},
	}))

	got, ok := inst.Lives.Get(newID)
	require.True(t, ok, "配置仍存在时应降级保留已完成初始化的 Live，避免从房间列表消失")
	assert.False(t, inst.Lives.Has(oldID))
	assert.False(t, m.HasListener(ctx, oldID))
	assert.False(t, m.HasListener(ctx, newID))
	got.Close()
}

// TestAddListenerSwitchesToHandedOffLiveAndRejectsClosedStaleLive 验证：
// 1. 并发 start 持有旧 initializingLive 时，若 LiveMap 已交接为新 WrappedLive，AddListener 自动切换到新对象；
// 2. 若旧 initializingLive 已关闭且 LiveMap 中已无对应交接对象（已删除），拒绝启动僵尸 listener。
func TestAddListenerSwitchesToHandedOffLiveAndRejectsClosedStaleLive(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	initBase := livemock.NewMockLive(ctrl)
	initBase.EXPECT().GetLiveId().Return(types.LiveID("stale-init")).AnyTimes()
	initBase.EXPECT().GetRawUrl().Return("https://example.com/stale").AnyTimes()

	realBase := livemock.NewMockLive(ctrl)
	realBase.EXPECT().GetLiveId().Return(types.LiveID("handed-real")).AnyTimes()
	realBase.EXPECT().GetRawUrl().Return("https://example.com/stale").AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	initWrapped := live.NewWrappedLive(context.Background(), initBase, cache)
	handedOffWrapped := live.NewWrappedLiveFrom(context.Background(), realBase, cache, initWrapped)
	defer handedOffWrapped.Close()
	// 模拟初始化回调已完成交接并关闭旧对象
	initWrapped.Close()

	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set("handed-real", handedOffWrapped)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := NewManager(ctx).(*manager)

	var listenedLive live.Live
	lnMock := NewMockListener(ctrl)
	lnMock.EXPECT().Start().Return(nil)
	lnMock.EXPECT().Close()
	backup := newListener
	newListener = func(_ context.Context, l live.Live) Listener {
		listenedLive = l
		return lnMock
	}
	t.Cleanup(func() { newListener = backup })

	// 场景 1：传入已关闭的旧 initializingLive，自动切换到交接后的 handedOffWrapped
	require.NoError(t, m.AddListener(ctx, initWrapped))
	assert.Same(t, handedOffWrapped, listenedLive, "应自动切换到交接后的新 Live 启动监听")
	assert.True(t, m.HasListener(ctx, "handed-real"))
	assert.False(t, m.HasListener(ctx, "stale-init"))
	require.NoError(t, m.RemoveListener(ctx, "handed-real"))

	// 场景 2：房间已从 LiveMap 删除且旧对象已关闭，拒绝启动僵尸 listener
	inst.Lives.Delete("handed-real")
	err := m.AddListener(ctx, initWrapped)
	assert.ErrorIs(t, err, ErrInitializingResultExpired, "已关闭且无交接对象的旧 Live 不得启动监听")
	assert.False(t, m.HasListener(ctx, "stale-init"))

	// 场景 3：对象尚未 Close（模拟 removeLiveImpl 摘除 LiveMap 后、defer Close 前的窗口），
	// 因已不在 LiveMap 中，同样必须拒绝启动 listener。
	unclosedBase := livemock.NewMockLive(ctrl)
	unclosedBase.EXPECT().GetLiveId().Return(types.LiveID("removed-unclosed")).AnyTimes()
	unclosedBase.EXPECT().GetRawUrl().Return("https://example.com/removed").AnyTimes()
	unclosedWrapped := live.NewWrappedLive(context.Background(), unclosedBase, cache)
	defer unclosedWrapped.Close()
	err = m.AddListener(ctx, unclosedWrapped)
	assert.ErrorIs(t, err, ErrInitializingResultExpired, "已从 LiveMap 摘除但尚未 Close 的对象也不得启动监听")
	assert.False(t, m.HasListener(ctx, "removed-unclosed"))
}

func TestReplaceListenerRejectsExpiredInitializingResult(t *testing.T) {
	ctrl := gomock.NewController(t)
	newLive := livemock.NewMockLive(ctrl)
	newLive.EXPECT().GetLiveId().Return(types.LiveID("new"))
	ctx := context.WithValue(context.Background(), instance.Key, &instance.Instance{})
	m := &manager{savers: map[types.LiveID]Listener{"old": NewMockListener(ctrl)}}

	assert.ErrorIs(t, m.replaceListener(ctx, nil, newLive, &live.Info{}), ErrInitializingResultExpired)
}

func TestInitializingFinishedIgnoresRoomRemovedDuringInitialization(t *testing.T) {
	setupManagerTestConfig(t, nil)

	ctrl := gomock.NewController(t)
	oldLive := livemock.NewMockLive(ctrl)
	originalLive := livemock.NewMockLive(ctrl)
	oldID := types.LiveID("initializing-id")
	rawURL := "https://example.com/room"
	oldLive.EXPECT().GetLiveId().Return(oldID)
	oldLive.EXPECT().Close()
	originalLive.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()}))
	originalLive.EXPECT().GetRawUrl().Return(rawURL)

	cache := simplecache.New[live.Live, *live.Info]()
	cache.Set(oldLive, &live.Info{Live: oldLive, Initializing: true})
	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(oldID, oldLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := &manager{
		savers:     make(map[types.LiveID]Listener),
		saverLives: make(map[types.LiveID]live.Live),
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)
	require.NotNil(t, registered)

	assert.NotPanics(t, func() {
		registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
			InitializingLive: oldLive,
			Live:             originalLive,
			Info:             &live.Info{},
		}))
	})
	assert.False(t, inst.Lives.Has(oldID), "迟到回调不应把已删除房间留在 LiveMap")
	assert.False(t, cache.Has(oldLive), "迟到回调应清理旧初始化对象的缓存")
}

// TestInitializingFinishedPreservesLiveWhenOnlyListeningStopped 验证用户仅停止监听时，
// 初始化交接因旧 listener 不存在不会把已完成初始化的 WrappedLive 从 LiveMap 误删。
func TestInitializingFinishedPreservesLiveWhenOnlyListeningStopped(t *testing.T) {
	const rawURL = "https://example.com/stopped-room"
	const oldID types.LiveID = "init-stopped"
	const newID types.LiveID = "real-stopped"
	setupManagerTestConfig(t, []configs.LiveRoom{{Url: rawURL, IsListening: true}})

	ctrl := gomock.NewController(t)
	oldLive := livemock.NewMockLive(ctrl)
	originalLive := livemock.NewMockLive(ctrl)
	oldLive.EXPECT().GetLiveId().Return(oldID).AnyTimes()
	oldLive.EXPECT().Close()
	originalLive.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()
	originalLive.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	originalLive.EXPECT().SetLiveIdByString("custom-stopped")
	originalLive.EXPECT().GetLiveId().Return(newID).AnyTimes()
	originalLive.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(oldID, oldLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	// 模拟用户已经先一步停止监听，savers 中已无 oldID 的 listener
	m := &manager{
		savers:     make(map[types.LiveID]Listener),
		saverLives: make(map[types.LiveID]live.Live),
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)

	info := &live.Info{Live: originalLive, CustomLiveId: "custom-stopped", HostName: "主播A", Status: true}
	registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
		InitializingLive: oldLive,
		Live:             originalLive,
		Info:             info,
	}))

	got, ok := inst.Lives.Get(newID)
	require.True(t, ok, "仅停止监听时不应误删已完成初始化的 Live")
	assert.False(t, inst.Lives.Has(oldID))
	assert.True(t, live.IsHandedOffFrom(got, oldLive))
	assert.False(t, m.HasListener(ctx, newID), "已停止监听的房间不应重新启动 listener")
	assert.Same(t, originalLive, info.Live, "回调不得就地篡改调用方传入的共享 Info.Live")
	got.Close()
}

// TestInitializingFinishedDoesNotHarmReaddedRoomWithSameURLAndID 验证房间删除后按同 URL、同 LiveID
// 重新添加时，旧初始化回调迟到到达绝不误删新房间的配置、LiveMap 或 listener。
func TestInitializingFinishedDoesNotHarmReaddedRoomWithSameURLAndID(t *testing.T) {
	const rawURL = "https://example.com/readded-room"
	const sharedID types.LiveID = "same-live-id"
	setupManagerTestConfig(t, []configs.LiveRoom{{Url: rawURL, LiveId: sharedID, IsListening: true}})

	ctrl := gomock.NewController(t)
	oldInitLive := livemock.NewMockLive(ctrl)
	oldOriginal := livemock.NewMockLive(ctrl)
	readdedLive := livemock.NewMockLive(ctrl)
	readdedListener := NewMockListener(ctrl)

	oldInitLive.EXPECT().GetLiveId().Return(sharedID).AnyTimes()
	oldInitLive.EXPECT().Close()
	oldOriginal.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()
	oldOriginal.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	// readdedListener 不应被 Close！gomock 会验证没有多余调用

	cache := simplecache.New[live.Live, *live.Info]()
	cache.Set(oldInitLive, &live.Info{Live: oldInitLive, Initializing: true})
	cache.Set(readdedLive, &live.Info{Live: readdedLive, HostName: "新房间"})

	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(sharedID, readdedLive)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := &manager{
		savers:     map[types.LiveID]Listener{sharedID: readdedListener},
		saverLives: map[types.LiveID]live.Live{sharedID: readdedLive},
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)

	registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
		InitializingLive: oldInitLive,
		Live:             oldOriginal,
		Info:             &live.Info{Live: oldOriginal},
	}))

	got, ok := inst.Lives.Get(sharedID)
	require.True(t, ok)
	assert.Same(t, readdedLive, got, "旧初始化回调不得删除或替换重新添加的新房间")
	assert.Same(t, readdedListener, m.savers[sharedID], "旧初始化回调不得停止同 LiveID 新房间的 listener")
	assert.False(t, cache.Has(oldInitLive), "旧初始化对象缓存应被清理")
	assert.True(t, cache.Has(readdedLive), "新房间缓存应保持完好")
	_, cfgErr := configs.GetCurrentConfig().GetLiveRoomByUrl(rawURL)
	assert.NoError(t, cfgErr, "新房间配置应保持完好")
}

// TestInitializingFinishedResolvesAliasLiveIDConflict 验证两个别名 URL 解析出相同平台 LiveID 时，
// 冲突分支会明确清理重复别名房间的 LiveMap、listener、缓存与配置，且不影响已有主房间。
func TestInitializingFinishedResolvesAliasLiveIDConflict(t *testing.T) {
	const primaryURL = "https://www.douyu.com/123456"
	const aliasURL = "https://www.douyu.com/alias-room"
	const primaryID types.LiveID = "platform-123456"
	const aliasInitID types.LiveID = "init-alias"
	setupManagerTestConfig(t, []configs.LiveRoom{
		{Url: primaryURL, LiveId: primaryID, IsListening: true},
		{Url: aliasURL, LiveId: aliasInitID, IsListening: true},
	})

	ctrl := gomock.NewController(t)
	primaryLive := livemock.NewMockLive(ctrl)
	primaryLive.EXPECT().GetRawUrl().Return(primaryURL).AnyTimes()
	primaryListener := NewMockListener(ctrl)

	aliasOriginal := livemock.NewMockLive(ctrl)
	aliasOriginal.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()
	aliasOriginal.EXPECT().GetRawUrl().Return(aliasURL).AnyTimes()
	aliasOriginal.EXPECT().SetLiveIdByString("123456")
	aliasOriginal.EXPECT().GetLiveId().Return(primaryID).AnyTimes()
	aliasOriginal.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	aliasInitBase := livemock.NewMockLive(ctrl)
	aliasInitBase.EXPECT().GetLiveId().Return(aliasInitID).AnyTimes()
	aliasInitBase.EXPECT().GetRawUrl().Return(aliasURL).AnyTimes()
	aliasInitBase.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	aliasInitWrapped := live.NewWrappedLive(context.Background(), aliasInitBase, cache)
	cache.Set(aliasInitWrapped, &live.Info{Live: aliasInitWrapped, Initializing: true})
	cache.Set(primaryLive, &live.Info{Live: primaryLive, HostName: "主房间"})

	aliasListener := NewMockListener(ctrl)
	aliasListener.EXPECT().Close()

	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(primaryID, primaryLive)
	inst.Lives.Set(aliasInitID, aliasInitWrapped)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := &manager{
		savers: map[types.LiveID]Listener{
			primaryID:   primaryListener,
			aliasInitID: aliasListener,
		},
		saverLives: map[types.LiveID]live.Live{
			primaryID:   primaryLive,
			aliasInitID: aliasInitWrapped,
		},
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)

	sharedInfo := &live.Info{Live: aliasOriginal, CustomLiveId: "123456", HostName: "斗鱼主播"}
	registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
		InitializingLive: aliasInitWrapped,
		Live:             aliasOriginal,
		Info:             sharedInfo,
	}))

	// 1. 已有主房间应完全不受影响
	gotPrimary, ok := inst.Lives.Get(primaryID)
	require.True(t, ok)
	assert.Same(t, primaryLive, gotPrimary)
	assert.Same(t, primaryListener, m.savers[primaryID])
	assert.True(t, cache.Has(primaryLive))
	_, err := configs.GetCurrentConfig().GetLiveRoomByUrl(primaryURL)
	assert.NoError(t, err, "主房间配置不应被删除")

	// 2. 重复的别名房间应被彻底清理，且外层 sharedInfo 未被篡改指向已关闭的 wrapper
	assert.False(t, inst.Lives.Has(aliasInitID), "冲突的别名初始化对象应从 LiveMap 移除")
	assert.False(t, m.HasListener(ctx, aliasInitID), "冲突的别名 listener 应被关闭并移除")
	assert.False(t, cache.Has(aliasInitWrapped), "冲突的别名缓存应被驱逐")
	assert.Equal(t, 1, cache.Len(), "缓存中不应残留已关闭的冲突 wrapper 条目")
	assert.Same(t, aliasOriginal, sharedInfo.Live, "冲突分支不应修改外层共享 Info.Live")
	_, err = configs.GetCurrentConfig().GetLiveRoomByUrl(aliasURL)
	assert.Error(t, err, "重复别名配置应被移除")
}

// TestInitializingFinishedConcurrentWithStopAndRemove 在 -race 下并发执行初始化交接、停止监听与删除。
func TestInitializingFinishedConcurrentWithStopAndRemove(t *testing.T) {
	const rawURL = "https://example.com/race-room"
	const initID types.LiveID = "race-init"
	const realID types.LiveID = "race-real"
	setupManagerTestConfig(t, []configs.LiveRoom{{Url: rawURL, LiveId: initID, IsListening: true}})

	ctrl := gomock.NewController(t)
	initBase := livemock.NewMockLive(ctrl)
	initBase.EXPECT().GetLiveId().Return(initID).AnyTimes()
	initBase.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	initBase.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	origLive := livemock.NewMockLive(ctrl)
	origLive.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()
	origLive.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	origLive.EXPECT().SetLiveIdByString("real").AnyTimes()
	origLive.EXPECT().GetLiveId().Return(realID).AnyTimes()
	origLive.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	oldLn := NewMockListener(ctrl)
	oldLn.EXPECT().Close().AnyTimes()
	oldLn.EXPECT().CloseSync().AnyTimes()
	newLn := NewMockListener(ctrl)
	newLn.EXPECT().StartWithInfo(gomock.Any()).Return(nil).AnyTimes()
	newLn.EXPECT().Close().AnyTimes()

	backup := newListener
	newListener = func(context.Context, live.Live) Listener { return newLn }
	t.Cleanup(func() { newListener = backup })

	cache := simplecache.New[live.Live, *live.Info]()
	initWrapped := live.NewWrappedLive(context.Background(), initBase, cache)
	inst := &instance.Instance{Cache: cache}
	inst.Lives.Set(initID, initWrapped)
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	m := &manager{
		savers:     map[types.LiveID]Listener{initID: oldLn},
		saverLives: map[types.LiveID]live.Live{initID: initWrapped},
	}

	var registered *events.EventListener
	ed := evtmock.NewMockDispatcher(ctrl)
	ed.EXPECT().AddEventListener(RoomInitializingFinished, gomock.Any()).Do(
		func(_ events.EventType, listener *events.EventListener) { registered = listener },
	)
	m.registryListener(ctx, ed)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		registered.Handler(events.NewEvent(RoomInitializingFinished, live.InitializingFinishedParam{
			InitializingLive: initWrapped,
			Live:             origLive,
			Info:             &live.Info{Live: origLive, CustomLiveId: "real", HostName: "竞态测试"},
		}))
	}()
	go func() {
		defer wg.Done()
		_ = m.RemoveListener(ctx, initID)
		removed := inst.Lives.DeleteIfMatches(func(_ types.LiveID, candidate live.Live) bool {
			return live.IsHandedOffFrom(candidate, initWrapped)
		})
		for _, l := range removed {
			live.EvictLiveCache(cache, l)
			l.Close()
		}
		initWrapped.Close()
	}()
	wg.Wait()
}
