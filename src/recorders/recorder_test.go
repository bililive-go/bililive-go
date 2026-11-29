package recorders

import (
	"context"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/notify"
	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	eventsmock "github.com/bililive-go/bililive-go/src/pkg/events/mock"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/parser"
	parsermock "github.com/bililive-go/bililive-go/src/pkg/parser/mock"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestRecorderCloseAndWaitWaitsForRunExit(t *testing.T) {
	ctrl := gomock.NewController(t)
	liveMock := livemock.NewMockLive(ctrl)
	ed := eventsmock.NewMockDispatcher(ctrl)
	liveMock.EXPECT().GetLogger().Return(livelogger.New(0, nil))
	ed.EXPECT().DispatchEvent(events.NewEvent(RecorderStop, liveMock))

	r := &recorder{
		Live:       liveMock,
		ed:         ed,
		state:      running,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		parserLock: new(sync.RWMutex),
	}
	closeReturned := make(chan struct{})
	go func() {
		r.CloseAndWait()
		close(closeReturned)
	}()

	<-r.stop
	select {
	case <-closeReturned:
		t.Fatal("run 退出前 CloseAndWait 不应返回")
	default:
	}

	close(r.done)
	<-closeReturned
}

type blockingStreamParser struct {
	started    chan struct{}
	stopCalled chan struct{}
	release    chan struct{}
	stopOnce   sync.Once
}

func (p *blockingStreamParser) ParseLiveStream(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
	if err := os.WriteFile(file, []byte("mock-stream-data"), 0o644); err != nil {
		return err
	}
	close(p.started)
	<-p.release
	return nil
}

func (p *blockingStreamParser) Stop() error {
	p.stopOnce.Do(func() { close(p.stopCalled) })
	return nil
}

func TestRecorderCloseAndWaitDoesNotWaitForCustomCommandline(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	cfg := configs.NewConfig()
	cfg.OutPutPath = t.TempDir()
	cfg.OutputTmpl = `{{ .RoomName }}.flv`
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.CustomCommandline = `echo {{ .FileName }}`
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() { configs.SetCurrentConfig(previousConfig) })

	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	streamURL := &url.URL{Scheme: "https", Host: "example.com", Path: "/stream.flv"}

	l.EXPECT().GetRawUrl().Return("https://example.com/room").AnyTimes()
	l.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{Url: streamURL, Format: "flv"}}, nil).AnyTimes()
	l.EXPECT().GetLogger().Return(logger).AnyTimes()
	l.EXPECT().GetOptions().Return(&live.Options{}).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	cache.Set(l, &live.Info{Live: l, HostName: "主播", RoomName: "测试房间"})

	ed := eventsmock.NewMockDispatcher(ctrl)
	ed.EXPECT().DispatchEvent(gomock.Any()).AnyTimes()

	inst := &instance.Instance{
		Cache:           cache,
		EventDispatcher: ed,
	}
	appCtx, appCancel := context.WithCancel(context.WithValue(context.Background(), instance.Key, inst))
	defer appCancel()

	p := &blockingStreamParser{
		started:    make(chan struct{}),
		stopCalled: make(chan struct{}),
		release:    make(chan struct{}),
	}
	backupNewParser := newParser
	newParser = func(*url.URL, configs.DownloaderType, map[string]string, *livelogger.LiveLogger) (parser.Parser, error) {
		return p, nil
	}
	t.Cleanup(func() { newParser = backupNewParser })

	cmdStarted := make(chan struct{})
	releaseCmd := make(chan struct{})
	cmdFinished := make(chan struct{})
	backupRunCustomCommand := runCustomCommand
	runCustomCommand = func(cmdCtx context.Context, _ string, _ []string) error {
		close(cmdStarted)
		defer close(cmdFinished)
		select {
		case <-releaseCmd:
			return nil
		case <-cmdCtx.Done():
			return cmdCtx.Err()
		}
	}
	t.Cleanup(func() { runCustomCommand = backupRunCustomCommand })

	rec, err := NewRecorder(appCtx, l)
	require.NoError(t, err)
	require.NoError(t, rec.Start(appCtx))

	// 等待 parser 开始拉流。
	select {
	case <-p.started:
	case <-time.After(3 * time.Second):
		t.Fatal("parser 未及时启动")
	}

	closeReturned := make(chan struct{})
	go func() {
		rec.CloseAndWait()
		close(closeReturned)
	}()

	// 确认 parser.Stop() 已触发，且 parser 退出前 CloseAndWait 不会提前返回。
	select {
	case <-p.stopCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("CloseAndWait 未调用 parser.Stop()")
	}
	select {
	case <-closeReturned:
		t.Fatal("parser 退出前 CloseAndWait 不应返回")
	default:
	}

	// 放行 parser 退出；随后 custom_commandline 会启动并故意保持阻塞。
	close(p.release)
	select {
	case <-cmdStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("custom_commandline 未启动")
	}

	// 即使 custom_commandline 持续阻塞，CloseAndWait 也必须立即返回，不卡死关闭屏障。
	select {
	case <-closeReturned:
	case <-time.After(3 * time.Second):
		close(releaseCmd)
		t.Fatal("CloseAndWait 被阻塞中的 custom_commandline 卡住")
	}

	// 放行后台 custom_commandline，确保 goroutine 正常收尾无泄漏。
	close(releaseCmd)
	select {
	case <-cmdFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("后台 custom_commandline 未按预期结束")
	}
}

