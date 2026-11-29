package recorders

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"

	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/types"
)

type stubEventDispatcher struct {
	mu     sync.Mutex
	events []events.EventType
	notify chan events.EventType
}

func newStubEventDispatcher() *stubEventDispatcher {
	return &stubEventDispatcher{
		notify: make(chan events.EventType, 16),
	}
}

func (d *stubEventDispatcher) DispatchEvent(event *events.Event) {
	if event == nil {
		return
	}
	d.mu.Lock()
	d.events = append(d.events, event.Type)
	d.mu.Unlock()
	select {
	case d.notify <- event.Type:
	default:
	}
}

func (d *stubEventDispatcher) DispatchEventSync(event *events.Event) {
	d.DispatchEvent(event)
}

func (d *stubEventDispatcher) AddEventListener(events.EventType, *events.EventListener)    {}
func (d *stubEventDispatcher) RemoveEventListener(events.EventType, *events.EventListener) {}
func (d *stubEventDispatcher) RemoveAllEventListener(events.EventType)                     {}
func (d *stubEventDispatcher) Start(context.Context) error                                 { return nil }
func (d *stubEventDispatcher) Close(context.Context)                                       {}

func (d *stubEventDispatcher) count(eventType events.EventType) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, et := range d.events {
		if et == eventType {
			n++
		}
	}
	return n
}

func newTestRecorderForWatch(t *testing.T, ed events.Dispatcher) *recorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLiveId().Return(types.LiveID("douyin-123456")).AnyTimes()
	l.EXPECT().GetRawUrl().Return("https://live.douyin.com/123456").AnyTimes()
	return &recorder{
		Live:  l,
		ed:    ed,
		stop:  make(chan struct{}),
		state: running,
	}
}

func TestWatchRecordingActive_DispatchesOnceWhenDataWritten(t *testing.T) {
	origInterval := recordingStatePollInterval
	recordingStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { recordingStatePollInterval = origInterval })

	ed := newStubEventDispatcher()
	r := newTestRecorderForWatch(t, ed)

	filePath := filepath.Join(t.TempDir(), "stream.flv")
	// 创建空文件模拟 ffmpeg 刚启动、尚未写入数据（录制准备中）
	require.NoError(t, os.WriteFile(filePath, nil, 0o644))
	r.setCurrentFilePath(filePath)

	stopWatch := r.watchRecordingActive(context.Background())

	// 空文件阶段不应派发状态切换事件
	select {
	case ev := <-ed.notify:
		t.Fatalf("空文件阶段不应派发事件，但收到: %s", ev)
	case <-time.After(50 * time.Millisecond):
	}

	// 写入首字节模拟正式开始录制
	require.NoError(t, os.WriteFile(filePath, []byte("FLV\x01"), 0o644))

	select {
	case ev := <-ed.notify:
		require.Equal(t, RecorderRecordingStateChanged, ev)
	case <-time.After(1 * time.Second):
		t.Fatal("写入数据后未在预期时间内派发 RecorderRecordingStateChanged 事件")
	}

	// 等待若干轮询周期，确认不会重复派发
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, 1, ed.count(RecorderRecordingStateChanged))
	require.True(t, stopWatch())
}

func TestWatchRecordingActive_NoDispatchIfNeverWritten(t *testing.T) {
	origInterval := recordingStatePollInterval
	recordingStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { recordingStatePollInterval = origInterval })

	ed := newStubEventDispatcher()
	r := newTestRecorderForWatch(t, ed)

	filePath := filepath.Join(t.TempDir(), "empty.flv")
	require.NoError(t, os.WriteFile(filePath, nil, 0o644))
	r.setCurrentFilePath(filePath)

	stopWatch := r.watchRecordingActive(context.Background())
	time.Sleep(40 * time.Millisecond)

	require.False(t, stopWatch())
	require.Equal(t, 0, ed.count(RecorderRecordingStateChanged))
}

func TestWatchRecordingActive_NoDispatchAfterStopped(t *testing.T) {
	origInterval := recordingStatePollInterval
	recordingStatePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { recordingStatePollInterval = origInterval })

	ed := newStubEventDispatcher()
	r := newTestRecorderForWatch(t, ed)

	filePath := filepath.Join(t.TempDir(), "stopped.flv")
	require.NoError(t, os.WriteFile(filePath, []byte("FLV\x01"), 0o644))
	r.setCurrentFilePath(filePath)
	atomic.StoreUint32(&r.state, stopped)

	stopWatch := r.watchRecordingActive(context.Background())
	require.False(t, stopWatch())
	require.Equal(t, 0, ed.count(RecorderRecordingStateChanged))
}
