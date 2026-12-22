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
		MaxConcurrent: 0, // prevent background execution during assertion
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