type parserInstalledAfterClose struct {
	stopped bool
}

func (p *parserInstalledAfterClose) ParseLiveStream(context.Context, *live.StreamUrlInfo, live.Live, string) error {
	return nil
}

func (p *parserInstalledAfterClose) Stop() error {
	p.stopped = true
	return nil
}

func TestRecorderRejectsParserInstalledAfterClose(t *testing.T) {
	r := &recorder{state: stopped, parserLock: new(sync.RWMutex)}
	p := &parserInstalledAfterClose{}

	assert.False(t, r.setAndCloseParser(p))
	assert.True(t, p.stopped, "关闭后的新 parser 应立即停止")
	assert.Nil(t, r.getParser())
}

func TestSetAndCloseParserRejectsParserCreatedAfterRecorderClosed(t *testing.T) {
	ctrl := gomock.NewController(t)
	p := parsermock.NewMockParser(ctrl)
	p.EXPECT().Stop().Return(nil)

	r := &recorder{
		stop:       make(chan struct{}),
		parserLock: new(sync.RWMutex),
	}
	close(r.stop)

	if r.setAndCloseParser(p) {
		t.Fatal("recorder 已关闭后创建的 parser 不应被安装")
	}
	if installed := r.getParser(); installed != nil {
		t.Fatalf("recorder 已关闭后仍保留 parser: %T", installed)
	}
}

func TestTryRecordStopsWithoutPanicWhenFilenameRenderFails(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	cfg := configs.NewConfig()
	cfg.OutputTmpl = `{{ fail "render failed" }}`
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() {
		configs.SetCurrentConfig(previousConfig)
	})

	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	streamURL := &url.URL{Scheme: "https", Host: "example.com", Path: "/stream.flv"}

	l.EXPECT().GetRawUrl().Return("https://example.com/room").AnyTimes()
	l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{Url: streamURL}}, nil)
	l.EXPECT().GetLogger().Return(logger)

	// 渲染失败时 recorder 应请求 manager 仅回收自身，而不是错误派发 LiveEnd。
	ed := eventsmock.NewMockDispatcher(ctrl)
	cache := simplecache.New[live.Live, *live.Info]()
	cache.Set(l, &live.Info{Live: l})
	r := &recorder{Live: l, cache: cache, ed: ed}
	ed.EXPECT().DispatchEvent(events.NewEventWithSource(RecorderStopRequested, l, r))

	r.tryRecord(context.Background())

	logs := logger.GetLogs()
	if !strings.Contains(logs, "failed to render filename, stopping recorder") {
		t.Fatalf("未记录文件名渲染失败日志: %s", logs)
	}
	if !strings.Contains(logs, "render failed") {
		t.Fatalf("日志未保留原始模板错误: %s", logs)
	}
}

