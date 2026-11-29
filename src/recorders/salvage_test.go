package recorders

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/notify"
	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/parser"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/pkg/utils"
	"github.com/bililive-go/bililive-go/src/recorders/danmaku"
	"github.com/bililive-go/bililive-go/src/tools"
	"github.com/bililive-go/bililive-go/src/types"
)

type stubSalvageParser struct {
	parseFn func(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error
	stopFn  func() error
}

func (p *stubSalvageParser) ParseLiveStream(ctx context.Context, streamInfo *live.StreamUrlInfo, l live.Live, file string) error {
	if p.parseFn != nil {
		return p.parseFn(ctx, streamInfo, l, file)
	}
	return nil
}

func (p *stubSalvageParser) Stop() error {
	if p.stopFn != nil {
		return p.stopFn()
	}
	return nil
}

type salvageStubDanmakuRecorder struct {
	outputFile string
	stopped    bool
	mu         sync.Mutex
}

func (d *salvageStubDanmakuRecorder) Start(context.Context) error                           { return nil }
func (d *salvageStubDanmakuRecorder) Stop()                                                 { d.mu.Lock(); d.stopped = true; d.mu.Unlock() }
func (d *salvageStubDanmakuRecorder) OutputFile() string                                    { return d.outputFile }
func (d *salvageStubDanmakuRecorder) GetCount() int                                         { return 1 }
func (d *salvageStubDanmakuRecorder) IsRunning() bool                                       { return false }
func (d *salvageStubDanmakuRecorder) GetStatus() map[string]interface{}                     { return nil }
func (d *salvageStubDanmakuRecorder) SetBroadcastCallback(danmaku.DanmakuBroadcastCallback) {}

func newSalvageTestEnv(t *testing.T, ctx context.Context, rawURL string, streamFormat string) (*recorder, *instance.Instance, *livelogger.LiveLogger, context.Context) {
	t.Helper()
	ctrl := gomock.NewController(t)
	l := livemock.NewMockLive(ctrl)
	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	streamURL, err := url.Parse("http://127.0.0.1/stream.flv")
	if err != nil {
		t.Fatal(err)
	}
	l.EXPECT().GetLiveId().Return(types.LiveID("salvage-live")).AnyTimes()
	l.EXPECT().GetRawUrl().Return(rawURL).AnyTimes()
	l.EXPECT().GetLogger().Return(logger).AnyTimes()
	l.EXPECT().GetPlatformCNName().Return("本地测试").AnyTimes()
	l.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	l.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: streamFormat,
	}}, nil).AnyTimes()

	inst := &instance.Instance{
		Cache: simplecache.New[live.Live, *live.Info](),
	}
	ctx = context.WithValue(ctx, instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(l, &live.Info{Live: l, HostName: "测试主播", RoomName: "测试房间"})

	rec, err := NewRecorder(ctx, l)
	if err != nil {
		t.Fatalf("NewRecorder 失败: %v", err)
	}
	return rec.(*recorder), inst, logger, ctx
}

func swapNewParser(t *testing.T, p parser.Parser) {
	t.Helper()
	orig := newParser
	newParser = func(*url.URL, configs.DownloaderType, map[string]string, *livelogger.LiveLogger) (parser.Parser, error) {
		return p, nil
	}
	t.Cleanup(func() { newParser = orig })
}

func waitForFileContent(t *testing.T, path string, want string, timeout time.Duration) (string, error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastContent string
	var lastErr error
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			lastContent = string(data)
			if lastContent == want {
				return lastContent, nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lastContent != "" {
		return lastContent, nil
	}
	return "", lastErr
}

func createFakeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("创建假可执行文件失败: %v", err)
	}
	return path
}

