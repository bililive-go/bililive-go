package recorders

import (
	"context"
	"errors"
	"io"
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
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/parser"
	parsermock "github.com/bililive-go/bililive-go/src/pkg/parser/mock"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
)

func TestResolveRecordedOutputFiles_BililiveRecorderMultipleParts(t *testing.T) {
	dir := t.TempDir()
	expectedFile := filepath.Join(dir, "video.flv")
	partFiles := []string{
		filepath.Join(dir, "video_PART002.flv"),
		filepath.Join(dir, "video_PART000.flv"),
		filepath.Join(dir, "video_PART001.flv"),
	}
	for _, file := range partFiles {
		require.NoError(t, os.WriteFile(file, []byte("test"), 0o644))
	}

	outputFiles := resolveRecordedOutputFiles(expectedFile, configs.DownloaderBililiveRecorder, true, nil, nil)

	assert.Equal(t, []string{
		filepath.Join(dir, "video_PART000.flv"),
		filepath.Join(dir, "video_PART001.flv"),
		filepath.Join(dir, "video_PART002.flv"),
	}, outputFiles)
}

func TestResolveRecordedOutputFiles_BililiveRecorderSinglePartRename(t *testing.T) {
	dir := t.TempDir()
	expectedFile := filepath.Join(dir, "video.flv")
	partFile := filepath.Join(dir, "video_PART000.flv")
	require.NoError(t, os.WriteFile(partFile, []byte("test"), 0o644))

	outputFiles := resolveRecordedOutputFiles(expectedFile, configs.DownloaderBililiveRecorder, false, nil, nil)

	assert.Equal(t, []string{expectedFile}, outputFiles)
	_, err := os.Stat(expectedFile)
	assert.NoError(t, err)
	_, err = os.Stat(partFile)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestResolveRecordedOutputFiles_BililiveRecorderSinglePartKeepNameWhenFixFlvAtFirst(t *testing.T) {
	dir := t.TempDir()
	expectedFile := filepath.Join(dir, "video.flv")
	partFile := filepath.Join(dir, "video_PART000.flv")
	require.NoError(t, os.WriteFile(partFile, []byte("test"), 0o644))

	outputFiles := resolveRecordedOutputFiles(expectedFile, configs.DownloaderBililiveRecorder, true, nil, nil)

	assert.Equal(t, []string{partFile}, outputFiles)
	_, err := os.Stat(partFile)
	assert.NoError(t, err)
	_, err = os.Stat(expectedFile)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestResolveRecordedOutputFiles_SkipsEmptyFiles(t *testing.T) {
	dir := t.TempDir()

	// 普通 0 字节文件不应被视为有效输出
	emptyFile := filepath.Join(dir, "empty.flv")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o644))
	assert.Nil(t, resolveRecordedOutputFiles(emptyFile, configs.DownloaderFFmpeg, false, nil, nil))

	// 录播姬分段中 _PART000 非空、_PART001 为空时，过滤空分段且不触发单文件重命名
	expectedSplitA := filepath.Join(dir, "split_a.flv")
	validPartA := filepath.Join(dir, "split_a_PART000.flv")
	emptyPartA := filepath.Join(dir, "split_a_PART001.flv")
	require.NoError(t, os.WriteFile(validPartA, []byte("payload"), 0o644))
	require.NoError(t, os.WriteFile(emptyPartA, nil, 0o644))

	outputFilesA := resolveRecordedOutputFiles(expectedSplitA, configs.DownloaderBililiveRecorder, false, nil, nil)
	assert.Equal(t, []string{validPartA}, outputFilesA)
	_, err := os.Stat(expectedSplitA)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// 录播姬分段中 _PART000 为空、_PART001 非空时，同样不应将 _PART001 重命名为期望文件名
	expectedSplitB := filepath.Join(dir, "split_b.flv")
	emptyPartB := filepath.Join(dir, "split_b_PART000.flv")
	validPartB := filepath.Join(dir, "split_b_PART001.flv")
	require.NoError(t, os.WriteFile(emptyPartB, nil, 0o644))
	require.NoError(t, os.WriteFile(validPartB, []byte("payload"), 0o644))

	outputFilesB := resolveRecordedOutputFiles(expectedSplitB, configs.DownloaderBililiveRecorder, false, nil, nil)
	assert.Equal(t, []string{validPartB}, outputFilesB)
	_, err = os.Stat(expectedSplitB)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestResolveRecordedOutputFiles_NonBililiveRecorderFallback(t *testing.T) {
	dir := t.TempDir()
	expectedFile := filepath.Join(dir, "video.flv")
	require.NoError(t, os.WriteFile(expectedFile, []byte("test"), 0o644))

	outputFiles := resolveRecordedOutputFiles(expectedFile, configs.DownloaderFFmpeg, false, nil, nil)

	assert.Equal(t, []string{expectedFile}, outputFiles)
	assert.Nil(t, resolveRecordedOutputFiles(filepath.Join(dir, "missing.flv"), configs.DownloaderFFmpeg, false, nil, nil))
}

func TestRunCustomCommandline_MultipleOutputFiles(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()

	var got [][]string
	call := 0
	r := &recorder{
		Live: l,
		execCommand: func(name string, args []string, stdout, stderr io.Writer) error {
			call++
			got = append(got, append([]string{name}, args...))
			if call == 1 {
				return assert.AnError
			}
			return nil
		},
	}
	info := &live.Info{HostName: "host", RoomName: "room"}
	cfg := &configs.Config{}

	tempDir := t.TempDir()
	outputFiles := []string{
		filepath.Join(tempDir, "segment-1.flv"),
		filepath.Join(tempDir, "segment-2.flv"),
	}
	r.runCustomCommandline(cfg, info, `echo "{{ .FileName }}" "{{ .Ffmpeg }}" "{{ .HostName }}"`, "/usr/bin/ffmpeg", outputFiles, false)

	if assert.Len(t, got, 2) {
		assert.Contains(t, got[0][2], outputFiles[0])
		assert.Contains(t, got[0][2], "/usr/bin/ffmpeg")
		assert.Contains(t, got[0][2], "host")
		assert.Contains(t, got[1][2], outputFiles[1])
		assert.Contains(t, got[1][2], "/usr/bin/ffmpeg")
		assert.Contains(t, got[1][2], "host")
	}
}

func TestRunCustomCommandline_RenderFailureContinuesRemainingFiles(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLogger().Return(logger).AnyTimes()

	var executed []string
	r := &recorder{
		Live: l,
		execCommand: func(name string, args []string, stdout, stderr io.Writer) error {
			require.Len(t, args, 2)
			executed = append(executed, args[1])
			return nil
		},
	}
	info := &live.Info{HostName: "host", RoomName: "room"}
	cfg := &configs.Config{}

	tempDir := t.TempDir()
	badFile := filepath.Join(tempDir, "bad_PART000.flv")
	goodFile := filepath.Join(tempDir, "good_PART001.flv")
	require.NoError(t, os.WriteFile(badFile, []byte("bad"), 0o644))
	require.NoError(t, os.WriteFile(goodFile, []byte("good"), 0o644))

	// 第一个分段触发模板渲染错误，预期记录错误并跳过，但继续处理第二个分段并删除成功处理的源文件
	cmdTmpl := `{{ if contains "bad_PART000" .FileName }}{{ fail "render failed on part 0" }}{{ end }}echo "{{ .FileName }}" "{{ .Ffmpeg }}"`
	r.runCustomCommandline(cfg, info, cmdTmpl, "/usr/bin/ffmpeg", []string{badFile, goodFile}, true)

	require.Len(t, executed, 1)
	assert.Contains(t, executed[0], goodFile)
	assert.Contains(t, executed[0], "/usr/bin/ffmpeg")

	// 渲染失败的分段源文件应保留，成功处理的分段源文件应被删除
	_, err := os.Stat(badFile)
	assert.NoError(t, err)
	_, err = os.Stat(goodFile)
	assert.ErrorIs(t, err, os.ErrNotExist)

	logs := logger.GetLogs()
	assert.Contains(t, logs, "failed to render custom commandline")
	assert.Contains(t, logs, "render failed on part 0")
}

func TestRunCustomCommandline_DeletesOnlySucceededSources(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	l := livemock.NewMockLive(ctrl)
	l.EXPECT().GetLogger().Return(livelogger.New(0, nil)).AnyTimes()

	call := 0
	r := &recorder{
		Live: l,
		execCommand: func(name string, args []string, stdout, stderr io.Writer) error {
			call++
			if call == 1 {
				return errors.New("command failed")
			}
			return nil
		},
	}
	info := &live.Info{HostName: "host", RoomName: "room"}
	cfg := &configs.Config{}

	tempDir := t.TempDir()
	failedFile := filepath.Join(tempDir, "segment-1.flv")
	succeededFile := filepath.Join(tempDir, "segment-2.flv")
	require.NoError(t, os.WriteFile(failedFile, []byte("test-1"), 0o644))
	require.NoError(t, os.WriteFile(succeededFile, []byte("test-2"), 0o644))

	r.runCustomCommandline(cfg, info, `echo "{{ .FileName }}"`, "/usr/bin/ffmpeg", []string{failedFile, succeededFile}, true)

	_, err := os.Stat(failedFile)
	assert.NoError(t, err, "命令执行失败的源文件不应被删除")
	_, err = os.Stat(succeededFile)
	assert.ErrorIs(t, err, os.ErrNotExist, "命令执行成功的源文件应被删除")
}

func TestTryRecord_CustomCommandlineRunsForSplitFilesOnParserError(t *testing.T) {
	restoreCfg := swapTestConfig(t)
	defer restoreCfg()

	tempDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tempDir, "fake-ffmpeg")
	require.NoError(t, os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = tempDir
	cfg.OutputTmpl = "session.flv"
	cfg.FfmpegPath = fakeFFmpeg
	cfg.Feature.DownloaderType = configs.DownloaderBililiveRecorder
	cfg.OnRecordFinished.CustomCommandline = `echo "{{ .FileName }}"`
	cfg.OnRecordFinished.DeleteFlvAfterConvert = true

	backupNewParser := newParser
	defer func() { newParser = backupNewParser }()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	room := livemock.NewMockLive(ctrl)
	streamURL, err := url.Parse("http://127.0.0.1/live.ts")
	require.NoError(t, err)

	room.EXPECT().GetRawUrl().Return("https://example.com/room-split").AnyTimes()
	room.EXPECT().GetLogger().Return(logger).AnyTimes()
	room.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	room.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	room.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: "other",
	}}, nil)

	mockParser := parsermock.NewMockParser(ctrl)
	part0 := filepath.Join(tempDir, "session_PART000.flv")
	part1 := filepath.Join(tempDir, "session_PART001.flv")
	mockParser.EXPECT().ParseLiveStream(gomock.Any(), gomock.Any(), room, filepath.Join(tempDir, "session.flv")).
		DoAndReturn(func(ctx context.Context, stream *live.StreamUrlInfo, l live.Live, file string) error {
			require.NoError(t, os.WriteFile(part0, []byte("part-0"), 0o644))
			require.NoError(t, os.WriteFile(part1, []byte("part-1"), 0o644))
			return errors.New("simulated shutdown error")
		})
	mockParser.EXPECT().Stop().Return(nil).AnyTimes()

	newParser = func(u *url.URL, downloaderType configs.DownloaderType, cfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		return mockParser, nil
	}

	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(room, &live.Info{Live: room, HostName: "主播", RoomName: "房间"})

	rec, err := NewRecorder(ctx, room)
	require.NoError(t, err)
	r := rec.(*recorder)

	var (
		executedMu sync.Mutex
		executed   []string
	)
	r.execCommand = func(name string, args []string, stdout, stderr io.Writer) error {
		require.Len(t, args, 2)
		executedMu.Lock()
		executed = append(executed, args[1])
		executedMu.Unlock()
		return nil
	}

	r.tryRecord(ctx)

	require.Eventually(t, func() bool {
		executedMu.Lock()
		n := len(executed)
		executedMu.Unlock()
		_, err0 := os.Stat(part0)
		_, err1 := os.Stat(part1)
		return n == 2 && os.IsNotExist(err0) && os.IsNotExist(err1)
	}, 2*time.Second, 10*time.Millisecond)

	executedMu.Lock()
	gotExecuted := append([]string(nil), executed...)
	executedMu.Unlock()
	require.Len(t, gotExecuted, 2)
	assert.Contains(t, gotExecuted[0], part0)
	assert.Contains(t, gotExecuted[1], part1)

	_, err = os.Stat(part0)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(part1)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// 确认日志同时保留解析错误与继续后处理提示
	logs := logger.GetLogs()
	assert.Contains(t, logs, "failed to parse live stream")
	assert.True(t, strings.Contains(logs, "继续后处理"), "日志应提示检测到输出文件并继续后处理: %s", logs)

	// 确认两个分段均已计入录制文件摘要列表
	r.recordedFilesMu.Lock()
	recordedCount := len(r.recordedFiles)
	r.recordedFilesMu.Unlock()
	assert.Equal(t, 2, recordedCount)
}

