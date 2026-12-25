package recorders

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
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
	"github.com/bililive-go/bililive-go/src/pkg/parser/bililive_recorder"
	"github.com/bililive-go/bililive-go/src/pkg/parser/ffmpeg"
	parsermock "github.com/bililive-go/bililive-go/src/pkg/parser/mock"
	"github.com/bililive-go/bililive-go/src/pkg/parser/native/flv"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/recorders/danmaku"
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

func TestFLVSegmentPreservesPreviousOutputs(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fixed.flv")
	require.Equal(t, target, resolveAvailableOutputFileName(target, true))
	for _, name := range []string{"fixed.flv", "fixed_1.mp4", "fixed_2.mkv", "fixed_3.ass"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("上一段"), 0600))
	}
	release := acquireCustomCmdPath(filepath.Join(dir, "fixed_4.flv"))
	defer release()
	require.Equal(t, filepath.Join(dir, "fixed_5.flv"), resolveAvailableOutputFileName(target, true))
	require.Equal(t, target, resolveAvailableOutputFileName(target, false))

	// 纯数字后缀属于文件名，不能拼成 FFmpeg 无法识别的扩展名 .01_1。
	numbered := filepath.Join(dir, "stream.01")
	require.NoError(t, os.WriteFile(numbered, []byte("上一段"), 0600))
	require.Equal(t, filepath.Join(dir, "stream_1.01"), resolveAvailableOutputFileName(numbered, true))
}

func TestRecorderAsyncCustomCommandlineAllocatesUniqueFileNameForNextRecording(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	outDir := t.TempDir()
	cfg := configs.NewConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = `{{ .RoomName }}.flv`
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.CustomCommandline = `echo {{ .FileName }}`
	cfg.OnRecordFinished.DeleteFlvAfterConvert = true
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
	cache.Set(l, &live.Info{Live: l, HostName: "主播", RoomName: "固定模板房间"})

	ed := eventsmock.NewMockDispatcher(ctrl)
	ed.EXPECT().DispatchEvent(gomock.Any()).AnyTimes()

	inst := &instance.Instance{
		Cache:           cache,
		EventDispatcher: ed,
	}
	appCtx, appCancel := context.WithCancel(context.WithValue(context.Background(), instance.Key, inst))
	defer appCancel()
	inst.Ctx = appCtx

	var (
		recordedFilesMu sync.Mutex
		recordedFiles   []string
		p1              = &blockingStreamParser{started: make(chan struct{}), stopCalled: make(chan struct{}), release: make(chan struct{})}
		p2              = &blockingStreamParser{started: make(chan struct{}), stopCalled: make(chan struct{}), release: make(chan struct{})}
		parserCount     int
	)
	backupNewParser := newParser
	newParser = func(*url.URL, configs.DownloaderType, map[string]string, *livelogger.LiveLogger) (parser.Parser, error) {
		parserCount++
		if parserCount == 1 {
			return &recordingPathCaptureParser{inner: p1, onFile: func(f string) {
				recordedFilesMu.Lock()
				recordedFiles = append(recordedFiles, f)
				recordedFilesMu.Unlock()
			}}, nil
		}
		return &recordingPathCaptureParser{inner: p2, onFile: func(f string) {
			recordedFilesMu.Lock()
			recordedFiles = append(recordedFiles, f)
			recordedFilesMu.Unlock()
		}}, nil
	}
	t.Cleanup(func() { newParser = backupNewParser })

	cmd1Started := make(chan struct{})
	releaseCmd1 := make(chan struct{})
	cmd1Finished := make(chan struct{})
	cmd2Finished := make(chan struct{})
	var cmdCount int
	var cmdMu sync.Mutex
	backupRunCustomCommand := runCustomCommand
	runCustomCommand = func(cmdCtx context.Context, _ string, _ []string) error {
		cmdMu.Lock()
		cmdCount++
		idx := cmdCount
		cmdMu.Unlock()
		if idx == 1 {
			close(cmd1Started)
			defer close(cmd1Finished)
			select {
			case <-releaseCmd1:
				return nil
			case <-cmdCtx.Done():
				return cmdCtx.Err()
			}
		}
		defer close(cmd2Finished)
		return nil
	}
	t.Cleanup(func() { runCustomCommand = backupRunCustomCommand })

	// 1. 第 1 轮录制：使用模拟短生命周期的请求 context，验证异步命令仍继承应用级 inst.Ctx。
	reqCtx1, reqCancel1 := context.WithCancel(appCtx)
	rec1, err := NewRecorder(reqCtx1, l)
	require.NoError(t, err)
	require.NoError(t, rec1.Start(reqCtx1))
	<-p1.started

	close1Done := make(chan struct{})
	go func() {
		rec1.CloseAndWait()
		close(close1Done)
	}()
	<-p1.stopCalled
	close(p1.release)
	<-cmd1Started
	<-close1Done
	reqCancel1() // 模拟 HTTP 请求结束，不应影响后台 custom_commandline

	// 2. 在第 1 轮后台 custom_commandline 尚未结束时立即启动第 2 轮录制。
	rec2, err := NewRecorder(appCtx, l)
	require.NoError(t, err)
	require.NoError(t, rec2.Start(appCtx))
	<-p2.started

	recordedFilesMu.Lock()
	require.Len(t, recordedFiles, 2)
	firstFile, secondFile := recordedFiles[0], recordedFiles[1]
	recordedFilesMu.Unlock()
	assert.NotEqual(t, firstFile, secondFile, "旧后处理占用期间，新一轮录制必须获得独占输出路径")
	assert.True(t, strings.HasSuffix(secondFile, "_1.flv"))

	// 3. 放行第 1 轮后台命令并触发 DeleteFlvAfterConvert：只能删除第 1 轮文件，第 2 轮文件必须完好无损。
	close(releaseCmd1)
	<-cmd1Finished
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(firstFile)
		return os.IsNotExist(statErr)
	}, 3*time.Second, 10*time.Millisecond, "第 1 轮源文件应在后处理成功后被删除")
	fi, err := os.Stat(secondFile)
	require.NoError(t, err, "第 1 轮后处理绝不能误删第 2 轮正在录制的独占文件")
	assert.Greater(t, fi.Size(), int64(0))

	// 4. 清理第 2 轮录制与后台任务。
	close2Done := make(chan struct{})
	go func() {
		rec2.CloseAndWait()
		close(close2Done)
	}()
	<-p2.stopCalled
	close(p2.release)
	<-close2Done
	<-cmd2Finished
}

