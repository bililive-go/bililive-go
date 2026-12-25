package pipeline

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/stretchr/testify/require"
)

func TestInterruptedRepairRestartAndSkip(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "pipeline.db")
	store, err := NewSQLiteStore(dbPath)
	require.NoError(t, err)
	path := createTempFile(t, t.TempDir(), "原片.flv")
	disabled := false
	conf := &PipelineConfig{Stages: []StageConfig{
		{Name: StageNameCustomCmd, Enabled: &disabled},
		{Name: StageNameCloudUpload},
		{Name: StageNameFixFlv},
		{Name: StageNameConvertMp4},
	}}
	task := NewPipelineTask(RecordInfo{}, conf, []FileInfo{NewVideoFileInfo(path)})
	task.MarkStarted()
	task.CurrentStage = 1
	task.AddStageResult(StageResult{
		StageIndex: 0, StageName: StageNameCloudUpload, Status: StageStatusCompleted, OutputFiles: task.CurrentFiles,
	})
	require.NoError(t, store.CreateTask(ctx, task))
	require.NoError(t, store.Close())

	// 模拟旧版本在修复时被杀，重启后仍使用保存的阶段配置。
	store, err = NewSQLiteStore(dbPath)
	require.NoError(t, err)
	m := NewManager(ctx, store, &ManagerConfig{PollInterval: time.Hour}, nil)
	defer m.Close(ctx)
	var repairRuns, convertRuns atomic.Int32
	m.RegisterStage(StageNameFixFlv, func(StageConfig) (Stage, error) {
		repairRuns.Add(1)
		return nil, os.ErrInvalid
	})
	m.RegisterStage(StageNameConvertMp4, func(StageConfig) (Stage, error) {
		return &mockStage{name: StageNameConvertMp4, executeFn: func(_ *PipelineContext, files []FileInfo) ([]FileInfo, error) {
			convertRuns.Add(1)
			return files, nil
		}}, nil
	})
	require.NoError(t, m.Start(ctx))
	failed, err := m.GetTask(task.ID)
	require.NoError(t, err)
	require.Equal(t, PipelineStatusFailed, failed.Status)
	require.ErrorContains(t, m.RetryTaskFromStage(task.ID, StageNameConvertMp4), "not completed")
	require.Contains(t, failed.ErrorMessage, "中断")
	require.Equal(t, task.CurrentFiles, failed.CurrentFiles)
	require.Len(t, failed.StageResults, 2)
	require.Equal(t, StageStatusFailed, failed.StageResults[1].Status)
	require.Equal(t, StageNameFixFlv, failed.StageResults[1].StageName)
	require.Empty(t, mustPending(t, store))

	require.NoError(t, m.SkipFailedFLVRepair(task.ID))
	require.Eventually(t, func() bool {
		current, err := m.GetTask(task.ID)
		return err == nil && current.Status == PipelineStatusCompleted
	}, 5*time.Second, 10*time.Millisecond)
	done, err := m.GetTask(task.ID)
	require.NoError(t, err)
	require.Equal(t, task.CurrentFiles, done.CurrentFiles)
	require.Len(t, done.StageResults, 3)
	require.Equal(t, StageStatusCompleted, done.StageResults[0].Status)
	require.Equal(t, StageStatusSkipped, done.StageResults[1].Status)
	require.Equal(t, StageStatusCompleted, done.StageResults[2].Status)
	require.Zero(t, repairRuns.Load())
	require.EqualValues(t, 1, convertRuns.Load())
	require.Error(t, m.SkipFailedFLVRepair(task.ID))
	require.FileExists(t, path)
}

func mustPending(t *testing.T, s Store) []*PipelineTask {
	t.Helper()
	tasks, err := s.GetPendingTasks(t.Context(), 10)
	require.NoError(t, err)
	return tasks
}

