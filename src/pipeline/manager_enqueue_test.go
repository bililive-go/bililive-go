package pipeline

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestManagerEnqueueTask_AllowsPersistenceAfterRootCtxCanceledUntilClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore 失败: %v", err)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	mgr := NewManager(rootCtx, store, &ManagerConfig{
		MaxConcurrent: 1,
		PollInterval:  time.Hour,
	}, nil)

	// 模拟应用退出时先取消 rootCtx，但 PipelineManager 尚未 Close
	rootCancel()

	task := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameFixFlv}}},
		[]FileInfo{{Path: "/tmp/test.flv", Size: 128, Type: FileTypeVideo}},
	)
	if err := mgr.EnqueueTask(task, nil); err != nil {
		t.Fatalf("rootCtx 取消后、Close 前入队不应失败: %v", err)
	}
	if task.ID == 0 {
		t.Fatal("入队成功应分配非零 task.ID")
	}

	mgr.Close(context.Background())

	// Close 后再入队应返回明确的关闭错误
	taskAfterClose := NewPipelineTask(
		RecordInfo{Platform: "测试", HostName: "主播", RoomName: "房间"},
		&PipelineConfig{Stages: []StageConfig{{Name: StageNameFixFlv}}},
		[]FileInfo{{Path: "/tmp/test2.flv", Size: 128, Type: FileTypeVideo}},
	)
	if err := mgr.EnqueueTask(taskAfterClose, nil); err == nil {
		t.Fatal("PipelineManager.Close 后再入队应返回错误")
	}

	// 重新打开数据库确认第一个任务已持久化且为 pending
	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("重新打开数据库失败: %v", err)
	}
	defer reopened.Close()

	tasks, err := reopened.ListTasks(context.Background(), TaskFilter{})
	if err != nil {
		t.Fatalf("ListTasks 失败: %v", err)
	}
	if len(tasks) != 1 || tasks[0].Status != PipelineStatusPending {
		t.Fatalf("期望持久化 1 个 pending 任务，实际: %+v", tasks)
	}
}