type recordingPathCaptureParser struct {
	inner  *blockingStreamParser
	onFile func(string)
}

func (p *recordingPathCaptureParser) ParseLiveStream(ctx context.Context, info *live.StreamUrlInfo, l live.Live, file string) error {
	p.onFile(file)
	return p.inner.ParseLiveStream(ctx, info, l, file)
}

func (p *recordingPathCaptureParser) Stop() error {
	return p.inner.Stop()
}

func TestRecorderCloseDuringBeginAndPendingStatesDoesNotDeadlock(t *testing.T) {
	t.Run("begin状态调用CloseAndWait直接返回", func(t *testing.T) {
		r := &recorder{
			state:      begin,
			stop:       make(chan struct{}),
			done:       make(chan struct{}),
			parserLock: new(sync.RWMutex),
		}
		r.CloseAndWait()
		select {
		case <-r.stop:
		default:
			t.Fatal("begin 态关闭后应关闭 r.stop")
		}
		select {
		case <-r.done:
		default:
			t.Fatal("begin 态关闭后应关闭 r.done")
		}
	})

	t.Run("pending状态调用CloseAndWait能触发停止并正常退出", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		liveMock := livemock.NewMockLive(ctrl)
		ed := eventsmock.NewMockDispatcher(ctrl)
		liveMock.EXPECT().GetLogger().Return(livelogger.New(0, nil))
		ed.EXPECT().DispatchEvent(events.NewEvent(RecorderStop, liveMock))

		r := &recorder{
			Live:       liveMock,
			ed:         ed,
			state:      pending,
			stop:       make(chan struct{}),
			done:       make(chan struct{}),
			parserLock: new(sync.RWMutex),
		}
		closeDone := make(chan struct{})
		go func() {
			r.CloseAndWait()
			close(closeDone)
		}()

		select {
		case <-r.stop:
		case <-time.After(time.Second):
			t.Fatal("pending 态下 Close() 被忽略，未关闭 r.stop")
		}
		close(r.done)
		select {
		case <-closeDone:
		case <-time.After(time.Second):
			t.Fatal("pending 态下 CloseAndWait 未在 done 关闭后返回")
		}
	})
}

func TestRecorderCloseAndWaitTimesOutWhenRunStuck(t *testing.T) {
	ctrl := gomock.NewController(t)
	liveMock := livemock.NewMockLive(ctrl)
	ed := eventsmock.NewMockDispatcher(ctrl)
	liveMock.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()
	ed.EXPECT().DispatchEvent(events.NewEvent(RecorderStop, liveMock))

	backupTimeout := closeAndWaitTimeout
	closeAndWaitTimeout = 20 * time.Millisecond
	t.Cleanup(func() { closeAndWaitTimeout = backupTimeout })

	r := &recorder{
		Live:       liveMock,
		ed:         ed,
		state:      running,
		stop:       make(chan struct{}),
		done:       make(chan struct{}), // 故意不关闭，模拟底层进程异常卡死
		parserLock: new(sync.RWMutex),
	}
	returned := make(chan struct{})
	go func() {
		r.CloseAndWait()
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("run 卡死时 CloseAndWait 未按兜底超时返回")
	}
}

