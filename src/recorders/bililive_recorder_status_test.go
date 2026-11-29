package recorders

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gomock "go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/pkg/parser/bililive_recorder"
	parsermock "github.com/bililive-go/bililive-go/src/pkg/parser/mock"
)

func newBililiveStatusTestRecorder() *recorder {
	return &recorder{
		parser:     &bililive_recorder.Parser{},
		parserLock: new(sync.RWMutex),
		startTime:  time.Now(),
	}
}

func TestBililiveRecorderPartStatus_NormalAndEmptyPart(t *testing.T) {
	dir := t.TempDir()
	// 故意使用包含方括号的默认模板风格文件名，验证不依赖 filepath.Glob。
	expectedPath := filepath.Join(dir, "[2026-11-29 12-00-00][主播][标题].flv")
	part0Path := filepath.Join(dir, "[2026-11-29 12-00-00][主播][标题]_PART000.flv")

	r := newBililiveStatusTestRecorder()
	r.setCurrentFilePath(expectedPath)

	// 尚未创建任何输出文件
	if r.IsRecording() {
		t.Fatal("尚未生成任何文件时 IsRecording() 应为 false")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != expectedPath {
		t.Fatalf("未生成 PART 文件时期望 file_path=%q，实际=%v", expectedPath, status["file_path"])
	}
	if _, ok := status["expected_file_path"]; ok {
		t.Fatalf("未生成 PART 文件时不应设置 expected_file_path，实际=%v", status["expected_file_path"])
	}
	if _, ok := status["file_size"]; ok {
		t.Fatalf("文件不存在时不应设置 file_size，实际=%v", status["file_size"])
	}

	// 仅生成 0 字节 PART000 文件
	if err := os.WriteFile(part0Path, nil, 0o600); err != nil {
		t.Fatalf("创建空 PART000 失败: %v", err)
	}
	if r.IsRecording() {
		t.Fatal("PART000 大小为 0 时 IsRecording() 应为 false")
	}
	status, err = r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != part0Path {
		t.Fatalf("期望 file_path=%q，实际=%v", part0Path, status["file_path"])
	}
	if status["expected_file_path"] != expectedPath {
		t.Fatalf("期望 expected_file_path=%q，实际=%v", expectedPath, status["expected_file_path"])
	}
	if status["file_size"] != "0" {
		t.Fatalf("期望 file_size=%q，实际=%v", "0", status["file_size"])
	}

	// PART000 写入实际视频数据后，即使原始 expectedPath 不存在也应判定为录制中
	data := []byte("FLV-video-payload")
	if err := os.WriteFile(part0Path, data, 0o600); err != nil {
		t.Fatalf("写入 PART000 失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("PART000 已有数据写入时 IsRecording() 应为 true")
	}
	status, err = r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != part0Path {
		t.Fatalf("期望 file_path=%q，实际=%v", part0Path, status["file_path"])
	}
	if status["expected_file_path"] != expectedPath {
		t.Fatalf("期望 expected_file_path=%q，实际=%v", expectedPath, status["expected_file_path"])
	}
	if status["file_size"] != "17" {
		t.Fatalf("期望 file_size=%q，实际=%v", "17", status["file_size"])
	}
}

func TestBililiveRecorderPartStatus_MultiPartRollover(t *testing.T) {
	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "live.flv")
	part0Path := filepath.Join(dir, "live_PART000.flv")
	part1Path := filepath.Join(dir, "live_PART001.flv")

	r := newBililiveStatusTestRecorder()
	r.setCurrentFilePath(expectedPath)

	// 本次录制已写入 PART000，且刚刚切分出 0 字节的 PART001
	if err := os.WriteFile(part0Path, []byte("part0-data"), 0o600); err != nil {
		t.Fatalf("写入 PART000 失败: %v", err)
	}
	if err := os.WriteFile(part1Path, nil, 0o600); err != nil {
		t.Fatalf("创建 PART001 失败: %v", err)
	}

	// 切段瞬间不应闪回未录制，同时 GetStatus 应展示最新分段路径与大小
	if !r.IsRecording() {
		t.Fatal("PART000 已有数据且 PART001 刚创建时 IsRecording() 应保持为 true")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != part1Path {
		t.Fatalf("期望返回最新分段 file_path=%q，实际=%v", part1Path, status["file_path"])
	}
	if status["expected_file_path"] != expectedPath {
		t.Fatalf("期望 expected_file_path=%q，实际=%v", expectedPath, status["expected_file_path"])
	}
	if status["file_size"] != "0" {
		t.Fatalf("期望新分段 file_size=%q，实际=%v", "0", status["file_size"])
	}

	// PART001 写入数据后返回 PART001 的实际大小
	if err := os.WriteFile(part1Path, []byte("part1-payload"), 0o600); err != nil {
		t.Fatalf("写入 PART001 失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("PART001 写入数据后 IsRecording() 应为 true")
	}
	status, err = r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != part1Path || status["file_size"] != "13" {
		t.Fatalf("期望 file_path=%q file_size=13，实际 file_path=%v file_size=%v", part1Path, status["file_path"], status["file_size"])
	}
}

func TestBililiveRecorderPartStatus_IgnoresStaleFilesOnReusedFilename(t *testing.T) {
	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "fixed_name.flv")
	stalePart0 := filepath.Join(dir, "fixed_name_PART000.flv")
	newPart1 := filepath.Join(dir, "fixed_name_PART001.flv")

	// 上一场录制残留的旧 PART 文件与旧重命名后的主文件（即使刚写入不到 1 秒）
	if err := os.WriteFile(stalePart0, []byte("old-session-part0"), 0o600); err != nil {
		t.Fatalf("创建旧 PART000 失败: %v", err)
	}
	if err := os.WriteFile(expectedPath, []byte("old-session-main"), 0o600); err != nil {
		t.Fatalf("创建旧主文件失败: %v", err)
	}

	// 启动新一轮录制并采集启动前基线
	r := newBililiveStatusTestRecorder()
	r.setCurrentFilePath(expectedPath)

	// 本轮尚未写出任何新数据，不应将残留旧文件误判为录制中
	if r.IsRecording() {
		t.Fatal("目录仅存在启动前残留的旧 PART/主文件时 IsRecording() 应为 false")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != expectedPath {
		t.Fatalf("仅有旧残留文件时期望 file_path=%q，实际=%v", expectedPath, status["file_path"])
	}
	if _, ok := status["expected_file_path"]; ok {
		t.Fatalf("仅有旧残留文件时不应设置 expected_file_path，实际=%v", status["expected_file_path"])
	}
	if _, ok := status["file_size"]; ok {
		t.Fatalf("仅有旧残留文件时不应暴露旧文件 file_size，实际=%v", status["file_size"])
	}

	// 本轮刚创建 0 字节新分段 PART001，仍不应被旧 PART000 污染成 hasData=true
	if err := os.WriteFile(newPart1, nil, 0o600); err != nil {
		t.Fatalf("创建空 PART001 失败: %v", err)
	}
	if r.IsRecording() {
		t.Fatal("新 PART001 为 0 字节时不应因旧 PART000 残留而返回 true")
	}
	status, err = r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != newPart1 || status["expected_file_path"] != expectedPath || status["file_size"] != "0" {
		t.Fatalf("新空分段状态异常: %+v", status)
	}

	// 即使新文件因低精度文件系统截断导致 ModTime 早于 startTime，也应因不在启动前基线中而被识别
	truncatedTime := r.StartTime().Add(-2 * time.Second)
	if err := os.WriteFile(newPart1, []byte("new-session-data"), 0o600); err != nil {
		t.Fatalf("写入新 PART001 失败: %v", err)
	}
	if err := os.Chtimes(newPart1, truncatedTime, truncatedTime); err != nil {
		t.Fatalf("设置新 PART001 时间戳失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("启动后新建的 PART001 写入数据后应不受低精度 mtime 截断影响并返回 true")
	}
	status, err = r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != newPart1 || status["file_size"] != "16" {
		t.Fatalf("新分段写入后状态异常: %+v", status)
	}
}

func TestBililiveRecorderPartStatus_DetectsOverwrittenStalePart(t *testing.T) {
	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "reuse.flv")
	part0Path := filepath.Join(dir, "reuse_PART000.flv")

	if err := os.WriteFile(part0Path, []byte("old-content"), 0o600); err != nil {
		t.Fatalf("创建旧 PART000 失败: %v", err)
	}

	r := newBililiveStatusTestRecorder()
	r.setCurrentFilePath(expectedPath)

	if r.IsRecording() {
		t.Fatal("未覆写旧 PART000 前 IsRecording() 应为 false")
	}

	// 本次录制覆写了同名 PART000（大小发生变化）
	if err := os.WriteFile(part0Path, []byte("new-overwritten-stream-bytes"), 0o600); err != nil {
		t.Fatalf("覆写 PART000 失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("旧 PART000 被本轮录制覆写后 IsRecording() 应为 true")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != part0Path || status["expected_file_path"] != expectedPath || status["file_size"] != "28" {
		t.Fatalf("覆写后状态异常: %+v", status)
	}
}

func TestBililiveRecorderPartStatus_FallbackStartTimeFilterWithoutBaseline(t *testing.T) {
	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "fallback.flv")
	oldPart := filepath.Join(dir, "fallback_PART000.flv")
	newPart := filepath.Join(dir, "fallback_PART001.flv")

	startAt := time.Now().Truncate(time.Second)
	if err := os.WriteFile(oldPart, []byte("old-part-bytes"), 0o600); err != nil {
		t.Fatalf("创建旧 PART000 失败: %v", err)
	}
	oldTime := startAt.Add(-10 * time.Second)
	if err := os.Chtimes(oldPart, oldTime, oldTime); err != nil {
		t.Fatalf("设置旧文件时间失败: %v", err)
	}

	// 不调用 setCurrentFilePath，直接构造无基线快照的结构体，验证基于 startTime 的回退过滤
	r := &recorder{
		parser:          &bililive_recorder.Parser{},
		parserLock:      new(sync.RWMutex),
		currentFilePath: expectedPath,
		startTime:       startAt,
	}

	if r.IsRecording() {
		t.Fatal("无基线模式下早于 startTime 的旧 PART 文件不应被判定为录制中")
	}

	// 写入不早于 startTime 的新 PART 文件
	if err := os.WriteFile(newPart, []byte("fresh-data"), 0o600); err != nil {
		t.Fatalf("创建新 PART001 失败: %v", err)
	}
	newTime := startAt.Add(time.Second)
	if err := os.Chtimes(newPart, newTime, newTime); err != nil {
		t.Fatalf("设置新文件时间失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("无基线模式下不早于 startTime 的新 PART 文件应返回 true")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != newPart || status["expected_file_path"] != expectedPath || status["file_size"] != "10" {
		t.Fatalf("无基线模式新文件状态异常: %+v", status)
	}
}

func TestNonBililiveRecorderParser_UsesExpectedFileOnly(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockParser := parsermock.NewMockParser(ctrl)

	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "ffmpeg_output.flv")
	part0Path := filepath.Join(dir, "ffmpeg_output_PART000.flv")

	r := &recorder{
		parser:     mockParser,
		parserLock: new(sync.RWMutex),
		startTime:  time.Now(),
	}
	r.setCurrentFilePath(expectedPath)

	// 仅存在 PART000 时，非录播姬下载器不应将其识别为当前输出
	if err := os.WriteFile(part0Path, []byte("irrelevant-part"), 0o600); err != nil {
		t.Fatalf("创建 PART000 失败: %v", err)
	}
	if r.IsRecording() {
		t.Fatal("非录播姬下载器不应识别 _PART000 文件")
	}

	// 写入原始期望文件后，按原逻辑返回录制中且不设置 expected_file_path
	if err := os.WriteFile(expectedPath, []byte("ffmpeg-data"), 0o600); err != nil {
		t.Fatalf("写入期望文件失败: %v", err)
	}
	if !r.IsRecording() {
		t.Fatal("非录播姬下载器在期望文件有数据时 IsRecording() 应为 true")
	}
	status, err := r.GetStatus()
	if err != nil {
		t.Fatalf("GetStatus() 失败: %v", err)
	}
	if status["file_path"] != expectedPath {
		t.Fatalf("期望 file_path=%q，实际=%v", expectedPath, status["file_path"])
	}
	if _, ok := status["expected_file_path"]; ok {
		t.Fatalf("非录播姬下载器不应设置 expected_file_path，实际=%v", status["expected_file_path"])
	}
	if status["file_size"] != "11" {
		t.Fatalf("期望 file_size=%q，实际=%v", "11", status["file_size"])
	}
}

func TestBililiveRecorderPartStatus_ConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	expectedPath := filepath.Join(dir, "concurrent.flv")
	part0Path := filepath.Join(dir, "concurrent_PART000.flv")

	r := newBililiveStatusTestRecorder()
	if err := os.WriteFile(part0Path, []byte("concurrent-data"), 0o600); err != nil {
		t.Fatalf("创建 PART000 失败: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				r.setStartTime(time.Now())
				r.setCurrentFilePath(expectedPath)
				_ = r.StartTime()
				_ = r.IsRecording()
				_, _ = r.GetStatus()
				r.setCurrentFilePath("")
			}
		}()
	}
	wg.Wait()
}
