package servers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/recorders"
	"github.com/bililive-go/bililive-go/src/types"
)

type removalTrackingRecorderManager struct {
	active  map[types.LiveID]bool
	removed []types.LiveID
}

func (m *removalTrackingRecorderManager) Start(context.Context) error { return nil }
func (m *removalTrackingRecorderManager) Close(context.Context)       {}
func (m *removalTrackingRecorderManager) AddRecorder(context.Context, live.Live) error {
	return nil
}
func (m *removalTrackingRecorderManager) RemoveRecorder(_ context.Context, id types.LiveID) error {
	if !m.active[id] {
		return recorders.ErrRecorderNotExist
	}
	delete(m.active, id)
	m.removed = append(m.removed, id)
	return nil
}
func (m *removalTrackingRecorderManager) RestartRecorder(context.Context, live.Live) error {
	return nil
}
func (m *removalTrackingRecorderManager) GetRecorder(context.Context, types.LiveID) (recorders.Recorder, error) {
	return nil, recorders.ErrRecorderNotExist
}
func (m *removalTrackingRecorderManager) HasRecorder(_ context.Context, id types.LiveID) bool {
	return m.active[id]
}
func (m *removalTrackingRecorderManager) GetAllParserPIDs() []int { return nil }
func (m *removalTrackingRecorderManager) GetRecorderStatus(context.Context, types.LiveID) (map[string]interface{}, error) {
	return nil, recorders.ErrRecorderNotExist
}
func (m *removalTrackingRecorderManager) GetActiveRecordingsCount() int { return len(m.active) }
func (m *removalTrackingRecorderManager) WaitForNotifications()         {}

func TestRemoveLiveImplRemovesRecorderWithoutListener(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://example.com/live/test"
	const liveID types.LiveID = "test-live"
	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(liveID).AnyTimes()
	liveObj.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	liveObj.EXPECT().Close().Times(1)

	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
	}
	inst.Cache.Set(liveObj, &live.Info{Live: liveObj})
	ctx := ctxWithInstance(inst)
	inst.Ctx = ctx
	listeners.NewManager(ctx)
	recorderMgr := &removalTrackingRecorderManager{active: map[types.LiveID]bool{liveID: true}}
	inst.RecorderManager = recorderMgr
	inst.Lives.Set(liveID, liveObj)

	require.NoError(t, removeLiveImpl(ctx, liveObj))
	assert.Equal(t, []types.LiveID{liveID}, recorderMgr.removed)
	assert.False(t, recorderMgr.HasRecorder(ctx, liveID))
	assert.False(t, inst.Lives.Has(liveID))
	assert.False(t, inst.Cache.Has(liveObj))
	_, err := configs.GetCurrentConfig().GetLiveRoomByUrl(roomURL)
	assert.Error(t, err)
}

type stubListenerManager struct {
	hasFn    func(types.LiveID) bool
	removeFn func(types.LiveID) error
}

func (m *stubListenerManager) Start(context.Context) error                    { return nil }
func (m *stubListenerManager) Close(context.Context)                          {}
func (m *stubListenerManager) AddListener(context.Context, live.Live) error   { return nil }
func (m *stubListenerManager) GetListener(context.Context, types.LiveID) (listeners.Listener, error) {
	return nil, listeners.ErrListenerNotExist
}
func (m *stubListenerManager) HasListener(_ context.Context, id types.LiveID) bool {
	if m.hasFn != nil {
		return m.hasFn(id)
	}
	return false
}
func (m *stubListenerManager) RemoveListener(_ context.Context, id types.LiveID) error {
	if m.removeFn != nil {
		return m.removeFn(id)
	}
	return listeners.ErrListenerNotExist
}

// TestRemoveLiveImplIgnoresListenerNotExistTOCTOU 验证当 listener 在并发间已被移除（返回 ErrListenerNotExist）时，
// removeLiveImpl 仍视为幂等成功，并正常清理 Live 与缓存。
func TestRemoveLiveImplIgnoresListenerNotExistTOCTOU(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://example.com/live/toctou"
	const liveID types.LiveID = "toctou-live"
	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, LiveId: liveID}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(liveID).AnyTimes()
	liveObj.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	liveObj.EXPECT().Close().Times(1)

	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
		// 模拟 HasListener 为 true、但 RemoveListener 实际返回 ErrListenerNotExist 的 TOCTOU 窗口
		ListenerManager: &stubListenerManager{
			hasFn:    func(types.LiveID) bool { return true },
			removeFn: func(types.LiveID) error { return listeners.ErrListenerNotExist },
		},
	}
	inst.Cache.Set(liveObj, &live.Info{Live: liveObj})
	ctx := ctxWithInstance(inst)
	inst.Ctx = ctx
	inst.Lives.Set(liveID, liveObj)

	require.NoError(t, removeLiveImpl(ctx, liveObj))
	assert.False(t, inst.Lives.Has(liveID))
	assert.False(t, inst.Cache.Has(liveObj))
}

