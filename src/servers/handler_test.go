package servers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/openlist"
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

type handlerStubListenerManager struct {
	hasFn    func(types.LiveID) bool
	removeFn func(types.LiveID) error
}

func (m *handlerStubListenerManager) Start(context.Context) error                  { return nil }
func (m *handlerStubListenerManager) Close(context.Context)                        {}
func (m *handlerStubListenerManager) AddListener(context.Context, live.Live) error { return nil }
func (m *handlerStubListenerManager) GetListener(context.Context, types.LiveID) (listeners.Listener, error) {
	return nil, listeners.ErrListenerNotExist
}
func (m *handlerStubListenerManager) HasListener(_ context.Context, id types.LiveID) bool {
	if m.hasFn != nil {
		return m.hasFn(id)
	}
	return false
}
func (m *handlerStubListenerManager) RemoveListener(_ context.Context, id types.LiveID) error {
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
		ListenerManager: &handlerStubListenerManager{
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
		ListenerManager: &handlerStubListenerManager{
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
		ListenerManager: &handlerStubListenerManager{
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
		ListenerManager: &handlerStubListenerManager{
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

func waitForPinChangeSSE(t *testing.T, ch <-chan SSEMessage) SSEMessage {
	t.Helper()
	select {
	case msg := <-ch:
		return msg
	case <-time.After(time.Second):
		t.Fatal("等待 pin_change SSE 广播超时")
		return SSEMessage{}
	}
}

func TestUpdateRoomConfigByIDUpdatesPinnedState(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	cfg := configs.NewConfig()
	cfg.File = ""
	cfg.LiveRooms = []configs.LiveRoom{{
		Url:    "https://example.com/room",
		LiveId: types.LiveID("test-room"),
	}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)

	sseCh := make(chan SSEMessage, 4)
	GetSSEHub().AddClient(sseCh)
	t.Cleanup(func() { GetSSEHub().RemoveClient(sseCh) })

	request := httptest.NewRequest(
		"PATCH",
		"/api/config/rooms/id/test-room",
		bytes.NewBufferString(`{"pinned":true}`),
	)
	inst := &instance.Instance{Ctx: context.Background()}
	request = request.WithContext(context.WithValue(request.Context(), instance.Key, inst))
	request = mux.SetURLVars(request, map[string]string{"id": "test-room"})
	recorder := httptest.NewRecorder()

	updateRoomConfigById(recorder, request)

	assert.Equal(t, 200, recorder.Code)
	room, err := configs.GetCurrentConfig().GetLiveRoomByUrl("https://example.com/room")
	assert.NoError(t, err)
	assert.True(t, room.Pinned)

	msg := waitForPinChangeSSE(t, sseCh)
	assert.Equal(t, SSEEventListChange, msg.Type)
	assert.Equal(t, "test-room", msg.RoomID)
	payload, ok := msg.Data.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "pin_change", payload["change_type"])
	inner, ok := payload["data"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "test-room", inner["live_id"])
	assert.Equal(t, true, inner["pinned"])
}

func TestUpdateRoomConfigByIDSupportsCustomLiveIDWithoutConfigLiveID(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://www.douyu.com/123456"
	const customLiveID types.LiveID = "custom-douyu-live-id"

	cfg := configs.NewConfig()
	cfg.File = ""
	// 模拟新建/初始化交接期间配置中尚未回填 CustomLiveId 的场景
	cfg.LiveRooms = []configs.LiveRoom{{
		Url: roomURL,
	}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)

	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(customLiveID).AnyTimes()
	liveObj.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	liveObj.EXPECT().UpdateLiveOptionsbyConfig(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	inst := &instance.Instance{Ctx: context.Background()}
	inst.Lives.Set(customLiveID, liveObj)

	sseCh := make(chan SSEMessage, 4)
	GetSSEHub().AddClient(sseCh)
	t.Cleanup(func() { GetSSEHub().RemoveClient(sseCh) })

	request := httptest.NewRequest(
		"PATCH",
		"/api/config/rooms/id/"+string(customLiveID),
		bytes.NewBufferString(`{"pinned":true}`),
	)
	request = request.WithContext(context.WithValue(request.Context(), instance.Key, inst))
	request = mux.SetURLVars(request, map[string]string{"id": string(customLiveID)})
	recorder := httptest.NewRecorder()

	updateRoomConfigById(recorder, request)

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	room, err := configs.GetCurrentConfig().GetLiveRoomByUrl(roomURL)
	require.NoError(t, err)
	assert.True(t, room.Pinned)

	msg := waitForPinChangeSSE(t, sseCh)
	assert.Equal(t, SSEEventListChange, msg.Type)
	assert.Equal(t, string(customLiveID), msg.RoomID)
	payload, ok := msg.Data.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "pin_change", payload["change_type"])
	inner, ok := payload["data"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, string(customLiveID), inner["live_id"])
	assert.Equal(t, true, inner["pinned"])
}

func TestUpdateRoomConfigByURLUpdatesPinnedAndBroadcastsSSE(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://www.douyu.com/999999"
	const customLiveID types.LiveID = "custom-url-room-id"

	cfg := configs.NewConfig()
	cfg.File = ""
	cfg.LiveRooms = []configs.LiveRoom{{
		Url: roomURL,
	}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)

	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(customLiveID).AnyTimes()
	liveObj.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	liveObj.EXPECT().UpdateLiveOptionsbyConfig(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	inst := &instance.Instance{Ctx: context.Background()}
	inst.Lives.Set(customLiveID, liveObj)

	sseCh := make(chan SSEMessage, 4)
	GetSSEHub().AddClient(sseCh)
	t.Cleanup(func() { GetSSEHub().RemoveClient(sseCh) })

	for _, pinned := range []bool{true, false} {
		body := `{"pinned":false}`
		if pinned {
			body = `{"pinned":true}`
		}
		request := httptest.NewRequest(
			"PATCH",
			"/api/config/rooms/"+url.QueryEscape(roomURL),
			bytes.NewBufferString(body),
		)
		request = request.WithContext(context.WithValue(request.Context(), instance.Key, inst))
		request = mux.SetURLVars(request, map[string]string{"url": url.QueryEscape(roomURL)})
		recorder := httptest.NewRecorder()

		updateRoomConfig(recorder, request)

		require.Equal(t, 200, recorder.Code, recorder.Body.String())
		room, err := configs.GetCurrentConfig().GetLiveRoomByUrl(roomURL)
		require.NoError(t, err)
		assert.Equal(t, pinned, room.Pinned)

		msg := waitForPinChangeSSE(t, sseCh)
		assert.Equal(t, SSEEventListChange, msg.Type)
		assert.Equal(t, string(customLiveID), msg.RoomID)
		payload, ok := msg.Data.(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "pin_change", payload["change_type"])
		inner, ok := payload["data"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, string(customLiveID), inner["live_id"])
		assert.Equal(t, pinned, inner["pinned"])
	}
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

func TestPreviewOutputTmplReportsPathTooLong(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	previousValidator := validatePreviewOutputFilePath
	configs.SetCurrentConfig(configs.NewConfig())
	validatePreviewOutputFilePath = func(string) error {
		return errors.New("输出文件完整路径过长")
	}
	t.Cleanup(func() {
		configs.SetCurrentConfig(previousConfig)
		validatePreviewOutputFilePath = previousValidator
	})

	body := bytes.NewBufferString(`{"template":"recording.flv","out_put_path":"."}`)
	request := httptest.NewRequest("POST", "/api/config/preview-template", body)
	recorder := httptest.NewRecorder()

	previewOutputTmpl(recorder, request)

	assert.Equal(t, 200, recorder.Code)
	var response struct {
		Success     bool   `json:"success"`
		Error       string `json:"error"`
		ErrorType   string `json:"error_type"`
		PreviewPath string `json:"preview_path"`
	}
	assert.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.Success)
	assert.Equal(t, "输出文件完整路径过长", response.Error)
	assert.Equal(t, "path_too_long", response.ErrorType)
	assert.NotEmpty(t, response.PreviewPath)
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

func TestOpenListHandlersSkipMismatchedManager(t *testing.T) {
	previous, previousManager := configs.GetCurrentConfig(), openlist.GetGlobalManager()
	t.Cleanup(func() {
		configs.SetCurrentConfig(previous)
		openlist.SetGlobalManager(previousManager)
	})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("切换地址后仍请求旧实例")
	}))
	defer server.Close()
	mgr := openlist.NewRemoteManager(server.URL)
	require.NoError(t, mgr.Start(t.Context()))
	defer mgr.Stop()
	openlist.SetGlobalManager(mgr)
	cfg := configs.NewConfig()
	cfg.OnRecordFinished.CloudUpload.Enable = true
	cfg.OpenList.URL = "https://second.example.com"
	cfg.OpenList.Token = "new"
	configs.SetCurrentConfig(cfg)

	status := httptest.NewRecorder()
	getOpenListStatus(status, httptest.NewRequest(http.MethodGet, "/api/openlist/status", nil))
	assert.Contains(t, status.Body.String(), `"openlist_running":false`)
	health := httptest.NewRecorder()
	checkOpenListStorageHealth(health, httptest.NewRequest(http.MethodGet, "/api/openlist/check-storage?name=test", nil))
	assert.Contains(t, health.Body.String(), `"healthy":false`)
}

func TestOpenListConfigUpdates(t *testing.T) {
	const first = "https://first.example.com"
	const second = "https://second.example.com"
	for _, tc := range []struct {
		name    string
		url     string
		patch   map[string]any
		wantURL string
		token   string
	}{
		{"内置切换到外部", "", map[string]any{"url": first}, first, ""},
		{"外部切换到内置", first, map[string]any{"url": "  "}, "", ""},
		{"切换外部地址", first, map[string]any{"url": second}, second, ""},
		{"同时设置新令牌", first, map[string]any{"url": second, "token": "new"}, second, "new"},
		{"仅调整格式", first, map[string]any{"url": "  HTTPS://first.example.com/// "}, first, "old"},
		{"外部忽略内置端口", first, map[string]any{"port": float64(1234)}, first, "old"},
		{"内置默认端口", "", map[string]any{"port": float64(0)}, "", "old"},
		{"更换内置数据目录", "", map[string]any{"data_path": "other"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configs.NewConfig()
			cfg.OpenList.URL = tc.url
			cfg.OpenList.Token = "old"
			require.NoError(t, applyConfigUpdates(cfg, map[string]any{"openlist": tc.patch}))
			assert.Equal(t, tc.wantURL, cfg.OpenList.URL)
			assert.Equal(t, tc.token, cfg.OpenList.Token)
		})
	}
	err := applyConfigUpdates(configs.NewConfig(), map[string]any{"openlist": map[string]any{"url": "http://:5244"}})
	assert.ErrorIs(t, err, errInvalidConfigParam)
}

func TestOpenListRawConfigToken(t *testing.T) {
	const first = "https://first.example.com"
	const second = "https://second.example.com"
	for _, tc := range []struct {
		name, latestURL, docURL, docToken, want string
	}{
		{"沿用同一实例刷新的令牌", first, first, "old", "refreshed"},
		{"并发切换后禁止继承其他实例令牌", second, first, "old", ""},
		{"文档切换地址", first, second, "old", ""},
		{"文档切换到内置", first, "", "old", ""},
		{"文档指定新令牌", first, second, "new", "new"},
		{"文档主动清空令牌", first, first, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := configs.NewConfig()
			snapshot.OpenList.URL = first
			snapshot.OpenList.Token = "old"
			latest := configs.CloneConfigShallow(snapshot)
			latest.OpenList.URL = tc.latestURL
			latest.OpenList.Token = "refreshed"
			doc := configs.CloneConfigShallow(snapshot)
			doc.OpenList.URL = tc.docURL
			doc.OpenList.Token = tc.docToken
			applyRawConfigDoc(latest, snapshot, doc, false, false, false)
			assert.Equal(t, tc.want, latest.OpenList.Token)
			assert.Equal(t, tc.docToken, doc.OpenList.Token)
		})
	}
}

func TestGotifyConfigUpdatesValidation(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	cfg := configs.NewConfig()
	cfg.File = filepath.Join(t.TempDir(), "config.yml")
	configs.SetCurrentConfig(cfg)
	require.NoError(t, cfg.Marshal())

	sendPatch := func(payload map[string]interface{}) *httptest.ResponseRecorder {
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/config", bytes.NewReader(body))
		updateConfig(rec, req)
		return rec
	}

	// 1. 越界优先级应返回 400 且不修改原配置
	rec := sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"priority": 11,
			},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, 5, configs.GetCurrentConfig().Notify.Gotify.Priority)

	// 2. 非整数优先级应返回 400
	rec = sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"priority": 3.5,
			},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 3. 启用时非法 URL 应返回 400
	rec = sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"enable":    true,
				"serverURL": "ftp://gotify.example.com",
				"token":     "app-token",
				"priority":  6,
			},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.False(t, configs.GetCurrentConfig().Notify.Gotify.Enable)

	// 4. 启用时缺少 Token 应返回 400
	rec = sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"enable":    true,
				"serverURL": "https://gotify.example.com",
				"token":     "   ",
				"priority":  6,
			},
		},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// 5. 合法配置应保存成功（自动去除首尾空白）
	rec = sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"enable":    true,
				"serverURL": " https://gotify.example.com/ ",
				"token":     " secret-token ",
				"priority":  8,
			},
		},
	})
	assert.Equal(t, http.StatusOK, rec.Code)
	updated := configs.GetCurrentConfig().Notify.Gotify
	assert.True(t, updated.Enable)
	assert.Equal(t, "https://gotify.example.com/", updated.ServerURL)
	assert.Equal(t, "secret-token", updated.Token)
	assert.Equal(t, 8, updated.Priority)

	// 6. 关闭时清空地址与 Token 应允许保存
	rec = sendPatch(map[string]interface{}{
		"notify": map[string]interface{}{
			"gotify": map[string]interface{}{
				"enable":    false,
				"serverURL": "",
				"token":     "",
			},
		},
	})
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, configs.GetCurrentConfig().Notify.Gotify.Enable)
}

