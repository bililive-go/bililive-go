package stages

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/stretchr/testify/require"
)

func TestFailedRepairKeepsDiagnosticsAndOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "坏文件.flv")
	data := []byte("FLV")
	require.NoError(t, os.WriteFile(path, data, 0644))
	executor := pipeline.NewExecutor(nil)
	RegisterBuiltinStages(executor)
	cfg := &pipeline.PipelineConfig{Stages: []pipeline.StageConfig{
		{Name: pipeline.StageNameFixFlv},
		{Name: pipeline.StageNameConvertMp4, Options: map[string]any{pipeline.OptionDeleteSource: true}},
	}}
	results, err := executor.Execute(&pipeline.PipelineContext{Ctx: t.Context()}, cfg,
		[]pipeline.FileInfo{pipeline.NewVideoFileInfo(path)}, 0, nil, nil)
	require.ErrorContains(t, err, "文件头")
	require.Len(t, results, 1)
	require.Equal(t, pipeline.StageStatusFailed, results[0].Status)
	require.Contains(t, results[0].Logs, "RSS")
	require.Contains(t, results[0].Logs, "耗时")
	require.Contains(t, results[0].Logs, "修复失败")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)
}