func TestRecorderCloseForRestartWaitsPastCloseAndWaitTimeout(t *testing.T) {
	ctrl := gomock.NewController(t)
	liveMock := livemock.NewMockLive(ctrl)
	ed := eventsmock.NewMockDispatcher(ctrl)
	liveMock.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()
	ed.EXPECT().DispatchEvent(events.NewEvent(RecorderStop, liveMock))

	backupTimeout := closeAndWaitTimeout
	closeAndWaitTimeout = 15 * time.Millisecond
	t.Cleanup(func() { closeAndWaitTimeout = backupTimeout })

	r := &recorder{
		Live:       liveMock,
		ed:         ed,
		state:      running,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		parserLock: new(sync.RWMutex),
		pipelineState: &pipelineSharedState{
			sourceNames: make(map[string]bool),
		},
	}

	resultCh := make(chan []notify.RecordingFileDetail, 1)
	go func() {
		resultCh <- r.CloseForRestart()
	}()

	<-r.stop
	// 超过 closeAndWaitTimeout 后，只要 r.done 尚未关闭，CloseForRestart 仍不能提前返回。
	select {
	case <-resultCh:
		t.Fatal("r.done 未关闭前 CloseForRestart 不应受 CloseAndWait 超时影响而提前返回")
	case <-time.After(40 * time.Millisecond):
	}

	// 模拟旧 run() 较晚完成最后一个文件累积后退出。
	r.recordedFilesMu.Lock()
	r.recordedFiles = append(r.recordedFiles, notify.RecordingFileDetail{Name: "late-segment.flv", Size: 1024})
	r.recordedFilesMu.Unlock()
	close(r.done)

	select {
	case files := <-resultCh:
		require.Len(t, files, 1)
		assert.Equal(t, "late-segment.flv", files[0].Name)
	case <-time.After(time.Second):
		t.Fatal("r.done 关闭后 CloseForRestart 未及时返回")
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

func TestTryRecordStopsBeforeCreatingInvalidOutputPath(t *testing.T) {
	previousConfig := configs.GetCurrentConfig()
	previousValidator := validateOutputFilePath
	previousMkdir := mkdir
	previousBililiveAvailable := isBililiveRecorderAvailable
	cfg := configs.NewConfig()
	cfg.OutputTmpl = `recording.flv`
	cfg.Feature.DownloaderType = configs.DownloaderBililiveRecorder
	configs.SetCurrentConfig(cfg)

	mkdirCalled := false
	validatedPath := ""
	validateOutputFilePath = func(path string) error {
		validatedPath = path
		return errors.New("输出文件完整路径过长")
	}
	mkdir = func(string) error {
		mkdirCalled = true
		return nil
	}
	isBililiveRecorderAvailable = func() bool {
		return true
	}
	t.Cleanup(func() {
		configs.SetCurrentConfig(previousConfig)
		validateOutputFilePath = previousValidator
		mkdir = previousMkdir
		isBililiveRecorderAvailable = previousBililiveAvailable
	})

	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	streamURL := &url.URL{Scheme: "https", Host: "example.com", Path: "/stream.flv"}

	l.EXPECT().GetRawUrl().Return("https://example.com/room").AnyTimes()
	l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{Url: streamURL}}, nil).Times(2)
	l.EXPECT().GetLogger().Return(logger).AnyTimes()

	cache := simplecache.New[live.Live, *live.Info]()
	cache.Set(l, &live.Info{Live: l, AudioOnly: true})
	r := &recorder{Live: l, cache: cache, parserLock: new(sync.RWMutex)}

	r.tryRecord(context.Background())
	r.tryRecord(context.Background())

	if mkdirCalled {
		t.Fatal("路径校验失败后不应创建输出目录")
	}
	if !strings.HasSuffix(validatedPath, "recording_PART000.aac") {
		t.Fatalf("应校验最终扩展名和 BililiveRecorder 分段后缀，实际路径为 %s", validatedPath)
	}
	logs := logger.GetLogs()
	if !strings.Contains(logs, "输出文件路径不兼容 Windows，已取消本次录制") {
		t.Fatalf("未记录路径校验失败日志: %s", logs)
	}
	if !strings.Contains(logs, "输出文件完整路径过长") {
		t.Fatalf("日志未保留路径校验错误: %s", logs)
	}
	if count := strings.Count(logs, "输出文件路径不兼容 Windows，已取消本次录制"); count != 1 {
		t.Fatalf("相同永久错误应只记录一次 Error，实际记录 %d 次: %s", count, logs)
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("获取录制状态失败: %v", err)
	}
	if status["recording_error"] != "输出文件完整路径过长" {
		t.Fatalf("前端状态未包含路径错误: %#v", status)
	}
}