func TestTryRecordSalvage_UserStoppedRegularFLVAndDanmaku(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()

	outDir := t.TempDir()
	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "recording.flv"
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.FixFlvAtFirst = true

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	r, inst, logger, ctx := newSalvageTestEnv(t, rootCtx, "https://example.com/room-regular", "flv")

	store := pipeline.NewMemoryStore()
	pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
	t.Cleanup(func() { pm.Close(context.Background()) })
	inst.PipelineManager = pm

	assPath := filepath.Join(outDir, "recording.ass")
	dmStub := &salvageStubDanmakuRecorder{outputFile: assPath}

	swapNewParser(t, &stubSalvageParser{
		parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
			if err := os.WriteFile(file, []byte("FLV_PARTIAL_DATA"), 0644); err != nil {
				return err
			}
			if err := os.WriteFile(assPath, []byte("[Script Info]\nDialogue: test\n"), 0644); err != nil {
				return err
			}
			r.currentFileLock.Lock()
			r.danmakuRec = dmStub
			r.currentFileLock.Unlock()
			// 模拟收到 LiveEnd/Close 主动停止并强制终止 FFmpeg
			close(r.stop)
			return errors.New("signal: killed")
		},
	})

	r.tryRecord(ctx)

	tasks, err := store.ListTasks(context.Background(), pipeline.TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("主动停止挽救应入队 1 个 Pipeline 任务，实际 %d", len(tasks))
	}
	if len(tasks[0].InitialFiles) != 1 || tasks[0].InitialFiles[0].Path != filepath.Join(outDir, "recording.flv") {
		t.Fatalf("入队文件不符合预期: %+v", tasks[0].InitialFiles)
	}

	// 即使录制时间短于 5s，挽救路径也不应误删弹幕文件，且必须累积到 recordedFiles
	if _, err := os.Stat(assPath); err != nil {
		t.Fatalf("挽救路径不应删除非空弹幕文件: %v", err)
	}
	r.recordedFilesMu.Lock()
	recorded := append([]notify.RecordingFileDetail(nil), r.recordedFiles...)
	r.recordedFilesMu.Unlock()
	foundVideo, foundAss := false, false
	for _, f := range recorded {
		if f.Name == "recording.flv" && f.Size > 0 {
			foundVideo = true
		}
		if f.Name == "recording.ass" && f.Size > 0 {
			foundAss = true
		}
	}
	if !foundVideo || !foundAss {
		t.Fatalf("recordedFiles 应同时包含视频和弹幕文件，实际: %+v", recorded)
	}

	logs := logger.GetLogs()
	if strings.Contains(logs, "failed to parse live stream") {
		t.Fatalf("主动停止挽救路径不应输出 Error 级别的 failed to parse live stream 日志: %s", logs)
	}
	if !strings.Contains(logs, "尝试对已写入的部分文件进行后处理") || !strings.Contains(logs, "signal: killed") {
		t.Fatalf("挽救 Warn 日志应包含原因与原始错误: %s", logs)
	}
}

func TestTryRecordSalvage_BililiveRecorderPartFiles(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()

	outDir := t.TempDir()
	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "recording.flv"
	cfg.Feature.DownloaderType = configs.DownloaderBililiveRecorder
	cfg.OnRecordFinished.FixFlvAtFirst = true
	// 防止 resolveParserName 回退到 ffmpeg 时前置检查失败
	cfg.FfmpegPath = createFakeExecutable(t, t.TempDir(), "ffmpeg")

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	r, inst, logger, ctx := newSalvageTestEnv(t, rootCtx, "https://example.com/room-brec", "flv")

	store := pipeline.NewMemoryStore()
	pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
	t.Cleanup(func() { pm.Close(context.Background()) })
	inst.PipelineManager = pm

	part0 := filepath.Join(outDir, "recording_PART000.flv")
	part1Empty := filepath.Join(outDir, "recording_PART001.flv")

	swapNewParser(t, &stubSalvageParser{
		parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, _ string) error {
			// 录播姬输出 *_PART000.flv，不生成原始 fileName（recording.flv）
			if err := os.WriteFile(part0, []byte("BREC_PART0_DATA"), 0644); err != nil {
				return err
			}
			// 同时模拟一个 0 字节的空分段文件
			if err := os.WriteFile(part1Empty, nil, 0644); err != nil {
				return err
			}
			close(r.stop)
			return errors.New("exit status 1")
		},
	})

	r.tryRecord(ctx)

	if _, err := os.Stat(part1Empty); !os.IsNotExist(err) {
		t.Fatalf("0 字节录播姬分段文件应被清理，但仍存在: %v", err)
	}

	tasks, err := store.ListTasks(context.Background(), pipeline.TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("录播姬非空分段应被挽救并入队 1 个任务，实际 %d", len(tasks))
	}
	if len(tasks[0].InitialFiles) != 1 || tasks[0].InitialFiles[0].Path != part0 {
		t.Fatalf("入队分段文件不符合预期: %+v", tasks[0].InitialFiles)
	}
	if strings.Contains(logger.GetLogs(), "failed to parse live stream") {
		t.Fatalf("主动停止不应输出 failed to parse live stream: %s", logger.GetLogs())
	}
}

