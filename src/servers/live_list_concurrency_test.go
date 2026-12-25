package servers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/listeners"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

// 在查询监听状态的边界暂停列表请求，确定性验证其不会占住房间映射锁。
// 实际监听器与初始化交接仍由真实 Manager 和事件分发器执行。
type gatedListListenerManager struct {
	listeners.Manager
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *gatedListListenerManager) HasListener(ctx context.Context, id types.LiveID) bool {
	m.once.Do(func() { close(m.entered) })
	<-m.release
	return m.Manager.HasListener(ctx, id)
}

var liveListHandlers = []struct {
	path    string
	handler http.HandlerFunc
}{
	{"/api/lives", getAllLives},
	{"/osrp/v1/tasks", osrpGetTasks},
}

func decodeLiveList(t *testing.T, path string, response *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code)
	var rows []map[string]any
	if path == "/api/lives" {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &rows))
	} else {
		var envelope struct {
			Success bool `json:"success"`
			Data    struct {
				Tasks []map[string]any `json:"tasks"`
				Total int              `json:"total"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
		require.True(t, envelope.Success)
		assert.Equal(t, len(envelope.Data.Tasks), envelope.Data.Total)
		rows = envelope.Data.Tasks
	}
	require.NotNil(t, rows, "空列表也必须序列化为数组")
	return rows
}

func TestLiveListEmptyResponses(t *testing.T) {
	for _, endpoint := range liveListHandlers {
		t.Run(endpoint.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, endpoint.path, nil).
				WithContext(ctxWithInstance(&instance.Instance{}))
			endpoint.handler(response, request)
			assert.Empty(t, decodeLiveList(t, endpoint.path, response))
		})
	}
}

func newListTestLive(ctrl *gomock.Controller, id types.LiveID, rawURL, host string) live.Live {
	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLiveId().Return(id).AnyTimes()
	l.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	l.EXPECT().GetPlatformCNName().Return("哔哩哔哩").AnyTimes()
	l.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	l.EXPECT().GetLastStartTime().Return(time.Time{}).AnyTimes()
	l.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()
	l.EXPECT().GetInfo().DoAndReturn(func() (*live.Info, error) {
		return &live.Info{Live: l, HostName: host, RoomName: "测试直播间"}, nil
	}).AnyTimes()
	l.EXPECT().GetInfoWithInterval(gomock.Any()).DoAndReturn(func(ctx context.Context) (*live.Info, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}).AnyTimes()
	l.EXPECT().Close().AnyTimes()
	return l
}

func waitListOperation(t *testing.T, done <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s 超时，列表查询可能仍持有 LiveMap 锁", description)
	}
}

func TestLiveListDoesNotBlockInitializingHandover(t *testing.T) {
	for _, endpoint := range liveListHandlers {
		t.Run(endpoint.path, func(t *testing.T) {
			previousConfig := configs.GetCurrentConfig()
			t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })
			cfg := configs.NewConfig()
			cfg.Interval = 3600
			cfg.LiveRooms = []configs.LiveRoom{
				{Url: "https://live.bilibili.com/10001", LiveId: "old-a", IsListening: true},
				{Url: "https://live.bilibili.com/10002", LiveId: "old-b", IsListening: true, Pinned: true},
			}
			cfg.RefreshLiveRoomIndexCache()
			configs.SetCurrentConfig(cfg)

			ctrl := gomock.NewController(t)
			inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info](), RecorderManager: &stubRecorderManager{}}
			ctx, cancel := context.WithCancel(ctxWithInstance(inst))
			inst.Ctx = ctx
			ed := events.NewDispatcher(ctx)
			manager := listeners.NewManager(ctx)
			require.NoError(t, manager.Start(ctx))
			t.Cleanup(func() {
				cancel()
				manager.Close(ctx)
				for _, l := range inst.Lives.Snapshot() {
					l.Close()
				}
			})

			params := make([]live.InitializingFinishedParam, 0, len(cfg.LiveRooms))
			for i, room := range cfg.LiveRooms {
				oldLive := newListTestLive(ctrl, room.LiveId, room.Url, "初始化中")
				newID := types.LiveID([]string{"new-a", "new-b"}[i])
				original := newListTestLive(ctrl, newID, room.Url, "已初始化主播")
				inst.Lives.Set(room.LiveId, oldLive)
				inst.Cache.Set(oldLive, &live.Info{Live: oldLive, Initializing: true})
				require.NoError(t, manager.AddListener(ctx, oldLive))
				params = append(params, live.InitializingFinishedParam{
					InitializingLive: oldLive, Live: original,
					Info: &live.Info{Live: original, HostName: "已初始化主播", RoomName: "测试直播间"},
				})
			}

			gate := &gatedListListenerManager{Manager: manager, entered: make(chan struct{}), release: make(chan struct{})}
			inst.ListenerManager = gate
			release := sync.OnceFunc(func() { close(gate.release) })
			listDone := make(chan struct{})
			handoverDone := make(chan struct{})
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, endpoint.path, nil).WithContext(ctx)
			t.Cleanup(func() {
				// 即使旧实现触发超时，也先解除测试屏障，让请求和交接退出后再清理实例。
				release()
				waitListOperation(t, listDone, "清理列表请求")
				waitListOperation(t, handoverDone, "清理初始化交接")
			})
			go func() {
				defer close(listDone)
				endpoint.handler(response, request)
			}()
			// 交接只会在列表抵达状态查询后启动，不依赖 sleep 或随机调度。
			go func() {
				defer close(handoverDone)
				<-gate.entered
				var wg sync.WaitGroup
				for _, param := range params {
					wg.Add(1)
					go func(param live.InitializingFinishedParam) {
						defer wg.Done()
						ed.DispatchEventSync(events.NewEvent(listeners.RoomInitializingFinished, param))
					}(param)
				}
				wg.Wait()
			}()
			waitListOperation(t, handoverDone, "列表等待监听状态期间完成初始化交接")
			for _, id := range []types.LiveID{"new-a", "new-b"} {
				assert.True(t, inst.Lives.Has(id))
				assert.True(t, manager.HasListener(ctx, id))
			}
			assert.False(t, inst.Lives.Has("old-a"))
			assert.False(t, inst.Lives.Has("old-b"))

			statsResponse := httptest.NewRecorder()
			statsDone := make(chan struct{})
			go func() {
				defer close(statsDone)
				getPlatformStats(statsResponse, httptest.NewRequest(http.MethodGet, "/api/config/platforms", nil).WithContext(ctx))
			}()
			waitListOperation(t, statsDone, "列表等待期间查询平台统计")
			assert.Equal(t, http.StatusOK, statsResponse.Code)
			assert.Contains(t, statsResponse.Body.String(), "已初始化主播")

			release()
			waitListOperation(t, listDone, "列表响应")
			assert.Len(t, decodeLiveList(t, endpoint.path, response), 2)
			// 下一次请求必须看到交接后的房间和监听状态，保持响应格式与置顶排序。
			fresh := httptest.NewRecorder()
			endpoint.handler(fresh, request)
			rows := decodeLiveList(t, endpoint.path, fresh)
			require.Len(t, rows, 2)
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row["id"].(string))
				assert.Equal(t, "已初始化主播", row["host_name"])
				if endpoint.path == "/api/lives" {
					assert.Equal(t, true, row["listening"])
					assert.Equal(t, false, row["recording"])
				} else {
					assert.Equal(t, true, row["is_listening"])
					assert.Equal(t, false, row["is_recording"])
				}
			}
			if endpoint.path == "/api/lives" {
				assert.Equal(t, []string{"new-b", "new-a"}, ids)
			} else {
				assert.ElementsMatch(t, []string{"new-a", "new-b"}, ids)
			}
		})
	}
}