func TestTryRecordValidationMatchesEffectiveParserAndPostProcessing(t *testing.T) {
	tests := []struct {
		name              string
		downloaderType    configs.DownloaderType
		bililiveAvailable bool
		fixFlvAtFirst     bool
		convertToMp4      bool
		burnSubtitles     bool
		saveCover         bool
		danmakuEnable     bool
		customCommandline string
		streamURL         string
		streamFormat      string
		audioOnly         bool
		wantSuffixes      []string
	}{
		{
			name:              "录播姬生效且启用默认FLV修复时校验分段与修复双重后缀",
			downloaderType:    configs.DownloaderBililiveRecorder,
			bililiveAvailable: true,
			fixFlvAtFirst:     true,
			streamURL:         "https://example.com/stream.flv",
			wantSuffixes:      []string{"recording_PART000.flv", "recording_PART000.fix_p001.flv"},
		},
		{
			name:              "配置录播姬但工具不可用回退FFmpeg时不追加PART000但保留修复后缀",
			downloaderType:    configs.DownloaderBililiveRecorder,
			bililiveAvailable: false,
			fixFlvAtFirst:     true,
			streamURL:         "https://example.com/stream.flv",
			wantSuffixes:      []string{"recording.flv", "recording.fix_p001.flv"},
		},
		{
			name:              "配置录播姬但遇到HLS流回退FFmpeg且启用ConvertToMp4时校验MP4转换临时文件",
			downloaderType:    configs.DownloaderBililiveRecorder,
			bililiveAvailable: true,
			fixFlvAtFirst:     true,
			convertToMp4:      true,
			streamURL:         "https://example.com/live.m3u8",
			wantSuffixes:      []string{"recording.ts", ".converting_recording.mp4"},
		},
		{
			name:              "FFmpeg下载FLV且禁用FixFlvAtFirst时仅校验原始路径",
			downloaderType:    configs.DownloaderFFmpeg,
			bililiveAvailable: false,
			fixFlvAtFirst:     false,
			streamURL:         "https://example.com/stream.flv",
			wantSuffixes:      []string{"recording.flv"},
		},
		{
			name:              "配置自定义后处理命令时不走Pipeline修复或转码",
			downloaderType:    configs.DownloaderFFmpeg,
			bililiveAvailable: false,
			fixFlvAtFirst:     true,
			convertToMp4:      true,
			customCommandline: "echo {{ .FileName }}",
			streamURL:         "https://example.com/stream.flv",
			wantSuffixes:      []string{"recording.flv"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previousConfig := configs.GetCurrentConfig()
			previousValidator := validateOutputFilePath
			previousMkdir := mkdir
			previousBililiveAvailable := isBililiveRecorderAvailable

			cfg := configs.NewConfig()
			cfg.OutputTmpl = `recording.flv`
			cfg.Feature.DownloaderType = tt.downloaderType
			cfg.OnRecordFinished.FixFlvAtFirst = tt.fixFlvAtFirst
			cfg.OnRecordFinished.ConvertToMp4 = tt.convertToMp4
			cfg.OnRecordFinished.BurnSubtitles = tt.burnSubtitles
			cfg.OnRecordFinished.SaveCover = tt.saveCover
			cfg.OnRecordFinished.CustomCommandline = tt.customCommandline
			cfg.DanmakuEnable = tt.danmakuEnable
			configs.SetCurrentConfig(cfg)

			var validatedPaths []string
			mkdirCalled := false
			validateOutputFilePath = func(path string) error {
				validatedPaths = append(validatedPaths, path)
				if len(validatedPaths) == len(tt.wantSuffixes) {
					return errors.New("模拟最后候选路径校验拦截")
				}
				return nil
			}
			mkdir = func(string) error {
				mkdirCalled = true
				return nil
			}
			isBililiveRecorderAvailable = func() bool {
				return tt.bililiveAvailable
			}
			t.Cleanup(func() {
				configs.SetCurrentConfig(previousConfig)
				validateOutputFilePath = previousValidator
				mkdir = previousMkdir
				isBililiveRecorderAvailable = previousBililiveAvailable
			})

			ctrl := gomock.NewController(t)
			l := livemock.NewMockLive(ctrl)
			logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
			parsedURL, err := url.Parse(tt.streamURL)
			if err != nil {
				t.Fatalf("解析流地址失败: %v", err)
			}

			l.EXPECT().GetRawUrl().Return("https://example.com/room").AnyTimes()
			l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{Url: parsedURL, Format: tt.streamFormat}}, nil)
			l.EXPECT().GetLogger().Return(logger).AnyTimes()

			cache := simplecache.New[live.Live, *live.Info]()
			cache.Set(l, &live.Info{Live: l, AudioOnly: tt.audioOnly})
			r := &recorder{Live: l, cache: cache, parserLock: new(sync.RWMutex)}

			r.tryRecord(context.Background())

			if mkdirCalled {
				t.Fatal("路径校验失败后不应创建输出目录")
			}
			if len(validatedPaths) != len(tt.wantSuffixes) {
				t.Fatalf("校验候选路径数量期望 %d（%v），实际为 %d（%v）", len(tt.wantSuffixes), tt.wantSuffixes, len(validatedPaths), validatedPaths)
			}
			for i, wantSuffix := range tt.wantSuffixes {
				if !strings.HasSuffix(validatedPaths[i], wantSuffix) {
					t.Fatalf("第 %d 条待校验路径期望以后缀 %q 结尾，实际为 %q", i, wantSuffix, validatedPaths[i])
				}
			}
		})
	}
}