func TestTryRecordSalvage_CanceledContextPersistsPendingTaskOnShutdown(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()

	outDir := t.TempDir()
	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "shutdown.flv"
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.FixFlvAtFirst = true

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	dbPath := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := pipeline.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore 失败: %v", err)
	}

	r, inst, logger, ctx := newSalvageTestEnv(t, rootCtx, "https://example.com/room-shutdown", "flv")
	pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
	inst.PipelineManager = pm

	// 创建 RecorderManager 并把真实 recorder 纳入管理，模拟 bililive.go 的完整关闭序列
	rm := NewManager(ctx).(*manager)
	inst.WaitGroup.Add(1) // 匹配 rm.Close 中的 WaitGroup.Done()

	parseStarted := make(chan struct{})
	stopCalled := make(chan struct{})
	swapNewParser(t, &stubSalvageParser{
		parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
			if err := os.WriteFile(file, []byte("FLV_BEFORE_SHUTDOWN"), 0644); err != nil {
				return err
			}
			close(parseStarted)
			<-stopCalled
			// 模拟短延迟后被强杀退出
			time.Sleep(30 * time.Millisecond)
			return errors.New("signal: killed")
		},
		stopFn: func() error {
			select {
			case <-stopCalled:
			default:
				close(stopCalled)
			}
			return nil
		},
	})

	rm.lock.Lock()
	rm.savers[r.Live.GetLiveId()] = r
	rm.lock.Unlock()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}

	select {
	case <-parseStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("等待录制启动超时")
	}

	// 严格复现 bililive.go 关闭顺序：先 rootCancel()，再 RecorderManager.Close()，最后 PipelineManager.Close()
	rootCancel()
	rm.Close(ctx)
	pm.Close(ctx)

	// 重新打开 SQLite 验证挽救任务已成功持久化为 pending（未受 context canceled 影响）
	reopened, err := pipeline.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("重新打开 SQLiteStore 失败: %v", err)
	}
	defer reopened.Close()

	tasks, err := reopened.ListTasks(context.Background(), pipeline.TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("进程关闭挽救路径应成功持久化 1 个任务，实际 %d；日志:\n%s", len(tasks), logger.GetLogs())
	}
	if tasks[0].Status != pipeline.PipelineStatusPending {
		t.Fatalf("关闭期间入队的任务应保持 pending 留待下次启动执行，实际状态: %s", tasks[0].Status)
	}
	if len(tasks[0].InitialFiles) != 1 || tasks[0].InitialFiles[0].Path != filepath.Join(outDir, "shutdown.flv") {
		t.Fatalf("持久化任务文件不符合预期: %+v", tasks[0].InitialFiles)
	}
	if strings.Contains(logger.GetLogs(), "failed to enqueue pipeline task") {
		t.Fatalf("关闭期间入队不应失败: %s", logger.GetLogs())
	}
}

