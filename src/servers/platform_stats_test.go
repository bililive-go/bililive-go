package servers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	_ "github.com/bililive-go/bililive-go/src/live/bilibili"
	"github.com/bililive-go/bililive-go/src/live/system"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/bililive-go/bililive-go/src/recorders"
	"github.com/bililive-go/bililive-go/src/types"
)

type stubListenerManager struct {
	listening map[types.LiveID]bool
}

func (m *stubListenerManager) Start(context.Context) error                        { return nil }
func (m *stubListenerManager) Close(context.Context)                              {}
func (m *stubListenerManager) AddListener(context.Context, live.Live) error       { return nil }
func (m *stubListenerManager) RemoveListener(context.Context, types.LiveID) error { return nil }
func (m *stubListenerManager) GetListener(context.Context, types.LiveID) (listeners.Listener, error) {
	return nil, listeners.ErrListenerNotExist
}
func (m *stubListenerManager) HasListener(_ context.Context, id types.LiveID) bool {
	return m.listening[id]
}

type stubRecorder struct {
	recorders.Recorder
	recording bool
}

func (r *stubRecorder) IsRecording() bool {
	return r.recording
}

type stubRecorderManager struct {
	recordersMap map[types.LiveID]recorders.Recorder
}

func (m *stubRecorderManager) Start(context.Context) error                        { return nil }
func (m *stubRecorderManager) Close(context.Context)                              {}
func (m *stubRecorderManager) AddRecorder(context.Context, live.Live) error       { return nil }
func (m *stubRecorderManager) RemoveRecorder(context.Context, types.LiveID) error { return nil }
func (m *stubRecorderManager) RestartRecorder(context.Context, live.Live) error   { return nil }
func (m *stubRecorderManager) GetRecorder(_ context.Context, id types.LiveID) (recorders.Recorder, error) {
	if rec, ok := m.recordersMap[id]; ok {
		return rec, nil
	}
	return nil, recorders.ErrRecorderNotExist
}
func (m *stubRecorderManager) HasRecorder(_ context.Context, id types.LiveID) bool {
	_, ok := m.recordersMap[id]
	return ok
}
func (m *stubRecorderManager) GetAllParserPIDs() []int { return nil }
func (m *stubRecorderManager) GetRecorderStatus(context.Context, types.LiveID) (map[string]interface{}, error) {
	return nil, recorders.ErrRecorderNotExist
}
func (m *stubRecorderManager) GetActiveRecordingsCount() int { return len(m.recordersMap) }
func (m *stubRecorderManager) WaitForNotifications()         {}

func newTestInitializingWrappedLive(t *testing.T, inst *instance.Instance, rawURL, cachedHost, cachedRoom string) live.Live {
	t.Helper()
	room := configs.LiveRoom{Url: rawURL}
	wrapped, err := live.NewInitializing(inst.Ctx, &room, inst.Cache, nil)
	require.NoError(t, err)
	t.Cleanup(wrapped.Close)

	if cachedHost != "" || cachedRoom != "" {
		initLive, ok := wrapped.(*live.WrappedLive).Live.(*system.InitializingLive)
		require.True(t, ok, "底层对象应为 *system.InitializingLive")
		initLive.SetCachedInfo(cachedHost, cachedRoom)
	}
	return wrapped
}