// TestRemoveLiveImplClosesRemovedLivesEvenOnListenerError 验证 RemoveListener 返回真实错误时，
// 已摘除的 removedLives 仍会通过 defer 被 Close 并驱逐缓存，不发生调度器/缓存泄漏。
func TestRemoveLiveImplClosesRemovedLivesEvenOnListenerError(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://example.com/live/err-cleanup"
	const liveID types.LiveID = "err-cleanup-live"
	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, LiveId: liveID}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(liveID).AnyTimes()
	liveObj.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	liveObj.EXPECT().Close().Times(1)

	boom := errors.New("remove listener failed")
	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
		ListenerManager: &stubListenerManager{
			removeFn: func(types.LiveID) error { return boom },
		},
	}
	inst.Cache.Set(liveObj, &live.Info{Live: liveObj})
	ctx := ctxWithInstance(inst)
	inst.Ctx = ctx
	inst.Lives.Set(liveID, liveObj)

	err := removeLiveImpl(ctx, liveObj)
	require.ErrorIs(t, err, boom)
	assert.False(t, inst.Lives.Has(liveID))
	assert.False(t, inst.Cache.Has(liveObj))
}

// TestRemoveLiveImplDoesNotDeleteConcurrentlyReaddedRoomWithSameURL 验证删除旧初始化房间时，
// 若同 URL 已并发重新添加了新房间，旧删除请求绝不误删新房间的 LiveMap、配置与 listener。
func TestRemoveLiveImplDoesNotDeleteConcurrentlyReaddedRoomWithSameURL(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://example.com/live/readd-race"
	const oldID types.LiveID = "old-init-id"
	const newID types.LiveID = "new-platform-id"
	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, LiveId: newID, IsListening: true}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	ctrl := gomock.NewController(t)
	oldTarget := livemock.NewMockLive(ctrl)
	oldTarget.EXPECT().GetLiveId().Return(oldID).AnyTimes()
	oldTarget.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	oldTarget.EXPECT().Close().Times(1)

	readdedBase := livemock.NewMockLive(ctrl)
	readdedBase.EXPECT().GetLiveId().Return(newID).AnyTimes()
	readdedBase.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	readdedBase.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	readdedBase.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	readdedLive := live.NewWrappedLive(context.Background(), readdedBase, cache)
	defer readdedLive.Close()
	cache.Set(readdedLive, &live.Info{Live: readdedLive, HostName: "新房间"})

	var removedIDs []types.LiveID
	inst := &instance.Instance{
		Cache: cache,
		ListenerManager: &stubListenerManager{
			removeFn: func(id types.LiveID) error {
				removedIDs = append(removedIDs, id)
				return nil
			},
		},
	}
	// LiveMap 中已变为新添加的房间（不是 oldTarget，也不是 oldTarget 的交接产物）
	inst.Lives.Set(newID, readdedLive)
	ctx := ctxWithInstance(inst)
	inst.Ctx = ctx

	err := removeLiveImpl(ctx, oldTarget)
	require.Error(t, err, "针对已失效旧对象的删除应返回未找到，而非误删新房间")
	got, ok := inst.Lives.Get(newID)
	require.True(t, ok)
	assert.Same(t, readdedLive, got, "重新添加的同 URL 新房间必须保留在 LiveMap")
	assert.True(t, cache.Has(readdedLive), "新房间缓存不得被清除")
	assert.Empty(t, removedIDs, "不得移除新房间的 listener")
	_, cfgErr := configs.GetCurrentConfig().GetLiveRoomByUrl(roomURL)
	assert.NoError(t, cfgErr, "新房间配置不得被删除")
}

// TestRemoveLiveImplDeletesHandedOffLiveByLineageAndConcurrentCloseSafe 验证删除初始化中房间时，
// 即使对象刚完成初始化交接换成了新 LiveID 的 WrappedLive，仍能按血缘精准删除、回收新旧 ID 的 listener/recorder，
// 且与并发 Close 不会 panic。
func TestRemoveLiveImplDeletesHandedOffLiveByLineageAndConcurrentCloseSafe(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://example.com/live/handover-delete"
	const initID types.LiveID = "handover-init-id"
	const realID types.LiveID = "handover-real-id"
	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, LiveId: realID}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	ctrl := gomock.NewController(t)
	initBase := livemock.NewMockLive(ctrl)
	initBase.EXPECT().GetLiveId().Return(initID).AnyTimes()
	initBase.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	initBase.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	realBase := livemock.NewMockLive(ctrl)
	realBase.EXPECT().GetLiveId().Return(realID).AnyTimes()
	realBase.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	realBase.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	initWrapped := live.NewWrappedLive(context.Background(), initBase, cache)
	handedOffWrapped := live.NewWrappedLiveFrom(context.Background(), realBase, cache, initWrapped)
	cache.Set(handedOffWrapped, &live.Info{Live: handedOffWrapped, HostName: "已交接"})

	var removedListeners sync.Map
	inst := &instance.Instance{
		Cache: cache,
		ListenerManager: &stubListenerManager{
			removeFn: func(id types.LiveID) error {
				removedListeners.Store(id, true)
				return nil
			},
		},
	}
	recorderMgr := &removalTrackingRecorderManager{active: map[types.LiveID]bool{realID: true}}
	inst.RecorderManager = recorderMgr
	inst.Lives.Set(realID, handedOffWrapped)
	ctx := ctxWithInstance(inst)
	inst.Ctx = ctx

	// 并发对同一个 handedOffWrapped 多次调用 Close，验证 sync.Once 幂等不 panic
	var wg sync.WaitGroup
	var removeErr atomic.Pointer[error]
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := removeLiveImpl(ctx, initWrapped); err != nil {
			removeErr.Store(&err)
		}
	}()
	go func() {
		defer wg.Done()
		handedOffWrapped.Close()
		initWrapped.Close()
	}()
	wg.Wait()

	if errPtr := removeErr.Load(); errPtr != nil {
		t.Fatalf("removeLiveImpl 返回意外错误: %v", *errPtr)
	}
	assert.False(t, inst.Lives.Has(realID), "交接后的 WrappedLive 应按血缘被删除")
	assert.False(t, cache.Has(handedOffWrapped), "交接后的 WrappedLive 缓存应被驱逐")
	_, removedInit := removedListeners.Load(initID)
	_, removedReal := removedListeners.Load(realID)
	assert.True(t, removedInit && removedReal, "应同时尝试清理新旧两个 LiveID 的 listener")
	assert.False(t, recorderMgr.HasRecorder(ctx, realID), "交接后的新 LiveID recorder 应被兜底回收")
	_, cfgErr := configs.GetCurrentConfig().GetLiveRoomByUrl(roomURL)
	assert.Error(t, cfgErr)
}