func TestTryRecordSalvage_CloseWaitsForInFlightClosingBarrierOnShutdown(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()

	outDir := t.TempDir()
	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "closing-barrier-shutdown.flv"
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.FixFlvAtFirst = true
	cfg.OnRecordFinished.ConvertToMp4 = true

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	dbPath := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := pipeline.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore 失败: %v", err)
	}

	r, inst, logger, ctx := newSalvageTestEnv(t, rootCtx, "https://example.com/room-closing-barrier", "flv")
	pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
	inst.PipelineManager = pm

	rm := NewManager(ctx).(*manager)
	parseStarted := make(chan struct{})
	stopCalled := make(chan struct{})
	swapNewParser(t, &stubSalvageParser{
		parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
			if err := os.WriteFile(file, []byte("FLV_CLOSING_BARRIER"), 0644); err != nil {
				return err
			}
			close(parseStarted)
			<-stopCalled
			// 模拟 FFmpeg 收到 q 后短延迟再退出
			time.Sleep(80 * time.Millisecond)
			return errors.New("signal: killed")
		},
		stopFn: func() error {
			select {
			case <-stopCalled:
			default:
				close(stopCalled)
			}
			return nil
		},
	})

	rm.lock.Lock()
	rm.savers[r.Live.GetLiveId()] = r
	rm.lock.Unlock()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}

	select {
	case <-parseStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("等待录制启动超时")
	}

	// 复现真实强制热更新关闭序列：
	// ListenerManager.Close() 先派发异步 ListenStop 将 recorder 从 m.savers 移入 m.closing，
	// 随后紧接着调用 RecorderManager.Close() 与 PipelineManager.Close()。
	rootCancel()
	removeDone := make(chan struct{})
	go func() {
		defer close(removeDone)
		_ = rm.removeRecorder(ctx, r.Live.GetLiveId(), recorderRemovalOptions{
			allowClosedListener: true,
		})
	}()

	// 等待 removeRecorder 把 recorder 移入 m.closing
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rm.lock.RLock()
		_, inClosing := rm.closing[r.Live.GetLiveId()]
		rm.lock.RUnlock()
		if inClosing {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rm.Close(ctx)
	pm.Close(ctx)
	<-removeDone

	reopened, err := pipeline.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("重新打开 SQLiteStore 失败: %v", err)
	}
	defer reopened.Close()

	tasks, err := reopened.ListTasks(context.Background(), pipeline.TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("m.closing 收尾中的录制器应在关闭前持久化 1 个挽救任务，实际 %d；日志:\n%s", len(tasks), logger.GetLogs())
	}
	if tasks[0].Status != pipeline.PipelineStatusPending {
		t.Fatalf("任务状态应为 pending，实际 %s", tasks[0].Status)
	}
}