// newTestRecorder 创建用于测试的 recorder 实例（不启动 run goroutine）
func newTestRecorder(t *testing.T, liveId types.LiveID) *recorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLiveId().Return(liveId).AnyTimes()
	l.EXPECT().GetLogger().Return(livelogger.New(0, logrus.Fields{"test": t.Name()})).AnyTimes()

	// 创建带 instance 的 context（NewRecorder 需要 instance.Cache 和 EventDispatcher）
	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
	}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	// NewDispatcher 会自动设置 inst.EventDispatcher
	events.NewDispatcher(ctx)

	r, err := NewRecorder(ctx, l)
	if err != nil {
		t.Fatalf("创建 recorder 失败: %v", err)
	}
	return r.(*recorder)
}

func TestResolveState_NoRedirect(t *testing.T) {
	state := &pipelineSharedState{
		sourceNames:  make(map[string]bool),
		pendingCount: 5,
	}

	resolved := resolveState(state)
	if resolved != state {
		t.Fatal("无 redirect 时 resolveState 应返回原始状态")
	}
	if resolved.pendingCount != 5 {
		t.Fatalf("pendingCount 期望 5，实际 %d", resolved.pendingCount)
	}
	resolved.mu.Unlock()
}

func TestResolveState_SingleRedirect(t *testing.T) {
	stateA := &pipelineSharedState{sourceNames: make(map[string]bool), pendingCount: 3}
	stateB := &pipelineSharedState{sourceNames: make(map[string]bool), pendingCount: 0}

	// 模拟 A→B 重定向
	stateA.redirectedTo.Store(stateB)

	resolved := resolveState(stateA)
	if resolved != stateB {
		t.Fatal("单跳 redirect 应解析到 stateB")
	}
	resolved.mu.Unlock()
}

func TestResolveState_MultiHopChain(t *testing.T) {
	stateA := &pipelineSharedState{sourceNames: make(map[string]bool), pendingCount: 3}
	stateB := &pipelineSharedState{sourceNames: make(map[string]bool), pendingCount: 2}
	stateC := &pipelineSharedState{sourceNames: make(map[string]bool), pendingCount: 1}

	// 模拟 A→B→C 链
	stateA.redirectedTo.Store(stateB)
	stateB.redirectedTo.Store(stateC)

	resolved := resolveState(stateA)
	if resolved != stateC {
		t.Fatal("多跳 redirect 链应解析到 stateC")
	}
	resolved.mu.Unlock()
}

func TestTransferPipelineState_ChainRedirect(t *testing.T) {
	// 模拟 A→B→C 连续分段重启
	recA := newTestRecorder(t, "test-live")
	recB := newTestRecorder(t, "test-live")
	recC := newTestRecorder(t, "test-live")

	// A 有 3 个待处理任务和一些文件详情
	recA.pipelineState.pendingCount = 3
	recA.pipelineState.enqueued = true
	recA.pipelineState.details = []notify.RecordingFileDetail{
		{Name: "a.flv", Size: 100},
	}
	recA.pipelineState.sourceNames["a_src.flv"] = true
	// A 模拟已抑制（CloseForRestart 设置）
	recA.pipelineState.suppressSummary = true

	// A → B 重启
	recB.TransferPipelineState(recA)

	// 验证 B 继承了 A 的状态
	if recB.pipelineState.pendingCount != 3 {
		t.Fatalf("B pendingCount 期望 3，实际 %d", recB.pipelineState.pendingCount)
	}
	if len(recB.pipelineState.details) != 1 {
		t.Fatalf("B details 期望 1，实际 %d", len(recB.pipelineState.details))
	}

	// B 有额外的 2 个任务
	recB.pipelineState.pendingCount += 2 // 模拟 B 自己又入队了 2 个任务

	// B → C 重启
	recC.TransferPipelineState(recB)

	// 验证 C 继承了所有状态
	if recC.pipelineState.pendingCount != 5 {
		t.Fatalf("C pendingCount 期望 5，实际 %d", recC.pipelineState.pendingCount)
	}

	// 关键验证：A 的 pipelineState 通过 redirect 链应解析到 C 的状态
	resolvedA := resolveState(recA.pipelineState)
	if resolvedA != recC.pipelineState {
		t.Fatal("A 的状态应通过 redirect 链解析到 C 的状态")
	}
	resolvedA.mu.Unlock()

	// B 的 pipelineState 应直接指向 C
	resolvedB := resolveState(recB.pipelineState)
	if resolvedB != recC.pipelineState {
		t.Fatal("B 的状态应解析到 C 的状态")
	}
	resolvedB.mu.Unlock()
}

