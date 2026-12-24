package live_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/types"
)

type infoMarshalLive struct{ live.Live }

func (l *infoMarshalLive) GetLiveId() types.LiveID     { return "marshal-test" }
func (l *infoMarshalLive) GetRawUrl() string           { return "https://example.com/room" }
func (l *infoMarshalLive) GetPlatformCNName() string   { return "测试平台" }
func (l *infoMarshalLive) GetLastStartTime() time.Time { return time.Time{} }
func (l *infoMarshalLive) GetOptions() *live.Options   { return &live.Options{} }

func TestInfoMarshalJSONIncludesRecordingError(t *testing.T) {
	data, err := json.Marshal(&live.Info{
		Live:           &infoMarshalLive{},
		RecordingError: "输出文件完整路径过长",
	})
	if err != nil {
		t.Fatalf("序列化直播信息失败: %v", err)
	}

	var response map[string]any
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatalf("解析直播信息失败: %v", err)
	}
	if response["recording_error"] != "输出文件完整路径过长" {
		t.Fatalf("响应未包含录制错误: %#v", response)
	}
}

func TestInfoMarshalJSONIncludesPinnedState(t *testing.T) {
	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(types.LiveID("test-room"))
	liveObj.EXPECT().GetRawUrl().Return("https://example.com/room")
	liveObj.EXPECT().GetPlatformCNName().Return("测试平台")
	liveObj.EXPECT().GetOptions().Return(&live.Options{})
	liveObj.EXPECT().GetLastStartTime().Return(time.Time{})

	data, err := json.Marshal(&live.Info{
		Live:   liveObj,
		Pinned: true,
	})
	assert.NoError(t, err)

	var result map[string]any
	assert.NoError(t, json.Unmarshal(data, &result))
	assert.Equal(t, true, result["pinned"])
}

func TestInfoMarshalJSONWithNilOptionsDoesNotPanic(t *testing.T) {
	ctrl := gomock.NewController(t)
	liveObj := livemock.NewMockLive(ctrl)
	liveObj.EXPECT().GetLiveId().Return(types.LiveID("nil-opts-room"))
	liveObj.EXPECT().GetRawUrl().Return("https://example.com/room")
	liveObj.EXPECT().GetPlatformCNName().Return("测试平台")
	liveObj.EXPECT().GetOptions().Return(nil)
	liveObj.EXPECT().GetLastStartTime().Return(time.Time{})

	data, err := json.Marshal(&live.Info{Live: liveObj})
	assert.NoError(t, err)

	var result map[string]any
	assert.NoError(t, json.Unmarshal(data, &result))
	assert.Equal(t, "", result["nick_name"])
}