func TestTryRecordSalvage_NoNonEmptyOutputSkipsPostProcessing(t *testing.T) {
	tests := []struct {
		name           string
		downloaderType configs.DownloaderType
		prepareFiles   func(t *testing.T, outDir, file string)
	}{
		{
			name:           "普通模式输出文件不存在",
			downloaderType: configs.DownloaderNative,
			prepareFiles:   func(t *testing.T, outDir, file string) {},
		},
		{
			name:           "普通模式输出文件为0字节",
			downloaderType: configs.DownloaderNative,
			prepareFiles: func(t *testing.T, outDir, file string) {
				if err := os.WriteFile(file, nil, 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "录播姬模式仅存在0字节分段文件",
			downloaderType: configs.DownloaderBililiveRecorder,
			prepareFiles: func(t *testing.T, outDir, _ string) {
				if err := os.WriteFile(filepath.Join(outDir, "empty_PART000.flv"), nil, 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restore := swapTestConfig(t)
			defer restore()

			outDir := t.TempDir()
			cfg := configs.GetCurrentConfig()
			cfg.OutPutPath = outDir
			cfg.OutputTmpl = "empty.flv"
			cfg.Feature.DownloaderType = tt.downloaderType
			cfg.OnRecordFinished.FixFlvAtFirst = true
			if tt.downloaderType == configs.DownloaderBililiveRecorder {
				cfg.FfmpegPath = createFakeExecutable(t, t.TempDir(), "ffmpeg")
			}

			r, inst, logger, ctx := newSalvageTestEnv(t, context.Background(), "https://example.com/room-empty", "flv")
			store := pipeline.NewMemoryStore()
			pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
			t.Cleanup(func() { pm.Close(context.Background()) })
			inst.PipelineManager = pm

			assPath := filepath.Join(outDir, "empty.ass")
			dmStub := &salvageStubDanmakuRecorder{outputFile: assPath}

			swapNewParser(t, &stubSalvageParser{
				parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
					tt.prepareFiles(t, outDir, file)
					if err := os.WriteFile(assPath, []byte("[Script Info]\n"), 0644); err != nil {
						return err
					}
					r.currentFileLock.Lock()
					r.danmakuRec = dmStub
					r.currentFileLock.Unlock()
					close(r.stop)
					return errors.New("signal: killed")
				},
			})

			r.tryRecord(ctx)

			tasks, err := store.ListTasks(context.Background(), pipeline.TaskFilter{})
			if err != nil {
				t.Fatalf("ListTasks 失败: %v", err)
			}
			if len(tasks) != 0 {
				t.Fatalf("无非空输出文件时不应入队 Pipeline，实际入队 %d 个", len(tasks))
			}
			if _, err := os.Stat(assPath); !os.IsNotExist(err) {
				t.Fatalf("无有效视频且快速停止时应清理孤立弹幕文件: %v", err)
			}
			r.recordedFilesMu.Lock()
			recordedLen := len(r.recordedFiles)
			r.recordedFilesMu.Unlock()
			if recordedLen != 0 {
				t.Fatalf("无非空输出时不应累积文件，实际 %d 个", recordedLen)
			}

			logs := logger.GetLogs()
			if strings.Contains(logs, "failed to parse live stream") {
				t.Fatalf("主动停止无输出时不应输出 failed to parse live stream: %s", logs)
			}
			if !strings.Contains(logs, "未产生非空输出文件，跳过后处理") {
				t.Fatalf("应记录跳过后处理日志，实际日志: %s", logs)
			}
		})
	}
}

func TestTryRecordSalvage_NonUserStopErrorDoesNotSalvage(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()

	outDir := t.TempDir()
	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = outDir
	cfg.OutputTmpl = "error.flv"
	cfg.Feature.DownloaderType = configs.DownloaderNative
	cfg.OnRecordFinished.FixFlvAtFirst = true

	r, inst, logger, ctx := newSalvageTestEnv(t, context.Background(), "https://example.com/room-err", "flv")
	store := pipeline.NewMemoryStore()
	pm := pipeline.NewManager(ctx, store, &pipeline.ManagerConfig{MaxConcurrent: 1, PollInterval: time.Hour}, nil)
	t.Cleanup(func() { pm.Close(context.Background()) })
	inst.PipelineManager = pm

	swapNewParser(t, &stubSalvageParser{
		parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
			if err := os.WriteFile(file, []byte("FLV_DATA"), 0644); err != nil {
				return err
			}
			// r.stop 未关闭，代表真正的录制异常
			return errors.New("upstream 502")
		},
	})

	r.tryRecord(ctx)

	tasks, err := store.ListTasks(context.Background(), pipeline.TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("非主动停止异常不应触发挽救入队，实际 %d 个", len(tasks))
	}
	logs := logger.GetLogs()
	if !strings.Contains(logs, "failed to parse live stream") || !strings.Contains(logs, "upstream 502") {
		t.Fatalf("非主动停止异常应继续以 Error 记录 failed to parse live stream: %s", logs)
	}
}

func TestTryRecordSalvage_LegacyCustomCommandFfmpegNotInterruptedByClosedStop(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("该测试使用 sh 验证 legacy custom_commandline 执行")
	}

	prevStatus := tools.GetFFmpegStatus()
	t.Cleanup(func() { tools.ForceFFmpegStatus(prevStatus) })

	t.Run("房间级ffmpeg_path在全局downloading及stop已关闭时直接执行", func(t *testing.T) {
		restore := swapTestConfig(t)
		defer restore()

		outDir := t.TempDir()
		markerFile := filepath.Join(t.TempDir(), "marker.txt")
		roomFFmpeg := createFakeExecutable(t, t.TempDir(), "room-ffmpeg")
		roomURL := "https://example.com/room-legacy-roompath"

		cfg := configs.GetCurrentConfig()
		cfg.OutPutPath = outDir
		cfg.OutputTmpl = "legacy.flv"
		cfg.Feature.DownloaderType = configs.DownloaderNative
		cfg.OnRecordFinished.CustomCommandline = "printf '%s|%s' '{{ .Ffmpeg }}' '{{ .FileName }}' > '" + markerFile + "'"
		cfg.LiveRooms = []configs.LiveRoom{{
			Url: roomURL,
			OverridableConfig: configs.OverridableConfig{
				FfmpegPath: &roomFFmpeg,
			},
		}}

		// 全局 FFmpeg 仍在 downloading，但房间级路径已可用；即使 ctx 已取消也应直接执行
		tools.ForceFFmpegStatus(tools.FFmpegStatus{State: "downloading"})
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		r, _, logger, ctx := newSalvageTestEnv(t, canceledCtx, roomURL, "flv")
		swapNewParser(t, &stubSalvageParser{
			parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
				if err := os.WriteFile(file, []byte("LEGACY_FLV_DATA"), 0644); err != nil {
					return err
				}
				close(r.stop)
				return errors.New("signal: killed")
			},
		})

		r.tryRecord(ctx)

		want := roomFFmpeg + "|" + filepath.Join(outDir, "legacy.flv")
		content, err := waitForFileContent(t, markerFile, want, 2*time.Second)
		if err != nil {
			t.Fatalf("legacy custom_commandline 未执行（日志: %s）: %v", logger.GetLogs(), err)
		}
		if content != want {
			t.Fatalf("custom_commandline 渲染结果不符，期望 %q，实际 %q", want, content)
		}
	})

	t.Run("未配置ffmpeg_path且后台异步下载时不被已关闭的r.stop中断", func(t *testing.T) {
		restore := swapTestConfig(t)
		defer restore()

		// 屏蔽系统 PATH 中的 ffmpeg，强制走等待异步初始化路径
		t.Setenv(utils.EnvIgnoreSystemFFmpeg, "1")

		outDir := t.TempDir()
		markerFile := filepath.Join(t.TempDir(), "marker-async.txt")
		readyFFmpeg := createFakeExecutable(t, t.TempDir(), "ready-ffmpeg")
		roomURL := "https://example.com/room-legacy-async"

		cfg := configs.GetCurrentConfig()
		cfg.OutPutPath = outDir
		cfg.OutputTmpl = "legacy-async.flv"
		cfg.Feature.DownloaderType = configs.DownloaderNative
		cfg.OnRecordFinished.CustomCommandline = "printf '%s' '{{ .Ffmpeg }}' > '" + markerFile + "'"

		tools.ForceFFmpegStatus(tools.FFmpegStatus{State: "downloading"})

		r, _, logger, ctx := newSalvageTestEnv(t, context.Background(), roomURL, "flv")
		swapNewParser(t, &stubSalvageParser{
			parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
				if err := os.WriteFile(file, []byte("LEGACY_ASYNC_DATA"), 0644); err != nil {
					return err
				}
				close(r.stop)
				// 短暂延迟后模拟后台异步初始化完成并使 ffmpeg 可用（通过原子替换配置避免 -race 竞争）
				go func() {
					time.Sleep(50 * time.Millisecond)
					readyCfg := configs.NewConfig()
					readyCfg.OutPutPath = outDir
					readyCfg.OutputTmpl = "legacy-async.flv"
					readyCfg.Feature.DownloaderType = configs.DownloaderNative
					readyCfg.FfmpegPath = readyFFmpeg
					readyCfg.OnRecordFinished.CustomCommandline = "printf '%s' '{{ .Ffmpeg }}' > '" + markerFile + "'"
					configs.SetCurrentConfig(readyCfg)
					tools.ForceFFmpegStatus(tools.FFmpegStatus{State: "ready"})
				}()
				return errors.New("signal: killed")
			},
		})

		r.tryRecord(ctx)

		content, err := waitForFileContent(t, markerFile, readyFFmpeg, 2*time.Second)
		if err != nil {
			t.Fatalf("等待异步 FFmpeg 就绪后 legacy custom_commandline 未执行（日志: %s）: %v", logger.GetLogs(), err)
		}
		if content != readyFFmpeg {
			t.Fatalf("渲染的 .Ffmpeg 路径不符，期望 %q，实际 %q", readyFFmpeg, content)
		}
	})

	t.Run("正常录制结束后等待FFmpeg下载时仍可响应后续r.stop停止信号", func(t *testing.T) {
		restore := swapTestConfig(t)
		defer restore()

		t.Setenv(utils.EnvIgnoreSystemFFmpeg, "1")

		outDir := t.TempDir()
		markerFile := filepath.Join(t.TempDir(), "marker-normal-stop.txt")
		roomURL := "https://example.com/room-legacy-normal-stop"

		cfg := configs.GetCurrentConfig()
		cfg.OutPutPath = outDir
		cfg.OutputTmpl = "legacy-normal.flv"
		cfg.Feature.DownloaderType = configs.DownloaderNative
		cfg.OnRecordFinished.CustomCommandline = "printf '%s' '{{ .Ffmpeg }}' > '" + markerFile + "'"

		tools.ForceFFmpegStatus(tools.FFmpegStatus{State: "downloading"})

		r, _, logger, ctx := newSalvageTestEnv(t, context.Background(), roomURL, "flv")
		swapNewParser(t, &stubSalvageParser{
			parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
				if err := os.WriteFile(file, []byte("NORMAL_FLV_DATA"), 0644); err != nil {
					return err
				}
				// 模拟正常录制结束（r.stop 尚未关闭），稍后用户点击停止关闭 r.stop
				go func() {
					time.Sleep(50 * time.Millisecond)
					close(r.stop)
				}()
				return nil
			},
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.tryRecord(ctx)
		}()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("正常录制结束后等待 FFmpeg 下载未能响应 r.stop 中断")
		}

		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("被 r.stop 中断后不应继续执行 custom_commandline: %v", err)
		}
		if !strings.Contains(logger.GetLogs(), "等待 FFmpeg 就绪被中断，跳过后处理命令") {
			t.Fatalf("应记录等待 FFmpeg 被中断日志: %s", logger.GetLogs())
		}
	})

	t.Run("主动停止挽救等待FFmpeg下载超时后及时退出不无限挂起", func(t *testing.T) {
		restore := swapTestConfig(t)
		defer restore()

		t.Setenv(utils.EnvIgnoreSystemFFmpeg, "1")
		origTimeout := salvageFFmpegWaitTimeout
		salvageFFmpegWaitTimeout = 50 * time.Millisecond
		t.Cleanup(func() { salvageFFmpegWaitTimeout = origTimeout })

		outDir := t.TempDir()
		markerFile := filepath.Join(t.TempDir(), "marker-timeout.txt")
		roomURL := "https://example.com/room-legacy-timeout"

		cfg := configs.GetCurrentConfig()
		cfg.OutPutPath = outDir
		cfg.OutputTmpl = "legacy-timeout.flv"
		cfg.Feature.DownloaderType = configs.DownloaderNative
		cfg.OnRecordFinished.CustomCommandline = "printf '%s' '{{ .Ffmpeg }}' > '" + markerFile + "'"

		tools.ForceFFmpegStatus(tools.FFmpegStatus{State: "downloading"})

		r, _, logger, ctx := newSalvageTestEnv(t, context.Background(), roomURL, "flv")
		swapNewParser(t, &stubSalvageParser{
			parseFn: func(_ context.Context, _ *live.StreamUrlInfo, _ live.Live, file string) error {
				if err := os.WriteFile(file, []byte("TIMEOUT_FLV_DATA"), 0644); err != nil {
					return err
				}
				close(r.stop)
				return errors.New("signal: killed")
			},
		})

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.tryRecord(ctx)
		}()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("挽救路径等待 FFmpeg 下载未在超时后退出")
		}

		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("等待超时后不应执行 custom_commandline: %v", err)
		}
		if !strings.Contains(logger.GetLogs(), "context deadline exceeded") {
			t.Fatalf("超时退出日志应包含 context deadline exceeded: %s", logger.GetLogs())
		}
	})
}