func TestGetLiveRefreshDouyinStreams(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })
	const roomURL = "https://live.douyin.com/123"
	const id types.LiveID = "douyin-test"
	cfg := configs.NewConfig()
	cfg.File = ""
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, NotifyOnly: true}}
	configs.SetCurrentConfig(cfg)
	ctrl := gomock.NewController(t)
	room := livemock.NewMockLive(ctrl)
	room.EXPECT().GetLiveId().Return(id).AnyTimes()
	room.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
	room.EXPECT().GetPlatformCNName().Return("抖音").AnyTimes()
	room.EXPECT().GetLastStartTime().Return(time.Time{}).AnyTimes()
	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info](),
		ListenerManager: &handlerStubListenerManager{hasFn: func(types.LiveID) bool { return true }},
		RecorderManager: &removalTrackingRecorderManager{}}
	inst.Ctx = ctxWithInstance(inst)
	inst.Lives.Set(id, room)
	inst.Cache.Set(room, &live.Info{Live: room, Status: true})
	getDetail := func(query string) string {
		req := httptest.NewRequest(http.MethodGet, "/api/lives/douyin-test"+query, nil).WithContext(inst.Ctx)
		req = mux.SetURLVars(req, map[string]string{"id": string(id)})
		w := httptest.NewRecorder()
		getLive(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	require.NotContains(t, getDetail(""), "available_streams")
	room.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:     &url.URL{Scheme: "https", Host: "cdn", RawQuery: "sig=secret"},
		Quality: "real_origin", Format: "flv", HeadersForDownloader: map[string]string{"Cookie": "secret"},
		AttributesForStreamSelect: map[string]string{"画质": "real_origin", "format_name": "flv"},
	}}, nil)
	body := getDetail("?refresh_streams=1")
	assert.Contains(t, body, "real_origin")
	assert.Contains(t, body, "available_stream_attributes")
	assert.NotContains(t, body, "secret")
}