func TestCandidateOutputFilePathsForValidation(t *testing.T) {
	tests := []struct {
		name             string
		fileName         string
		effectiveParser  string
		onRecordFinished configs.OnRecordFinished
		danmakuEnable    bool
		want             []string
	}{
		{
			name:             "FFmpeg 默认开启 FixFlvAtFirst 预留 fix_p001 后缀",
			fileName:         "/out/recording.flv",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: true},
			want:             []string{"/out/recording.flv", "/out/recording.fix_p001.flv"},
		},
		{
			name:             "Native 关闭 FixFlvAtFirst 保持原始路径",
			fileName:         "/out/recording.flv",
			effectiveParser:  flv.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: false},
			want:             []string{"/out/recording.flv"},
		},
		{
			name:             "录播姬开启 FixFlvAtFirst 同时预留 PART000 与 fix_p001",
			fileName:         "/out/recording.flv",
			effectiveParser:  bililive_recorder.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: true},
			want:             []string{"/out/recording_PART000.flv", "/out/recording_PART000.fix_p001.flv"},
		},
		{
			name:             "录播姬关闭 FixFlvAtFirst 仅预留 PART000",
			fileName:         "/out/recording.flv",
			effectiveParser:  bililive_recorder.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: false},
			want:             []string{"/out/recording_PART000.flv"},
		},
		{
			name:             "HLS 启用 ConvertToMp4 校验 .converting_ 临时路径",
			fileName:         "/out/recording.ts",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: true, ConvertToMp4: true},
			want:             []string{"/out/recording.ts", "/out/.converting_recording.mp4"},
		},
		{
			name:             "FLV 同时启用 FixFlvAtFirst 与 ConvertToMp4 覆盖修复与多段转码临时路径",
			fileName:         "/out/recording.flv",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: true, ConvertToMp4: true},
			want:             []string{"/out/recording.flv", "/out/recording.fix_p001.flv", "/out/.converting_recording001.mp4"},
		},
		{
			name:             "HLS 启用弹幕、转码、烧录与封面提取覆盖全部内置产物",
			fileName:         "/out/recording.ts",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{ConvertToMp4: true, BurnSubtitles: true, SaveCover: true},
			danmakuEnable:    true,
			want: []string{
				"/out/recording.ts",
				"/out/recording.ass",
				"/out/.converting_recording.mp4",
				"/out/.burning_recording.mkv",
				"/out/recording.jpg",
			},
		},
		{
			name:             "MKV 输入启用字幕烧录覆盖 .burning_*.burned.mkv",
			fileName:         "/out/recording.mkv",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{BurnSubtitles: true},
			want:             []string{"/out/recording.mkv", "/out/.burning_recording.burned.mkv"},
		},
		{
			name:             "配置自定义命令行时不预留内置 Pipeline 产物路径",
			fileName:         "/out/recording.flv",
			effectiveParser:  ffmpeg.Name,
			onRecordFinished: configs.OnRecordFinished{FixFlvAtFirst: true, ConvertToMp4: true, CustomCommandline: "echo ok"},
			want:             []string{"/out/recording.flv"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := candidateOutputFilePathsForValidation(tt.fileName, tt.effectiveParser, tt.onRecordFinished, tt.danmakuEnable)
			if len(got) != len(tt.want) {
				t.Fatalf("候选校验路径数量期望 %d（%v），实际为 %d（%v）", len(tt.want), tt.want, len(got), got)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("第 %d 条候选校验路径期望 %q，实际为 %q", i, tt.want[i], got[i])
				}
			}
		})
	}
}

func TestReplaceFileExtUsesFinalExtension(t *testing.T) {
	tests := []struct {
		name      string
		fileName  string
		extension string
		want      string
	}{
		{name: "FLV 转 TS", fileName: "recording.flv", extension: ".ts", want: "recording.ts"},
		{name: "短扩展名转 AAC", fileName: "recording.x", extension: ".aac", want: "recording.aac"},
		{name: "无扩展名追加 AAC", fileName: "recording", extension: ".aac", want: "recording.aac"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := replaceFileExt(tt.fileName, tt.extension); got != tt.want {
				t.Fatalf("替换扩展名结果期望 %q，实际为 %q", tt.want, got)
			}
		})
	}
}

func TestBililiveRecorderPart0FileName(t *testing.T) {
	got := bililiveRecorderPart0FileName("recording.flv")
	if got != "recording_PART000.flv" {
		t.Fatalf("首个分段文件名期望 recording_PART000.flv，实际为 %s", got)
	}
}

func TestFixFlvOutputFileName(t *testing.T) {
	got := fixFlvOutputFileName("recording.flv")
	if got != "recording.fix_p001.flv" {
		t.Fatalf("FLV 修复产物文件名期望 recording.fix_p001.flv，实际为 %s", got)
	}
}

