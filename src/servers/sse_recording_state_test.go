package servers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/recorders"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestRegisterSSEEventListeners_ForwardsRecorderRecordingStateChanged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ed := events.NewDispatcher(ctx)
	inst := &instance.Instance{
		Ctx:             ctx,
		EventDispatcher: ed,
	}
	RegisterSSEEventListeners(inst)

	hub := GetSSEHub()
	clientCh := make(chan SSEMessage, 8)
	hub.AddClient(clientCh)
	defer hub.RemoveClient(clientCh)

	ctrl := gomock.NewController(t)
	room := livemock.NewMockLive(ctrl)
	room.EXPECT().GetLiveId().Return(types.LiveID("douyin-987654")).AnyTimes()

	ed.DispatchEventSync(events.NewEvent(recorders.RecorderRecordingStateChanged, room))

	select {
	case msg := <-clientCh:
		require.Equal(t, SSEEventLiveUpdate, msg.Type)
		require.Equal(t, "douyin-987654", msg.RoomID)
		payload, ok := msg.Data.(map[string]interface{})
		require.True(t, ok)
		require.Equal(t, string(recorders.RecorderRecordingStateChanged), payload["event_type"])
	case <-time.After(1 * time.Second):
		t.Fatal("未收到 RecorderRecordingStateChanged 对应的 SSE live_update 事件")
	}
}

func TestParseLiveAction_ForceRefreshErrorStatusAndMessage(t *testing.T) {
	roomURL := "https://live.douyin.com/555666"

	origCfg := configs.GetCurrentConfig()
	cfg := configs.NewConfig()
	cfg.LiveRooms = []configs.LiveRoom{{Url: roomURL, IsListening: true}}
	cfg.RefreshLiveRoomIndexCache()
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() { configs.SetCurrentConfig(origCfg) })

	t.Run("平台工具未就绪时返回 503 与可读提示", func(t *testing.T) {
		toolsErr := fmt.Errorf("%w: bililive-tools 尚未就绪（正在下载或启动中）", live.ErrPlatformToolsNotReady)
		ctrl := gomock.NewController(t)
		stub := livemock.NewMockLive(ctrl)
		stub.EXPECT().GetLiveId().Return(types.LiveID("douyin-555666")).AnyTimes()
		stub.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
		stub.EXPECT().GetInfo().Return(nil, toolsErr)

		inst := &instance.Instance{}
		inst.Lives.Set(stub.GetLiveId(), stub)

		req := httptest.NewRequest(http.MethodGet, "/api/lives/"+string(stub.GetLiveId())+"/forceRefresh", nil)
		req = mux.SetURLVars(req, map[string]string{
			"id":     string(stub.GetLiveId()),
			"action": "forceRefresh",
		})
		req = req.WithContext(context.WithValue(req.Context(), instance.Key, inst))
		rec := httptest.NewRecorder()

		parseLiveAction(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var resp commonResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, http.StatusServiceUnavailable, resp.ErrNo)
		require.Equal(t, toolsErr.Error(), resp.ErrMsg)
	})

	t.Run("普通获取失败时保持返回 500", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		stub := livemock.NewMockLive(ctrl)
		stub.EXPECT().GetLiveId().Return(types.LiveID("douyin-555667")).AnyTimes()
		stub.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
		stub.EXPECT().GetInfo().Return(nil, errors.New("upstream timeout"))

		inst := &instance.Instance{}
		inst.Lives.Set(stub.GetLiveId(), stub)

		req := httptest.NewRequest(http.MethodGet, "/api/lives/"+string(stub.GetLiveId())+"/forceRefresh", nil)
		req = mux.SetURLVars(req, map[string]string{
			"id":     string(stub.GetLiveId()),
			"action": "forceRefresh",
		})
		req = req.WithContext(context.WithValue(req.Context(), instance.Key, inst))
		rec := httptest.NewRecorder()

		parseLiveAction(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var resp commonResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, http.StatusInternalServerError, resp.ErrNo)
		require.Equal(t, "force refresh failed: upstream timeout", resp.ErrMsg)
	})
}