func TestTryRecord_SkipsCustomCommandlineWhenParserErrorHasNoOutput(t *testing.T) {
	restoreCfg := swapTestConfig(t)
	defer restoreCfg()

	tempDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tempDir, "fake-ffmpeg")
	require.NoError(t, os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = tempDir
	cfg.OutputTmpl = "empty-session.flv"
	cfg.FfmpegPath = fakeFFmpeg
	cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
	cfg.OnRecordFinished.CustomCommandline = `echo "{{ .FileName }}"`

	backupNewParser := newParser
	defer func() { newParser = backupNewParser }()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	room := livemock.NewMockLive(ctrl)
	streamURL, err := url.Parse("http://127.0.0.1/live.ts")
	require.NoError(t, err)

	room.EXPECT().GetRawUrl().Return("https://example.com/room-empty").AnyTimes()
	room.EXPECT().GetLogger().Return(logger).AnyTimes()
	room.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	room.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	room.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: "other",
	}}, nil)

	mockParser := parsermock.NewMockParser(ctrl)
	mockParser.EXPECT().ParseLiveStream(gomock.Any(), gomock.Any(), room, filepath.Join(tempDir, "empty-session.flv")).
		Return(errors.New("404 not found"))
	mockParser.EXPECT().Stop().Return(nil).AnyTimes()

	newParser = func(u *url.URL, downloaderType configs.DownloaderType, cfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		return mockParser, nil
	}

	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(room, &live.Info{Live: room, HostName: "主播", RoomName: "房间"})

	rec, err := NewRecorder(ctx, room)
	require.NoError(t, err)
	r := rec.(*recorder)

	called := false
	r.execCommand = func(name string, args []string, stdout, stderr io.Writer) error {
		called = true
		return nil
	}

	r.tryRecord(ctx)

	assert.False(t, called, "无有效输出文件时不应执行 custom_commandline")
	assert.Contains(t, logger.GetLogs(), "failed to parse live stream")
}

