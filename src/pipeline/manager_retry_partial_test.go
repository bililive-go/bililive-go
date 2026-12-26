package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetryTaskFromStage_PreservesPartialOutputs(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore failed: %v", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	mgr := NewManager(rootCtx, store, &ManagerConfig{
		MaxConcurrent: 0, // 断言期间禁止后台自动执行
		PollInterval:  time.Hour,
	}, nil)
	defer mgr.Close(context.Background())

	badFLV := filepath.Join(tmpDir, "sample001.flv")
	goodFLV := filepath.Join(tmpDir, "sample002.flv")
	goodMP4 := filepath.Join(tmpDir, "sample002.mp4")
	if err := os.WriteFile(badFLV, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodFLV, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodMP4, []byte("user-edited-mp4"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameConvertMp4}}},
		[]FileInfo{
			{Path: badFLV, Type: FileTypeVideo},
			{Path: goodFLV, Type: FileTypeVideo},
		},
	)
	task.Status = PipelineStatusFailed
	task.StageResults = []StageResult{
		{
			StageName: StageNameConvertMp4,
			Status:    StageStatusFailed,
			InputFiles: []FileInfo{
				{Path: badFLV, Type: FileTypeVideo},
				{Path: goodFLV, Type: FileTypeVideo},
			},
			OutputFiles: []FileInfo{
				{Path: badFLV, Type: FileTypeVideo, Deletable: false},
				{Path: goodMP4, Type: FileTypeVideo, SourcePath: goodFLV},
				{Path: goodFLV, Type: FileTypeVideo, Deletable: true},
			},
			ErrorMessage: "ffmpeg conversion failed",
		},
	}
	if err := store.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	if err := mgr.RetryTaskFromStage(task.ID, StageNameConvertMp4); err != nil {
		t.Fatalf("RetryTaskFromStage failed: %v", err)
	}

	updated, err := store.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if len(updated.CurrentFiles) != 3 {
		t.Fatalf("expected 3 retry input files (failed flv + converted mp4 + deletable source flv), got %+v", updated.CurrentFiles)
	}
	if updated.CurrentFiles[0].Path != badFLV || updated.CurrentFiles[1].Path != goodMP4 || updated.CurrentFiles[2].Path != goodFLV || !updated.CurrentFiles[2].Deletable {
		t.Fatalf("expected retry inputs [%s, %s, %s(deletable)], got %+v", badFLV, goodMP4, goodFLV, updated.CurrentFiles)
	}
}

func TestRetryTaskFromStage_DoesNotReplaceVideoWithExtractedCover(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore failed: %v", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	mgr := NewManager(rootCtx, store, &ManagerConfig{
		MaxConcurrent: 0,
		PollInterval:  time.Hour,
	}, nil)
	defer mgr.Close(context.Background())

	videoMP4 := filepath.Join(tmpDir, "sample001.mp4")
	coverJPG := filepath.Join(tmpDir, "sample001.jpg")
	if err := os.WriteFile(videoMP4, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coverJPG, []byte("cover"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameCloudUpload}}},
		[]FileInfo{
			{Path: videoMP4, Type: FileTypeVideo},
			{Path: coverJPG, Type: FileTypeCover, SourcePath: videoMP4},
		},
	)
	task.Status = PipelineStatusFailed
	task.StageResults = []StageResult{
		{
			StageName: StageNameCloudUpload,
			Status:    StageStatusFailed,
			InputFiles: []FileInfo{
				{Path: videoMP4, Type: FileTypeVideo},
				{Path: coverJPG, Type: FileTypeCover, SourcePath: videoMP4},
			},
			OutputFiles: []FileInfo{
				{Path: videoMP4, Type: FileTypeVideo},
				{Path: coverJPG, Type: FileTypeCover, SourcePath: videoMP4},
			},
			ErrorMessage: "upload failed",
		},
	}
	if err := store.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	if err := mgr.RetryTaskFromStage(task.ID, StageNameCloudUpload); err != nil {
		t.Fatalf("RetryTaskFromStage failed: %v", err)
	}

	updated, err := store.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if len(updated.CurrentFiles) != 2 {
		t.Fatalf("expected 2 retry input files, got %+v", updated.CurrentFiles)
	}
	if updated.CurrentFiles[0].Path != videoMP4 || updated.CurrentFiles[1].Path != coverJPG {
		t.Fatalf("expected retry inputs [%s, %s], got %+v", videoMP4, coverJPG, updated.CurrentFiles)
	}
}