func setupRecordingFiles(t *testing.T, names ...string) func(string) string {
	t.Helper()
	prev := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(prev) })
	cfg := configs.NewConfig()
	cfg.OutPutPath = t.TempDir()
	configs.SetCurrentConfig(cfg)
	file := func(name string) string { return filepath.Join(cfg.OutPutPath, name) }
	for _, name := range names {
		require.NoError(t, os.WriteFile(file(name), []byte(name), 0o600))
	}
	return file
}

func listedSubtitles(t *testing.T) map[string]string {
	t.Helper()
	list := httptest.NewRecorder()
	getFileInfo(list, httptest.NewRequest(http.MethodGet, "/", nil))
	var response struct {
		Files []struct {
			Name         string `json:"name"`
			SubtitleFile string `json:"subtitle_file"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &response))
	files := make(map[string]string)
	for _, f := range response.Files {
		files[f.Name] = f.SubtitleFile
	}
	require.Len(t, files, len(response.Files))
	return files
}

func TestGetFileInfoSubtitleCase(t *testing.T) {
	file := setupRecordingFiles(t, "CLIP.01.flv", "clip.01.Ass", "clip.02.ass")

	// 目录忽略大小写时应关联字幕，并返回磁盘上原始的文件名。
	_, err := os.Stat(file("clip.01.flv"))
	if err == nil {
		require.Equal(t, map[string]string{"CLIP.01.flv": "clip.01.Ass"}, listedSubtitles(t))
		return
	}
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, map[string]string{"CLIP.01.flv": ""}, listedSubtitles(t))

	// 两份仅大小写不同的录制可以并存，各自只能匹配自己的字幕。
	for _, name := range []string{"clip.01.flv", "CLIP.01.ass"} {
		require.NoError(t, os.WriteFile(file(name), []byte(name), 0o600))
	}
	require.Equal(t, map[string]string{
		"CLIP.01.flv": "CLIP.01.ass",
		"clip.01.flv": "clip.01.Ass",
	}, listedSubtitles(t))
}

func TestNumberedRecordingSubtitle(t *testing.T) {
	file := setupRecordingFiles(t, "clip.01", "clip.01.ass", "clip.ass")

	// 列表隐藏独立字幕文件，同时存在 clip.ass 时也必须匹配完整编号。
	require.Equal(t, map[string]string{"clip.01": "clip.01.ass"}, listedSubtitles(t))

	// 文件列表重命名时沿用原文件最后一段，字幕必须与最终路径匹配。
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"new_name":"new"}`))
	renameFile(httptest.NewRecorder(), mux.SetURLVars(req, map[string]string{"path": "clip.01"}))
	require.FileExists(t, file("new.01"))
	require.FileExists(t, file("new.01.ass"))
	require.NoFileExists(t, file("clip.01.ass"))
	require.FileExists(t, file("clip.ass"))

	req = httptest.NewRequest(http.MethodDelete, "/", nil)
	deleteFile(httptest.NewRecorder(), mux.SetURLVars(req, map[string]string{"path": "new.01"}))
	require.NoFileExists(t, file("new.01"))
	require.NoFileExists(t, file("new.01.ass"))
	require.FileExists(t, file("clip.ass"))
}