func TestTryRecord_ParserErrorIgnoresPreexistingUnchangedFiles(t *testing.T) {
	restoreCfg := swapTestConfig(t)
	defer restoreCfg()

	tempDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tempDir, "fake-ffmpeg")
	require.NoError(t, os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	// 预先存在上一次录制的固定文件名产物，本次尝试未写入任何数据即连接失败
	staleFile := filepath.Join(tempDir, "fixed.flv")
	require.NoError(t, os.WriteFile(staleFile, []byte("previous-recording"), 0o644))
	oldTime := time.Now().Add(-2 * time.Minute)
	require.NoError(t, os.Chtimes(staleFile, oldTime, oldTime))

	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = tempDir
	cfg.OutputTmpl = "fixed.flv"
	cfg.FfmpegPath = fakeFFmpeg
	cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
	cfg.OnRecordFinished.CustomCommandline = `echo "{{ .FileName }}"`
	cfg.OnRecordFinished.DeleteFlvAfterConvert = true

	backupNewParser := newParser
	defer func() { newParser = backupNewParser }()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	room := livemock.NewMockLive(ctrl)
	streamURL, err := url.Parse("http://127.0.0.1/live.ts")
	require.NoError(t, err)

	room.EXPECT().GetRawUrl().Return("https://example.com/room-stale").AnyTimes()
	room.EXPECT().GetLogger().Return(logger).AnyTimes()
	room.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	room.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	room.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: "other",
	}}, nil)

	mockParser := parsermock.NewMockParser(ctrl)
	mockParser.EXPECT().ParseLiveStream(gomock.Any(), gomock.Any(), room, staleFile).
		Return(errors.New("dial tcp: connection refused"))
	mockParser.EXPECT().Stop().Return(nil).AnyTimes()

	newParser = func(u *url.URL, downloaderType configs.DownloaderType, cfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		return mockParser, nil
	}

	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(room, &live.Info{Live: room, HostName: "主播", RoomName: "房间"})

	rec, err := NewRecorder(ctx, room)
	require.NoError(t, err)
	r := rec.(*recorder)

	called := false
	r.execCommand = func(name string, args []string, stdout, stderr io.Writer) error {
		called = true
		return nil
	}

	r.tryRecord(ctx)

	assert.False(t, called, "复用路径的历史旧文件不应在本次连接失败时被重复后处理")
	content, err := os.ReadFile(staleFile)
	require.NoError(t, err)
	assert.Equal(t, []byte("previous-recording"), content, "历史旧文件不应被误删")

	r.recordedFilesMu.Lock()
	recordedCount := len(r.recordedFiles)
	r.recordedFilesMu.Unlock()
	assert.Equal(t, 0, recordedCount, "历史旧文件不应计入本场录制摘要")
}