func TestParseInfoDoesNotMutateSharedCacheAndRaceSafe(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	const roomURL = "https://live.bilibili.com/10001"
	cfg := configs.NewConfig()
	cfg.LiveRooms = []configs.LiveRoom{{
		Url:        roomURL,
		NotifyOnly: true,
	}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)

	inst := &instance.Instance{
		Ctx:   context.Background(),
		Cache: simplecache.New[live.Live, *live.Info](),
	}
	wrapped := newTestInitializingWrappedLive(t, inst, roomURL, "", "")
	liveID := wrapped.GetLiveId()

	// 放入共享缓存对象：非初始化状态且名称为空、派生字段均为 false
	sharedCached := &live.Info{
		Live:               wrapped,
		HostName:           "",
		RoomName:           "",
		Status:             true,
		Listening:          false,
		Recording:          false,
		RecordingPreparing: false,
		Initializing:       false,
		NotifyOnly:         false,
	}
	inst.Cache.Set(wrapped, sharedCached)

	inst.ListenerManager = &stubListenerManager{
		listening: map[types.LiveID]bool{liveID: true},
	}
	inst.RecorderManager = &stubRecorderManager{
		recordersMap: map[types.LiveID]recorders.Recorder{
			liveID: &stubRecorder{recording: true},
		},
	}
	ctx := ctxWithInstance(inst)

	const workers = 16
	var wg sync.WaitGroup
	results := make([]*live.Info, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = parseInfo(ctx, wrapped)
		}(i)
	}
	wg.Wait()

	for i, got := range results {
		require.NotNil(t, got, "worker %d 返回为空", i)
		assert.NotSame(t, sharedCached, got, "parseInfo 必须返回副本而非共享缓存指针")
		assert.Equal(t, "获取失败", got.HostName)
		assert.Equal(t, roomURL, got.RoomName)
		assert.True(t, got.Status)
		assert.True(t, got.Listening)
		assert.True(t, got.Recording)
		assert.False(t, got.RecordingPreparing)
		assert.True(t, got.NotifyOnly)
	}

	// 验证共享缓存中的原始对象完全未被原地修改
	assert.Equal(t, "", sharedCached.HostName)
	assert.Equal(t, "", sharedCached.RoomName)
	assert.False(t, sharedCached.Listening)
	assert.False(t, sharedCached.Recording)
	assert.False(t, sharedCached.RecordingPreparing)
	assert.False(t, sharedCached.NotifyOnly)
}

func TestBuildBaseLiveInfoDistinguishesInitializingAndFailure(t *testing.T) {
	t.Run("缓存未命中且无历史缓存返回初始化中", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20001"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "", "")

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.True(t, info.Initializing)
		assert.Equal(t, "初始化中...", info.HostName)
		assert.Equal(t, rawURL, info.RoomName)
		assert.False(t, info.Status)
	})

	t.Run("缓存未命中但有数据库历史缓存优先显示历史名", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20002"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "历史主播A", "历史标题A")

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.True(t, info.Initializing)
		assert.Equal(t, "历史主播A", info.HostName)
		assert.Equal(t, "历史标题A", info.RoomName)
		assert.False(t, info.Status)
	})

	t.Run("缓存命中且Initializing为true且无历史名时不误判为获取失败", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20003"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "", "")
		cached := &live.Info{
			Live:         wrapped,
			HostName:     "",
			RoomName:     rawURL,
			Status:       false,
			Initializing: true,
			LastError:    "temporary network error",
		}
		inst.Cache.Set(wrapped, cached)

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.NotSame(t, cached, info)
		assert.True(t, info.Initializing)
		assert.Equal(t, "初始化中...", info.HostName)
		assert.Equal(t, rawURL, info.RoomName)
		assert.Equal(t, "", cached.HostName, "不应修改缓存中的原对象")
	})

	t.Run("缓存命中且Initializing为true且名称为空或仅为URL时回填数据库历史名", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20004"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "历史主播B", "历史标题B")
		cached := &live.Info{
			Live:         wrapped,
			HostName:     "",
			RoomName:     rawURL,
			Status:       false,
			Initializing: true,
		}
		inst.Cache.Set(wrapped, cached)

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.Equal(t, "历史主播B", info.HostName)
		assert.Equal(t, "历史标题B", info.RoomName)
		assert.Equal(t, "", cached.HostName)
		assert.Equal(t, rawURL, cached.RoomName)
	})

	t.Run("缓存命中且Initializing为false且HostName为空时显示获取失败", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20005"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "", "")
		cached := &live.Info{
			Live:         wrapped,
			HostName:     "",
			RoomName:     "",
			Status:       false,
			Initializing: false,
		}
		inst.Cache.Set(wrapped, cached)

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.False(t, info.Initializing)
		assert.Equal(t, "获取失败", info.HostName)
		assert.Equal(t, rawURL, info.RoomName)
		assert.Equal(t, "", cached.HostName)
		assert.Equal(t, "", cached.RoomName)
	})

	t.Run("缓存命中正常信息原样返回副本", func(t *testing.T) {
		const rawURL = "https://live.bilibili.com/20006"
		inst := &instance.Instance{
			Ctx:   context.Background(),
			Cache: simplecache.New[live.Live, *live.Info](),
		}
		wrapped := newTestInitializingWrappedLive(t, inst, rawURL, "", "")
		cached := &live.Info{
			Live:         wrapped,
			HostName:     "正常主播",
			RoomName:     "正常房间名",
			Status:       true,
			Initializing: false,
		}
		inst.Cache.Set(wrapped, cached)

		info := buildBaseLiveInfo(inst, wrapped)
		require.NotNil(t, info)
		assert.NotSame(t, cached, info)
		assert.Equal(t, "正常主播", info.HostName)
		assert.Equal(t, "正常房间名", info.RoomName)
		assert.True(t, info.Status)
	})
}