func TestOnPipelineTaskComplete_AfterChainRedirect(t *testing.T) {
	// 模拟 A→B→C 后，A 的回调操作 C 的状态
	recA := newTestRecorder(t, "test-live")
	recB := newTestRecorder(t, "test-live")
	recC := newTestRecorder(t, "test-live")

	// A 有 1 个待处理任务
	recA.pipelineState.pendingCount = 1
	recA.pipelineState.enqueued = true
	recA.pipelineState.suppressSummary = true
	recA.pipelineState.runExited = true

	// A → B → C
	recB.TransferPipelineState(recA)
	recC.TransferPipelineState(recB)

	// 模拟 C 的 run() 已退出（C 是当前活跃 recorder，runExited 是 per-recorder 的）
	recC.pipelineState.mu.Lock()
	recC.pipelineState.runExited = true
	recC.pipelineState.mu.Unlock()

	// C 的 onAllTasksDone 回调应存在（TransferPipelineState 始终设置）
	onAllDoneCalled := false
	recC.pipelineState.onAllTasksDone = func() {
		recC.pipelineState.mu.Lock()
		shouldSend := recC.pipelineState.runExited
		recC.pipelineState.mu.Unlock()
		if shouldSend {
			onAllDoneCalled = true
		}
	}

	// 模拟 A 的 Pipeline 任务完成
	task := &pipeline.PipelineTask{
		Status:       pipeline.PipelineStatusCompleted,
		CurrentFiles: []pipeline.FileInfo{},
		InitialFiles: []pipeline.FileInfo{
			{Path: "/data/a.flv", Size: 1024, Type: pipeline.FileTypeVideo},
		},
		LastStageFiles: []pipeline.FileInfo{
			{Path: "/data/a.flv", Size: 1024, Type: pipeline.FileTypeVideo, Metadata: map[string]any{"uploaded": true}},
		},
	}

	recA.onPipelineTaskComplete(task)

	// 验证：C 的 pendingCount 应为 0（A 的回调正确递减了 C 的计数）
	if recC.pipelineState.pendingCount != 0 {
		t.Fatalf("C pendingCount 期望 0，实际 %d（A 的回调未正确操作 C 的状态）", recC.pipelineState.pendingCount)
	}

	// 验证：A 的回调收集的 details 应在 C 的状态中
	if len(recC.pipelineState.details) == 0 {
		t.Fatal("C 的 details 不应为空（A 的回调应将文件详情写入 C 的状态）")
	}

	// 验证：onAllTasksDone 应被触发（C 已退出）
	if !onAllDoneCalled {
		t.Fatal("onAllTasksDone 回调应被触发（C.runExited=true）")
	}
}

func TestExtractUploadedDetails_ExcludesCover(t *testing.T) {
	files := []pipeline.FileInfo{
		{Path: "/data/video.flv", Size: 1024, Type: pipeline.FileTypeVideo, Metadata: map[string]any{"uploaded": true}},
		{Path: "/data/cover.jpg", Size: 512, Type: pipeline.FileTypeCover, Metadata: map[string]any{"uploaded": true}},
		{Path: "/data/other.txt", Size: 256, Type: pipeline.FileTypeOther, Metadata: map[string]any{"uploaded": true}},
	}

	details := extractUploadedDetails(files)

	if len(details) != 2 {
		t.Fatalf("期望 2 个文件（排除封面），实际 %d", len(details))
	}

	names := map[string]bool{}
	for _, d := range details {
		names[d.Name] = true
	}
	if names["cover.jpg"] {
		t.Fatal("封面文件不应出现在上传详情中")
	}
	if !names["video.flv"] || !names["other.txt"] {
		t.Fatal("视频和其他类型文件应出现在上传详情中")
	}
}