func TestRecordingErrorState(t *testing.T) {
	r := &recorder{}
	err := errors.New("路径过长")
	if !r.setRecordingError(err) {
		t.Fatal("首次设置录制错误应报告状态变化")
	}
	if r.setRecordingError(err) {
		t.Fatal("重复设置相同录制错误不应报告状态变化")
	}
	if got := r.RecordingError(); got != err.Error() {
		t.Fatalf("录制错误期望 %q，实际为 %q", err, got)
	}
	r.clearRecordingError()
	if got := r.RecordingError(); got != "" {
		t.Fatalf("清除后录制错误应为空，实际为 %q", got)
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

type stubDanmakuRecorder struct {
	outputFile string
	stopped    bool
}

func (s *stubDanmakuRecorder) Start(context.Context) error                           { return nil }
func (s *stubDanmakuRecorder) Stop()                                                 { s.stopped = true }
func (s *stubDanmakuRecorder) OutputFile() string                                    { return s.outputFile }
func (s *stubDanmakuRecorder) GetCount() int                                         { return 0 }
func (s *stubDanmakuRecorder) IsRunning() bool                                       { return !s.stopped }
func (s *stubDanmakuRecorder) GetStatus() map[string]interface{}                     { return nil }
func (s *stubDanmakuRecorder) SetBroadcastCallback(danmaku.DanmakuBroadcastCallback) {}

func TestStartDanmakuRecorderOutputPath(t *testing.T) {
	for _, tc := range []struct{ video, ass string }{
		{"recording", "recording.ass"},
		{filepath.Join("v1.0", "recording"), filepath.Join("v1.0", "recording.ass")},
		{"recording.01", "recording.01.ass"},
		{"live.2023.10.01", "live.2023.10.01.ass"},
		{"recording.01.flv", "recording.01.ass"},
	} {
		t.Run(tc.video, func(t *testing.T) {
			l := livemock.NewMockLive(gomock.NewController(t))
			l.EXPECT().GetOptions().Return(nil).AnyTimes()
			l.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()
			l.EXPECT().GetRawUrl().Return("https://live.douyin.com/123").AnyTimes()
			l.EXPECT().GetLiveId().Return(types.LiveID("douyin-test")).AnyTimes()
			r := &recorder{Live: l}
			r.startDanmakuRecorder(t.Context(), tc.video, "抖音", configs.ResolvedConfig{},
				func(_, _, file string, _ configs.DanmakuConfig, _ *logrus.Entry) danmakuRecorder {
					return &stubDanmakuRecorder{outputFile: file}
				})
			require.NotNil(t, r.danmakuRec)
			require.Equal(t, tc.ass, r.danmakuRec.OutputFile())
		})
	}
}

func TestDanmakuWithExtensionlessRecording(t *testing.T) {
	for _, name := range []string{"clip", "clip.01", "live.2023.10.01"} {
		t.Run(name, func(t *testing.T) {
			video := filepath.Join(t.TempDir(), name)
			ass := video + ".ass"
			require.NoError(t, os.WriteFile(video, []byte("FLV"), 0o600))
			require.NoError(t, os.WriteFile(ass, []byte("[Script Info]"), 0o600))
			cleanupOrphanedDanmakuFiles(ass)
			require.FileExists(t, ass, "快速断流时应保留已有录制的弹幕")

			files := []notify.RecordingFileDetail{{Name: name}, {Name: name + ".ass"}}
			assert.Equal(t, files, filterOrphanedAssFromDetails(files))
			assert.Empty(t, filterOrphanedAssFromDetails(files[1:]))

			require.NoError(t, os.Remove(video))
			require.NoError(t, os.Mkdir(video, 0o700))
			cleanupOrphanedDanmakuFiles(ass)
			assert.NoFileExists(t, ass, "同名目录不能当作录制文件")
		})
	}
}

func TestFilterOrphanedAssFromDetailsCase(t *testing.T) {
	for _, name := range []string{"CLIP.01.flv", "CLIP.01", "CLIP.01.MKV"} {
		t.Run(name, func(t *testing.T) {
			video := notify.RecordingFileDetail{Name: name, Size: 1024, Uploaded: true}
			subtitle := notify.RecordingFileDetail{Name: "clip.01.Ass", Size: 128}
			files := []notify.RecordingFileDetail{
				subtitle, {Name: "clip.02.ass"}, video, {Name: "clip.ASS"},
			}
			// 视频可能已经上传。保留匹配字幕的原始写法、元数据和顺序，不能串到别的编号。
			assert.Equal(t, []notify.RecordingFileDetail{subtitle, video}, filterOrphanedAssFromDetails(files))
		})
	}
}

func TestDanmakuCleanupCase(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "CLIP.01")
	ass := filepath.Join(dir, "clip.01.ass")
	require.NoError(t, os.WriteFile(video, []byte("FLV"), 0o600))
	require.NoError(t, os.WriteFile(ass, nil, 0o600))
	_, err := os.Stat(filepath.Join(dir, "clip.01"))
	require.True(t, err == nil || os.IsNotExist(err))

	cleanupOrphanedDanmakuFiles(ass)
	if err == nil {
		require.FileExists(t, ass, "该目录里大小写不同的名称指向同一录制")
		require.NoError(t, os.Remove(video))
		cleanupOrphanedDanmakuFiles(video + ".ass")
	}
	require.NoFileExists(t, ass)
}

func TestDanmakuRejectsUnrelatedFiles(t *testing.T) {
	for _, tc := range []struct{ name, ass string }{
		{"clip.txt", "clip.txt.ass"},
		{"clip.jpg", "clip.jpg.ass"},
		{"clip.02", "clip.01.ass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			name, ass := tc.name, tc.ass
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ass), nil, 0o600))
			cleanupOrphanedDanmakuFiles(filepath.Join(dir, ass))
			assert.NoFileExists(t, filepath.Join(dir, ass))
			files := []notify.RecordingFileDetail{{Name: name}, {Name: ass}}
			assert.Equal(t, files[:1], filterOrphanedAssFromDetails(files))
		})
	}
}

type huyaLiveWithUID struct {
	live.Live
	uid string
}

func (l huyaLiveWithUID) GetRoomID() string { return l.uid }

