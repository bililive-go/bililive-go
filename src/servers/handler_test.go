package servers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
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