func TestGetSoopLiveAuthConfigDoesNotExposeSavedPassword(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.SoopLiveAuth.Username = "tester"
	cfg.SoopLiveAuth.Password = "secret"
	configs.SetCurrentConfig(cfg)

	recorder := httptest.NewRecorder()
	getSoopLiveAuthConfig(recorder, nil)

	assert.Equal(t, 200, recorder.Code)

	var resp commonResp
	err := json.Unmarshal(recorder.Body.Bytes(), &resp)
	assert.NoError(t, err)

	data, ok := resp.Data.(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, "tester", data["username"])
	assert.Equal(t, true, data["has_saved_credentials"])
	_, exists := data["password"]
	assert.False(t, exists)
}

func TestGetPlatformStatsReportsDisabledRateLimit(t *testing.T) {
	cfg := configs.NewConfig()
	cfg.Interval = 1
	cfg.PlatformConfigs[configs.PlatformKeyDouyin] = configs.PlatformConfig{
		Name:                 "抖音",
		MinAccessIntervalSec: 60,
	}
	cfg.LiveRooms = []configs.LiveRoom{{
		Url:         "https://live.douyin.com/123456",
		IsListening: true,
	}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() { configs.SetCurrentConfig(configs.NewConfig()) })

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/api/config/platforms", nil)
	request = request.WithContext(context.WithValue(request.Context(), instance.Key, &instance.Instance{}))
	getPlatformStats(recorder, request)

	assert.Equal(t, 200, recorder.Code)
	var response struct {
		PlatformRateLimitEnabled bool `json:"platform_rate_limit_enabled"`
		Platforms                []struct {
			PlatformKey    string `json:"platform_key"`
			WarningMessage string `json:"warning_message"`
		} `json:"platforms"`
	}
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.PlatformRateLimitEnabled)
	if assert.Len(t, response.Platforms, 1) {
		assert.Equal(t, configs.PlatformKeyDouyin, response.Platforms[0].PlatformKey)
		assert.Empty(t, response.Platforms[0].WarningMessage)
	}
}

// 全局 PATCH /api/config 与平台/房间覆盖走的是两套更新函数，新增 feature 开关必须两边都接入，
// 否则对应接口会"返回成功但静默忽略"。
func TestFfmpegReconnectConfigUpdates(t *testing.T) {
	feature := func(fields map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"feature": fields}
	}

	cfg := configs.NewConfig()
	require.False(t, cfg.Feature.FfmpegReconnect, "默认应为关闭")
	require.NoError(t, applyConfigUpdates(cfg, feature(map[string]interface{}{"ffmpeg_reconnect": true})))
	require.True(t, cfg.Feature.FfmpegReconnect, "全局更新应能开启")
	// 局部更新未携带该字段时不能改动已有取值
	require.NoError(t, applyConfigUpdates(cfg, feature(map[string]interface{}{"use_native_flv_parser": true})))
	require.True(t, cfg.Feature.FfmpegReconnect)
	require.NoError(t, applyConfigUpdates(cfg, feature(map[string]interface{}{"ffmpeg_reconnect": false})))
	require.False(t, cfg.Feature.FfmpegReconnect, "全局更新应能关闭")

	room := configs.LiveRoom{Url: "https://live.bilibili.com/1"}
	require.NoError(t, applyOverridableConfigUpdates(&room.OverridableConfig, feature(map[string]interface{}{"ffmpeg_reconnect": true})))
	require.NotNil(t, room.Feature)
	require.True(t, cfg.ResolveConfigForRoom(&room, "bilibili").Feature.FfmpegReconnect, "房间级覆盖应生效")
}