func TestGetPlatformStatsRoomInfoAndFallbackLiveID(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	// 注意：此处故意不设置 ListenerManager 和 RecorderManager，验证 getPlatformStats 走轻量只读路径不会依赖它们
	inst := &instance.Instance{
		Ctx:   context.Background(),
		Cache: simplecache.New[live.Live, *live.Info](),
	}

	const (
		urlCachedReady   = "https://live.bilibili.com/30001"
		urlMissWithDB    = "https://live.bilibili.com/30002"
		urlMissWithoutDB = "https://live.bilibili.com/30003"
		urlInitCachedErr = "https://live.bilibili.com/30004"
		urlFallbackID    = "https://live.bilibili.com/30005"
	)

	liveReady := newTestInitializingWrappedLive(t, inst, urlCachedReady, "", "")
	inst.Lives.Set(liveReady.GetLiveId(), liveReady)
	inst.Cache.Set(liveReady, &live.Info{
		Live:         liveReady,
		HostName:     "已就绪主播",
		RoomName:     "开播中标题",
		Status:       true,
		Initializing: false,
	})

	liveMissWithDB := newTestInitializingWrappedLive(t, inst, urlMissWithDB, "数据库缓存主播", "数据库缓存标题")
	inst.Lives.Set(liveMissWithDB.GetLiveId(), liveMissWithDB)

	liveMissWithoutDB := newTestInitializingWrappedLive(t, inst, urlMissWithoutDB, "", "")
	inst.Lives.Set(liveMissWithoutDB.GetLiveId(), liveMissWithoutDB)

	liveInitCachedErr := newTestInitializingWrappedLive(t, inst, urlInitCachedErr, "", "")
	inst.Lives.Set(liveInitCachedErr.GetLiveId(), liveInitCachedErr)
	inst.Cache.Set(liveInitCachedErr, &live.Info{
		Live:         liveInitCachedErr,
		HostName:     "",
		RoomName:     urlInitCachedErr,
		Status:       false,
		Initializing: true,
		LastError:    "upstream timeout",
	})

	// 场景：config 中 room.LiveId 为空，需要依赖 fallback 计算的 MD5 LiveId 去 inst.Lives 查表
	liveFallback := newTestInitializingWrappedLive(t, inst, urlFallbackID, "", "")
	parsedFallbackURL, err := url.Parse(urlFallbackID)
	require.NoError(t, err)
	expectedFallbackID := types.LiveID(utils.GetMd5String([]byte(parsedFallbackURL.Host + parsedFallbackURL.Path)))
	require.Equal(t, expectedFallbackID, liveFallback.GetLiveId())
	inst.Lives.Set(expectedFallbackID, liveFallback)
	inst.Cache.Set(liveFallback, &live.Info{
		Live:         liveFallback,
		HostName:     "兜底ID主播",
		RoomName:     "兜底ID标题",
		Status:       true,
		Initializing: false,
	})

	cfg := configs.NewConfig()
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: urlCachedReady, LiveId: liveReady.GetLiveId(), IsListening: true},
		{Url: urlMissWithDB, LiveId: liveMissWithDB.GetLiveId(), IsListening: true},
		{Url: urlMissWithoutDB, LiveId: liveMissWithoutDB.GetLiveId(), IsListening: true},
		{Url: urlInitCachedErr, LiveId: liveInitCachedErr.GetLiveId(), IsListening: true},
		{Url: urlFallbackID, LiveId: "", IsListening: true}, // 刻意留空验证 fallback 查表
	}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/config/platforms", nil).WithContext(ctxWithInstance(inst))
	getPlatformStats(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)

	var resp struct {
		Platforms []struct {
			PlatformKey string `json:"platform_key"`
			Rooms       []struct {
				URL      string `json:"url"`
				LiveID   string `json:"live_id"`
				HostName string `json:"host_name"`
				RoomName string `json:"room_name"`
				Status   bool   `json:"status"`
			} `json:"rooms"`
		} `json:"platforms"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))

	roomByURL := make(map[string]struct {
		LiveID   string
		HostName string
		RoomName string
		Status   bool
	})
	for _, p := range resp.Platforms {
		if p.PlatformKey != "bilibili" {
			continue
		}
		for _, r := range p.Rooms {
			roomByURL[r.URL] = struct {
				LiveID   string
				HostName string
				RoomName string
				Status   bool
			}{
				LiveID:   r.LiveID,
				HostName: r.HostName,
				RoomName: r.RoomName,
				Status:   r.Status,
			}
		}
	}

	require.Len(t, roomByURL, 5)

	assert.Equal(t, "已就绪主播", roomByURL[urlCachedReady].HostName)
	assert.Equal(t, "开播中标题", roomByURL[urlCachedReady].RoomName)
	assert.True(t, roomByURL[urlCachedReady].Status)

	assert.Equal(t, "数据库缓存主播", roomByURL[urlMissWithDB].HostName)
	assert.Equal(t, "数据库缓存标题", roomByURL[urlMissWithDB].RoomName)
	assert.False(t, roomByURL[urlMissWithDB].Status)

	assert.Equal(t, "初始化中...", roomByURL[urlMissWithoutDB].HostName)
	assert.Equal(t, urlMissWithoutDB, roomByURL[urlMissWithoutDB].RoomName)
	assert.False(t, roomByURL[urlMissWithoutDB].Status)

	assert.Equal(t, "初始化中...", roomByURL[urlInitCachedErr].HostName)
	assert.Equal(t, urlInitCachedErr, roomByURL[urlInitCachedErr].RoomName)
	assert.False(t, roomByURL[urlInitCachedErr].Status)

	assert.Equal(t, string(expectedFallbackID), roomByURL[urlFallbackID].LiveID)
	assert.Equal(t, "兜底ID主播", roomByURL[urlFallbackID].HostName)
	assert.Equal(t, "兜底ID标题", roomByURL[urlFallbackID].RoomName)
	assert.True(t, roomByURL[urlFallbackID].Status)
}

func TestGetPlatformStatsStreamPreferenceOverrides(t *testing.T) {
	previous := configs.GetCurrentConfig()
	t.Cleanup(func() { configs.SetCurrentConfig(previous) })

	globalQuality, platformQuality := "1080p", "origin"
	platformPref := &configs.StreamPreference{Quality: &platformQuality}
	roomPref := &configs.StreamPreference{Attributes: &map[string]string{"格式": "flv"}}
	cfg := configs.NewConfig()
	cfg.StreamPreference.Quality = &globalQuality
	cfg.PlatformConfigs = map[string]configs.PlatformConfig{
		"bilibili": {OverridableConfig: configs.OverridableConfig{StreamPreference: platformPref}},
	}
	cfg.LiveRooms = []configs.LiveRoom{
		{Url: "https://live.bilibili.com/1", OverridableConfig: configs.OverridableConfig{StreamPreference: roomPref}},
		{Url: "https://live.bilibili.com/2"},
	}
	configs.SetCurrentConfig(cfg)

	req := httptest.NewRequest(http.MethodGet, "/api/config/platforms", nil).WithContext(ctxWithInstance(&instance.Instance{}))
	rec := httptest.NewRecorder()
	getPlatformStats(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Platforms []struct {
			StreamPreference *configs.StreamPreference `json:"stream_preference"`
			Rooms            []configs.LiveRoom        `json:"rooms"`
		} `json:"platforms"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Platforms, 1)
	platform := resp.Platforms[0]
	require.Equal(t, platformPref, platform.StreamPreference)
	require.Len(t, platform.Rooms, 2)
	require.Equal(t, roomPref, platform.Rooms[0].StreamPreference, "不能把继承的清晰度回填为房间覆盖")
	require.Nil(t, platform.Rooms[1].StreamPreference)
}