func TestTryRecord_ParserErrorProcessesPreexistingFileIfUpdated(t *testing.T) {
	restoreCfg := swapTestConfig(t)
	defer restoreCfg()

	tempDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tempDir, "fake-ffmpeg")
	require.NoError(t, os.WriteFile(fakeFFmpeg, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	targetFile := filepath.Join(tempDir, "fixed-updated.flv")
	require.NoError(t, os.WriteFile(targetFile, []byte("old"), 0o644))
	oldTime := time.Now().Add(-2 * time.Minute)
	require.NoError(t, os.Chtimes(targetFile, oldTime, oldTime))

	cfg := configs.GetCurrentConfig()
	cfg.OutPutPath = tempDir
	cfg.OutputTmpl = "fixed-updated.flv"
	cfg.FfmpegPath = fakeFFmpeg
	cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
	cfg.OnRecordFinished.CustomCommandline = `echo "{{ .FileName }}"`
	cfg.OnRecordFinished.DeleteFlvAfterConvert = true

	backupNewParser := newParser
	defer func() { newParser = backupNewParser }()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := livelogger.New(0, logrus.Fields{"test": t.Name()})
	room := livemock.NewMockLive(ctrl)
	streamURL, err := url.Parse("http://127.0.0.1/live.ts")
	require.NoError(t, err)

	room.EXPECT().GetRawUrl().Return("https://example.com/room-updated").AnyTimes()
	room.EXPECT().GetLogger().Return(logger).AnyTimes()
	room.EXPECT().GetPlatformCNName().Return("测试平台").AnyTimes()
	room.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
	room.EXPECT().GetStreamInfos().Return([]*live.StreamUrlInfo{{
		Url:    streamURL,
		Format: "other",
	}}, nil)

	mockParser := parsermock.NewMockParser(ctrl)
	mockParser.EXPECT().ParseLiveStream(gomock.Any(), gomock.Any(), room, targetFile).
		DoAndReturn(func(ctx context.Context, stream *live.StreamUrlInfo, l live.Live, file string) error {
			require.NoError(t, os.WriteFile(file, []byte("new-recording-data"), 0o644))
			return errors.New("unexpected EOF")
		})
	mockParser.EXPECT().Stop().Return(nil).AnyTimes()

	newParser = func(u *url.URL, downloaderType configs.DownloaderType, cfg map[string]string, logger *livelogger.LiveLogger) (parser.Parser, error) {
		return mockParser, nil
	}

	inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
	ctx := context.WithValue(context.Background(), instance.Key, inst)
	events.NewDispatcher(ctx)
	inst.Cache.Set(room, &live.Info{Live: room, HostName: "主播", RoomName: "房间"})

	rec, err := NewRecorder(ctx, room)
	require.NoError(t, err)
	r := rec.(*recorder)

	var (
		executedMu sync.Mutex
		executed   []string
	)
	r.execCommand = func(name string, args []string, stdout, stderr io.Writer) error {
		require.Len(t, args, 2)
		executedMu.Lock()
		executed = append(executed, args[1])
		executedMu.Unlock()
		return nil
	}

	r.tryRecord(ctx)

	require.Eventually(t, func() bool {
		executedMu.Lock()
		n := len(executed)
		executedMu.Unlock()
		_, statErr := os.Stat(targetFile)
		return n == 1 && os.IsNotExist(statErr)
	}, 2*time.Second, 10*time.Millisecond)

	executedMu.Lock()
	gotExecuted := append([]string(nil), executed...)
	executedMu.Unlock()
	require.Len(t, gotExecuted, 1)
	assert.Contains(t, gotExecuted[0], targetFile)
	_, err = os.Stat(targetFile)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