func TestSuppressSummary_InSharedState(t *testing.T) {
	// 验证 suppressSummary 在 pipelineSharedState 中，通过 mu 保护
	rec := newTestRecorder(t, "test-live")

	// 初始值应为 false
	rec.pipelineState.mu.Lock()
	if rec.pipelineState.suppressSummary {
		t.Fatal("suppressSummary 初始值应为 false")
	}
	rec.pipelineState.mu.Unlock()

	// CloseForRestart 设置 suppressSummary
	rec.pipelineState.mu.Lock()
	rec.pipelineState.suppressSummary = true
	rec.pipelineState.mu.Unlock()

	// 验证设置成功
	rec.pipelineState.mu.Lock()
	if !rec.pipelineState.suppressSummary {
		t.Fatal("suppressSummary 应为 true")
	}
	rec.pipelineState.mu.Unlock()
}

func TestTransferPipelineState_SetRedirect(t *testing.T) {
	// 验证 TransferPipelineState 设置了 redirect 链
	recA := newTestRecorder(t, "test-live")
	recB := newTestRecorder(t, "test-live")

	recA.pipelineState.pendingCount = 1
	recA.pipelineState.suppressSummary = true

	recB.TransferPipelineState(recA)

	// A 的状态应被重定向到 B
	if recA.pipelineState.redirectedTo.Load() != recB.pipelineState {
		t.Fatal("A 的 redirect 应指向 B 的状态")
	}

	// resolveState 应从 A 找到 B
	resolved := resolveState(recA.pipelineState)
	if resolved != recB.pipelineState {
		t.Fatal("resolveState(A) 应返回 B 的状态")
	}
	resolved.mu.Unlock()
}

func TestOnAllTasksDone_NotSentWhileRecording(t *testing.T) {
	// 验证 Bot 指出的场景：旧任务完成时新 recorder 仍在录制，摘要不应提前发送
	recA := newTestRecorder(t, "test-live")
	recB := newTestRecorder(t, "test-live")

	recA.pipelineState.pendingCount = 1
	recA.pipelineState.enqueued = true
	recA.pipelineState.suppressSummary = true
	recA.pipelineState.runExited = true

	// A → B
	recB.TransferPipelineState(recA)

	// B 仍在录制（runExited=false）
	// 记录 B 的 onAllTasksDone 是否被调用
	callbackTriggered := false
	originalCallback := recB.pipelineState.onAllTasksDone
	recB.pipelineState.onAllTasksDone = func() {
		callbackTriggered = true
		originalCallback()
	}

	// 模拟 A 的任务完成
	task := &pipeline.PipelineTask{
		Status:       pipeline.PipelineStatusCompleted,
		CurrentFiles: []pipeline.FileInfo{},
		InitialFiles: []pipeline.FileInfo{
			{Path: "/data/a.flv", Size: 1024, Type: pipeline.FileTypeVideo},
		},
		LastStageFiles: []pipeline.FileInfo{
			{Path: "/data/a.flv", Size: 1024, Type: pipeline.FileTypeVideo},
		},
	}
	recA.onPipelineTaskComplete(task)

	// 回调应被触发（remaining=0, suppressSummary=true）
	if !callbackTriggered {
		t.Fatal("onAllTasksDone 应被触发")
	}

	// 但摘要不应被发送（B 仍在录制，runExited=false）
	// 验证方式：summarySent 应仍为 false
	recB.pipelineState.mu.Lock()
	summarySent := recB.pipelineState.summarySent
	recB.pipelineState.mu.Unlock()
	if summarySent {
		t.Fatal("摘要不应在新 recorder 仍在录制时发送（summarySent 应为 false）")
	}
}

func TestFinalRecorder_SummaryNotSuppressed(t *testing.T) {
	// 验证最终 recorder 的摘要不被 suppressSummary 抑制
	// （suppressSummary 不应从旧 recorder 传播到新 recorder）
	recA := newTestRecorder(t, "test-live")
	recB := newTestRecorder(t, "test-live")

	recA.pipelineState.pendingCount = 1
	recA.pipelineState.enqueued = true
	recA.pipelineState.suppressSummary = true

	// A → B
	recB.TransferPipelineState(recA)

	// B 的 suppressSummary 应为 false（不从 A 继承）
	recB.pipelineState.mu.Lock()
	bSuppress := recB.pipelineState.suppressSummary
	recB.pipelineState.mu.Unlock()
	if bSuppress {
		t.Fatal("最终 recorder 的 suppressSummary 应为 false（不应从旧 recorder 继承）")
	}
}