func TestHuyaDanmakuRetryClearsPreviousFile(t *testing.T) {
	for _, tc := range []struct{ name, uid string }{
		{"取流结果没有主播 UID", ""},
		{"字幕目录不存在", "12345678901"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := livemock.NewMockLive(gomock.NewController(t))
			l.EXPECT().GetOptions().Return(nil).AnyTimes()
			l.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()
			l.EXPECT().GetRawUrl().Return("https://www.huya.com/999").AnyTimes()
			l.EXPECT().GetLiveId().Return(types.LiveID("huya-test")).AnyTimes()
			old := &stubDanmakuRecorder{outputFile: "previous.ass"}
			r := &recorder{Live: huyaLiveWithUID{l, tc.uid}, danmakuRec: old}
			output := filepath.Join(t.TempDir(), "missing", "next.flv")
			r.startDanmakuRecorder(t.Context(), output, "虎牙", configs.ResolvedConfig{},
				func(uid, _, assFile string, cfg configs.DanmakuConfig, logger *logrus.Entry) danmakuRecorder {
					require.NotEmpty(t, tc.uid)
					require.Equal(t, tc.uid, uid)
					return danmaku.NewHuyaDanmakuRecorder(uid, assFile, cfg, logger)
				})
			require.Nil(t, r.danmakuRec, "本次拉流不能再次使用上一段字幕")
			require.True(t, old.stopped)
		})
	}
}

func setupTryRecordCleanupTest(
	t *testing.T,
	parseFn func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error,
) (*recorder, *stubDanmakuRecorder, string, string) {
	t.Helper()

	prevCfg := configs.GetCurrentConfig()
	outDir := t.TempDir()
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg")
	if err := os.WriteFile(fakeFFmpeg, []byte("stub"), 0o755); err != nil {
		t.Fatalf("创建占位 FFmpeg 文件失败: %v", err)
	}
	cfg := configs.NewConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "session.flv"
	cfg.FfmpegPath = fakeFFmpeg
	cfg.DanmakuEnable = true
	cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
	cfg.OnRecordFinished.FixFlvAtFirst = false
	cfg.OnRecordFinished.ConvertToMp4 = false
	configs.SetCurrentConfig(cfg)
	t.Cleanup(func() {
		configs.SetCurrentConfig(prevCfg)
	})

	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	streamURL := &url.URL{Scheme: "https", Host: "example.com", Path: "/live/stream"}

	l.EXPECT().GetRawUrl().Return("https://example.com/room/1").AnyTimes()
	l.EXPECT().GetLogger().Return(logger).AnyTimes()
	l.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	l.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	l.EXPECT().GetLiveId().Return(types.LiveID("cleanup-test")).AnyTimes()
	l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: "custom",
	}}, nil)

	mockParser := parsermock.NewMockParser(ctrl)
	mockParser.EXPECT().
		ParseLiveStream(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(parseFn)

	origNewParser := newParser
	newParser = func(u *url.URL, downloaderType configs.DownloaderType, parserCfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		return mockParser, nil
	}
	t.Cleanup(func() {
		newParser = origNewParser
	})

	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(l, &live.Info{Live: l, HostName: "测试主播", RoomName: "测试房间"})

	rec, err := NewRecorder(ctx, l)
	if err != nil {
		t.Fatalf("创建 recorder 失败: %v", err)
	}
	r := rec.(*recorder)

	videoFile := filepath.Join(outDir, "session.flv")
	assFile := filepath.Join(outDir, "session.ass")
	dmRec := &stubDanmakuRecorder{outputFile: assFile}
	r.danmakuRec = dmRec

	return r, dmRec, videoFile, assFile
}

func TestCleanupOrder_EmptyVideoMustBeRemovedBeforeOrphanedDanmaku(t *testing.T) {
	dir := t.TempDir()
	videoFile := filepath.Join(dir, "clip.flv")
	assFile := filepath.Join(dir, "clip.ass")

	if err := os.WriteFile(videoFile, nil, 0o644); err != nil {
		t.Fatalf("创建 0 字节视频文件失败: %v", err)
	}
	if err := os.WriteFile(assFile, []byte("[Script Info]\n"), 0o644); err != nil {
		t.Fatalf("创建弹幕文件失败: %v", err)
	}

	// 若未先清理 0 字节视频文件，cleanupOrphanedDanmakuFiles 会把 0 字节视频误判为存在对应视频，从而残留孤立弹幕。
	cleanupOrphanedDanmakuFiles(assFile)
	if _, err := os.Stat(assFile); err != nil {
		t.Fatalf("存在 0 字节视频文件时，单独调用 cleanupOrphanedDanmakuFiles 预期仍会保留弹幕文件: %v", err)
	}

	// 按正确顺序先删 0 字节视频文件再清理孤立弹幕，两者应均被删除。
	removeEmptyFile(videoFile)
	cleanupOrphanedDanmakuFiles(assFile)
	if _, err := os.Stat(videoFile); !os.IsNotExist(err) {
		t.Fatalf("0 字节视频文件应已被删除，实际 err=%v", err)
	}
	if _, err := os.Stat(assFile); !os.IsNotExist(err) {
		t.Fatalf("孤立弹幕文件应已被删除，实际 err=%v", err)
	}
}