func TestRetryTaskFromStage_PreservesNonDeletableSourceAndDeduplicatesMultiRound(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore failed: %v", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	mgr := NewManager(rootCtx, store, &ManagerConfig{
		MaxConcurrent: 0,
		PollInterval:  time.Hour,
	}, nil)
	defer mgr.Close(context.Background())

	seg1FLV := filepath.Join(tmpDir, "seg1.flv")
	seg1MP4 := filepath.Join(tmpDir, "seg1.mp4")
	seg2FLV := filepath.Join(tmpDir, "seg2.flv")
	seg2MP4 := filepath.Join(tmpDir, "seg2.mp4")
	seg3FLV := filepath.Join(tmpDir, "seg3.flv")
	for _, p := range []string{seg1FLV, seg1MP4, seg2FLV, seg2MP4, seg3FLV} {
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 模拟第二轮部分失败场景：
	// - seg1 已在第一轮转换完成（seg1MP4 与标记 Deletable=true 的 seg1FLV 均位于 InputFiles 中）
	// - seg2 在第二轮转换成功，且 delete_source=false（Deletable=false）
	// - seg3 在第二轮转换失败
	task := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameConvertMp4}}},
		[]FileInfo{
			{Path: seg1FLV, Type: FileTypeVideo},
			{Path: seg2FLV, Type: FileTypeVideo},
			{Path: seg3FLV, Type: FileTypeVideo},
		},
	)
	task.Status = PipelineStatusFailed
	task.StageResults = []StageResult{
		{
			StageName: StageNameConvertMp4,
			Status:    StageStatusFailed,
			InputFiles: []FileInfo{
				{Path: seg1MP4, Type: FileTypeVideo, SourcePath: seg1FLV},
				{Path: seg1FLV, Type: FileTypeVideo, Deletable: true},
				{Path: seg2FLV, Type: FileTypeVideo},
				{Path: seg3FLV, Type: FileTypeVideo},
			},
			OutputFiles: []FileInfo{
				{Path: seg1MP4, Type: FileTypeVideo, SourcePath: seg1FLV},
				{Path: seg1FLV, Type: FileTypeVideo, Deletable: true},
				{Path: seg2MP4, Type: FileTypeVideo, SourcePath: seg2FLV},
				{Path: seg2FLV, Type: FileTypeVideo, Deletable: false},
				{Path: seg3FLV, Type: FileTypeVideo, Deletable: false},
			},
			ErrorMessage: "seg3 failed",
		},
	}
	if err := store.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	if err := mgr.RetryTaskFromStage(task.ID, StageNameConvertMp4); err != nil {
		t.Fatalf("RetryTaskFromStage failed: %v", err)
	}

	updated, err := store.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	wantPaths := []string{seg1MP4, seg1FLV, seg2MP4, seg2FLV, seg3FLV}
	if len(updated.CurrentFiles) != len(wantPaths) {
		t.Fatalf("expected %d unique retry inputs, got %+v", len(wantPaths), updated.CurrentFiles)
	}
	for i, want := range wantPaths {
		if updated.CurrentFiles[i].Path != want {
			t.Fatalf("index %d: want %s, got %s (all: %+v)", i, want, updated.CurrentFiles[i].Path, updated.CurrentFiles)
		}
	}
	if !updated.CurrentFiles[1].Deletable || updated.CurrentFiles[3].Deletable {
		t.Fatalf("unexpected Deletable flags: seg1=%v seg2=%v", updated.CurrentFiles[1].Deletable, updated.CurrentFiles[3].Deletable)
	}
}

func TestRetryTaskFromStageDropsMissingReusedMP4WhenSourceExists(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore failed: %v", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	mgr := NewManager(rootCtx, store, &ManagerConfig{
		MaxConcurrent: 0,
		PollInterval:  time.Hour,
	}, nil)
	defer mgr.Close(context.Background())

	seg1FLV := filepath.Join(tmpDir, "seg1.flv")
	seg2FLV := filepath.Join(tmpDir, "seg2.flv")
	seg1MP4 := filepath.Join(tmpDir, "seg1.mp4") // 模拟用户已手动删除的复用 MP4

	for _, f := range []string{seg1FLV, seg2FLV} {
		if err := os.WriteFile(f, []byte("flv"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 模拟多轮部分失败重试后，用户删除了先前复用的 seg1.mp4，但源文件 seg1.flv 仍存在
	task := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameConvertMp4}}},
		[]FileInfo{
			{Path: seg1FLV, Type: FileTypeVideo},
			{Path: seg2FLV, Type: FileTypeVideo},
		},
	)
	task.Status = PipelineStatusFailed
	task.StageResults = []StageResult{
		{
			StageName: StageNameConvertMp4,
			Status:    StageStatusFailed,
			InputFiles: []FileInfo{
				{Path: seg1MP4, Type: FileTypeVideo, SourcePath: seg1FLV},
				{Path: seg1FLV, Type: FileTypeVideo, Deletable: true},
				{Path: seg2FLV, Type: FileTypeVideo},
			},
			OutputFiles: []FileInfo{
				{Path: seg1MP4, Type: FileTypeVideo, SourcePath: seg1FLV},
				{Path: seg1FLV, Type: FileTypeVideo, Deletable: true},
				{Path: seg2FLV, Type: FileTypeVideo},
			},
			ErrorMessage: "seg2 failed",
		},
	}
	if err := store.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	if err := mgr.RetryTaskFromStage(task.ID, StageNameConvertMp4); err != nil {
		t.Fatalf("RetryTaskFromStage failed: %v", err)
	}

	updated, err := store.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	wantPaths := []string{seg1FLV, seg2FLV}
	if len(updated.CurrentFiles) != len(wantPaths) {
		t.Fatalf("expected missing reused MP4 to be dropped, got %+v", updated.CurrentFiles)
	}
	for i, want := range wantPaths {
		if updated.CurrentFiles[i].Path != want {
			t.Fatalf("index %d: want %s, got %s", i, want, updated.CurrentFiles[i].Path)
		}
	}
}