func TestRecoverRunningTasks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stage     string
		completed bool
		status    PipelineStatus
		index     int
	}{
		{"修复中断", StageNameFixFlv, false, PipelineStatusFailed, 0},
		{"修复已完成", StageNameFixFlv, true, PipelineStatusPending, 1},
		{"其他阶段正常恢复", StageNameCustomCmd, false, PipelineStatusPending, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewMemoryStore()
			task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{
				{Name: tc.stage}, {Name: StageNameConvertMp4},
			}}, []FileInfo{NewVideoFileInfo(filepath.Join(t.TempDir(), "不存在.flv"))})
			task.MarkStarted()
			if tc.completed {
				task.AddStageResult(StageResult{StageName: tc.stage, Status: StageStatusCompleted, OutputFiles: task.CurrentFiles})
			}
			require.NoError(t, s.CreateTask(t.Context(), task))
			require.NoError(t, s.ResetRunningTasks(t.Context()))
			require.NoError(t, s.ResetRunningTasks(t.Context()))
			got, err := s.GetTask(t.Context(), task.ID)
			require.NoError(t, err)
			require.Equal(t, tc.status, got.Status)
			require.Equal(t, tc.index, got.CurrentStage)
			require.Equal(t, task.CurrentFiles, got.CurrentFiles)
			if tc.status == PipelineStatusFailed {
				m := NewManager(t.Context(), s, nil, nil)
				defer m.Close(t.Context())
				require.ErrorContains(t, m.SkipFailedFLVRepair(task.ID), "输入文件不可用")
			}
		})
	}
}

func TestDisabledRepairNotAddedToNewTasks(t *testing.T) {
	cfg := GetEffectivePipelineConfig(&configs.OnRecordFinished{FixFlvAtFirst: false, ConvertToMp4: true})
	require.Len(t, cfg.Stages, 1)
	require.Equal(t, StageNameConvertMp4, cfg.Stages[0].Name)
}

func TestRepairGracefulShutdown(t *testing.T) {
	db := filepath.Join(t.TempDir(), "tasks.db")
	store, err := NewSQLiteStore(db)
	require.NoError(t, err)
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{
		{Name: StageNameFixFlv}, {Name: StageNameConvertMp4},
	}}, []FileInfo{NewVideoFileInfo(createTempFile(t, t.TempDir(), "输入.flv"))})
	require.NoError(t, store.CreateTask(t.Context(), task))
	m := NewManager(t.Context(), store, nil, nil)
	started := make(chan struct{})
	m.RegisterStage(StageNameFixFlv, func(StageConfig) (Stage, error) {
		return &mockStage{name: StageNameFixFlv, executeFn: func(ctx *PipelineContext, files []FileInfo) ([]FileInfo, error) {
			close(started)
			<-ctx.Ctx.Done()
			return nil, ctx.Ctx.Err()
		}}, nil
	})
	require.NoError(t, m.Start(t.Context()))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		m.Close(t.Context())
		t.Fatal("修复未开始")
	}
	m.Close(t.Context())

	reopened, err := NewSQLiteStore(db)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.ResetRunningTasks(t.Context()))
	got, err := reopened.GetTask(t.Context(), task.ID)
	require.NoError(t, err)
	require.Equal(t, PipelineStatusPending, got.Status)
	require.Zero(t, got.CurrentStage)
	require.Empty(t, got.StageResults)
	require.Equal(t, task.CurrentFiles, got.CurrentFiles)
}

func TestRecoverSavedRepairBeforeSourceCleanup(t *testing.T) {
	dir := t.TempDir()
	input := NewVideoFileInfo(createTempFile(t, dir, "输入.flv"))
	parts := []FileInfo{
		NewVideoFileInfo(createTempFile(t, dir, "输入001.flv")),
		NewVideoFileInfo(createTempFile(t, dir, "输入002.flv")),
	}
	for i := range parts {
		parts[i].SourcePath = input.Path
	}
	s := NewMemoryStore()
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{
		{Name: StageNameFixFlv}, {Name: StageNameConvertMp4},
	}}, []FileInfo{input})
	task.MarkStarted()
	task.CurrentFiles = parts
	task.AddStageResult(StageResult{
		StageName: StageNameFixFlv, Status: StageStatusCompleted, InputFiles: task.InitialFiles, OutputFiles: parts,
	})
	require.NoError(t, s.CreateTask(t.Context(), task))
	require.NoError(t, s.ResetRunningTasks(t.Context()))
	got, err := s.GetTask(t.Context(), task.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.CurrentStage)
	require.Equal(t, parts, got.CurrentFiles)
	require.Contains(t, got.StageResults[0].Logs, "保留原片")
	require.FileExists(t, input.Path)
	for _, part := range parts {
		require.FileExists(t, part.Path)
	}
}

func TestResumeLegacyUploadCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                                                  string
		parallel, disabled, immediate, missingCommand, remove bool
	}{
		{name: "串行", remove: true},
		{name: "并行", parallel: true, remove: true},
		{name: "禁用子阶段", parallel: true, disabled: true},
		{name: "先上传再处理", immediate: true},
		{name: "只有其他存储的上传记录", parallel: true, missingCommand: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewSQLiteStore(filepath.Join(dir, "任务.db"))
			require.NoError(t, err)
			m := NewManager(t.Context(), store, nil, nil)
			defer m.Close(t.Context())
			video := createTempFile(t, dir, "录制 to 1.mp4")
			cover := createTempFile(t, dir, "封面.jpg")
			files := []FileInfo{NewVideoFileInfo(video), NewCoverFileInfo(cover, video)}
			for i := range files {
				files[i].Metadata = map[string]any{"uploaded": true}
			}
			upload := StageConfig{Name: StageNameCloudUpload, Enabled: EnabledPtr(!tc.disabled), Options: map[string]any{
				OptionStorage: "存储", OptionFileTypes: []string{"video"}, OptionDeleteAfter: true,
			}}
			if tc.immediate {
				upload.Options[OptionUploadTiming] = "immediate"
			}
			if tc.parallel {
				upload = StageConfig{Parallel: []StageConfig{upload, {Name: StageNameCloudUpload, Options: map[string]any{OptionStorage: "备份"}}}}
			}
			cfg := &PipelineConfig{Stages: []StageConfig{{Name: "跳过", Enabled: EnabledPtr(false)}, upload, {Name: "finish"}}}
			task := NewPipelineTask(RecordInfo{}, cfg, files)
			task.MarkStarted()
			task.CurrentStage = 1
			cmds := []string{"upload " + video + " to 备份//录制.mp4", "upload " + cover + " to 备份//封面.jpg"}
			if !tc.missingCommand {
				cmds = append(cmds, "upload "+video+" to 存储//录制.mp4")
			}
			task.AddStageResult(StageResult{StageName: upload.Name, Status: StageStatusCompleted, OutputFiles: files, Commands: cmds})
			require.NoError(t, store.CreateTask(t.Context(), task))
			require.NoError(t, store.ResetRunningTasks(t.Context()))
			task, err = store.GetTask(t.Context(), task.ID)
			require.NoError(t, err)
			m.RegisterStage("finish", func(StageConfig) (Stage, error) {
				return &mockStage{name: "finish", executeFn: func(_ *PipelineContext, files []FileInfo) ([]FileInfo, error) { return files, nil }}, nil
			})
			m.executeTask(t.Context(), task)
			require.Equal(t, PipelineStatusCompleted, task.Status)
			require.Equal(t, true, task.LastStageFiles[0].Metadata["uploaded"])
			require.FileExists(t, cover)
			if tc.remove {
				require.NoFileExists(t, video)
			} else {
				require.FileExists(t, video)
			}
		})
	}
}

func TestRetryMissingUploadedFileRequiresCleanup(t *testing.T) {
	store := NewMemoryStore()
	m := NewManager(t.Context(), store, nil, nil)
	defer m.Close(t.Context())
	missing := NewVideoFileInfo(filepath.Join(t.TempDir(), "已上传.mp4"))
	missing.Metadata = map[string]any{"uploaded": true}
	files := []FileInfo{missing, NewVideoFileInfo(createTempFile(t, t.TempDir(), "另一个.mp4"))}
	task := NewPipelineTask(RecordInfo{}, &PipelineConfig{Stages: []StageConfig{{Name: StageNameCloudUpload}, {Name: StageNameCustomCmd}}}, files)
	task.AddStageResult(StageResult{StageName: StageNameCloudUpload, Status: StageStatusCompleted, OutputFiles: files})
	task.MarkFailed(os.ErrInvalid)
	require.NoError(t, store.CreateTask(t.Context(), task))
	require.ErrorContains(t, m.RetryTaskFromStage(task.ID, StageNameCustomCmd), "input file not found")
}

func TestResumeAfterCleanupKeepsCopy(t *testing.T) {
	// 重试会先过滤已被清理的原片。剩下的同名副本不是该阶段新产生的替换文件。
	src := NewVideoFileInfo(filepath.Join(t.TempDir(), "原片.mp4"))
	src.Metadata = map[string]any{"uploaded": true, MetadataDeleteAfterUpload: true}
	other := NewVideoFileInfo(createTempFile(t, t.TempDir(), "原片.mp4"))
	other.SourcePath = src.Path
	task := PipelineTask{
		PipelineConfig: &PipelineConfig{Stages: []StageConfig{{Name: "copy"}, {Name: "finish"}}},
		StageResults:   []StageResult{{StageName: "copy", Status: StageStatusCompleted, OutputFiles: []FileInfo{src, other}}},
	}
	files := task.resumeFiles([]FileInfo{other}, 1)
	require.False(t, files[0].shouldDelete())
	require.Nil(t, files[0].Metadata["uploaded"])
}