func TestTryRecordParseError_RemovesEmptyVideoBeforeOrphanedDanmaku(t *testing.T) {
	var createdAss string
	r, dmRec, videoFile, assFile := setupTryRecordCleanupTest(t, func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatalf("创建 0 字节输出文件失败: %v", err)
		}
		createdAss = replaceFileExt(file, ".ass")
		if err := os.WriteFile(createdAss, []byte("[Script Info]\n"), 0o644); err != nil {
			t.Fatalf("创建测试弹幕文件失败: %v", err)
		}
		return errors.New("exit status 1")
	})

	inst := &instance.Instance{Cache: r.cache}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	r.tryRecord(ctx)

	if !dmRec.stopped {
		t.Fatal("ParseLiveStream 报错后应停止弹幕录制器")
	}
	if _, err := os.Stat(videoFile); !os.IsNotExist(err) {
		t.Fatalf("ParseLiveStream 失败产生的 0 字节视频文件应被删除，实际 err=%v", err)
	}
	if _, err := os.Stat(assFile); !os.IsNotExist(err) {
		t.Fatalf("0 字节视频被清理后，对应的孤立弹幕文件应被同步清理，实际 err=%v", err)
	}
	if len(r.recordedFiles) != 0 {
		t.Fatalf("失败路径不应累积任何录制文件，实际: %+v", r.recordedFiles)
	}
}

func TestTryRecordParseError_KeepsNonEmptyVideoAndDanmaku(t *testing.T) {
	videoPayload := []byte("non-empty-flv-payload")
	assPayload := []byte("[Script Info]\nTitle: test\n")

	r, dmRec, videoFile, assFile := setupTryRecordCleanupTest(t, func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error {
		if err := os.WriteFile(file, videoPayload, 0o644); err != nil {
			t.Fatalf("写入非空视频文件失败: %v", err)
		}
		if err := os.WriteFile(replaceFileExt(file, ".ass"), assPayload, 0o644); err != nil {
			t.Fatalf("写入弹幕文件失败: %v", err)
		}
		return errors.New("unexpected EOF")
	})

	inst := &instance.Instance{Cache: r.cache}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	r.tryRecord(ctx)

	if !dmRec.stopped {
		t.Fatal("ParseLiveStream 报错后应停止弹幕录制器")
	}
	gotVideo, err := os.ReadFile(videoFile)
	if err != nil {
		t.Fatalf("有内容的视频文件不应被删除: %v", err)
	}
	if string(gotVideo) != string(videoPayload) {
		t.Fatalf("视频文件内容被意外改动: 得到 %q, 期望 %q", gotVideo, videoPayload)
	}
	gotAss, err := os.ReadFile(assFile)
	if err != nil {
		t.Fatalf("存在非空视频文件时，对应弹幕文件不应被误删: %v", err)
	}
	if string(gotAss) != string(assPayload) {
		t.Fatalf("弹幕文件内容被意外改动: 得到 %q, 期望 %q", gotAss, assPayload)
	}
}

func TestTryRecordNormalFinish_RemovesEmptyVideoAndKeepsNonEmptyFiles(t *testing.T) {
	t.Run("正常结束保留非空视频与弹幕", func(t *testing.T) {
		videoPayload := []byte("valid-recorded-video")
		assPayload := []byte("[Script Info]\n")

		r, dmRec, videoFile, assFile := setupTryRecordCleanupTest(t, func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error {
			if err := os.WriteFile(file, videoPayload, 0o644); err != nil {
				t.Fatalf("写入视频文件失败: %v", err)
			}
			if err := os.WriteFile(replaceFileExt(file, ".ass"), assPayload, 0o644); err != nil {
				t.Fatalf("写入弹幕文件失败: %v", err)
			}
			return nil
		})

		inst := &instance.Instance{Cache: r.cache}
		ctx := context.WithValue(context.Background(), instance.Key, inst)
		r.tryRecord(ctx)

		if !dmRec.stopped {
			t.Fatal("正常录制结束后应停止弹幕录制器")
		}
		if _, err := os.Stat(videoFile); err != nil {
			t.Fatalf("正常录制的非空视频文件应保留: %v", err)
		}
		if _, err := os.Stat(assFile); err != nil {
			t.Fatalf("正常录制的弹幕文件应保留: %v", err)
		}
		if len(r.recordedFiles) != 2 {
			t.Fatalf("期望累积视频与弹幕共 2 个文件，实际 %+v", r.recordedFiles)
		}
	})

	t.Run("正常结束仍清理 0 字节视频文件", func(t *testing.T) {
		r, _, videoFile, _ := setupTryRecordCleanupTest(t, func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error {
			return os.WriteFile(file, nil, 0o644)
		})

		inst := &instance.Instance{Cache: r.cache}
		ctx := context.WithValue(context.Background(), instance.Key, inst)
		r.tryRecord(ctx)

		if _, err := os.Stat(videoFile); !os.IsNotExist(err) {
			t.Fatalf("正常结束产生的 0 字节视频文件应被清理，实际 err=%v", err)
		}
		if len(r.recordedFiles) != 0 {
			t.Fatalf("0 字节视频文件不应被累积，实际 %+v", r.recordedFiles)
		}
	})
}
