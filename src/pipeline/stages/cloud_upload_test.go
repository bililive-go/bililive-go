package stages

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/openlist"
	"github.com/stretchr/testify/require"
)

func TestCloudUploadCleanup(t *testing.T) {
	// 只模拟 OpenList 的响应，上传、配置转换和管道清理均走实际代码。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("File-Path") == "/test/fail.mp4" {
			http.Error(w, "模拟上传失败", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"code":200}`)
	}))
	defer server.Close()
	defer openlist.SetGlobalManager(openlist.GetGlobalManager())
	defer configs.SetCurrentConfig(configs.GetCurrentConfig())
	openlist.SetGlobalManager(openlist.NewManager(t.TempDir(), server.Listener.Addr().(*net.TCPAddr).Port))
	cfg := configs.NewConfig()
	cfg.OutPutPath = t.TempDir()
	cfg.OpenList.Token = "test"
	configs.SetCurrentConfig(cfg)

	for _, tc := range []struct {
		name                   string
		timing                 configs.UploadTiming
		deleteAfter, deleteAll bool
		failUpload, cancel     bool
		parallel, siblingVideo bool
		keepVideo, keepOther   bool
	}{
		{name: "默认保留", keepVideo: true, keepOther: true},
		{name: "仅删上传文件", deleteAfter: true, keepOther: true},
		{name: "删除全部", deleteAll: true},
		{name: "保留其他视频的字幕", deleteAfter: true, siblingVideo: true, keepOther: true},
		{name: "并行上传合并清理标记", deleteAfter: true, parallel: true, keepOther: true},
		{name: "并行上传不要求清理", parallel: true, keepVideo: true, keepOther: true},
		{name: "先上传再处理忽略删除开关", timing: configs.UploadTimingImmediate, deleteAfter: true, deleteAll: true, keepVideo: true, keepOther: true},
		{name: "部分上传失败", deleteAfter: true, failUpload: true, keepVideo: true, keepOther: true},
		{name: "上传后取消", deleteAll: true, cancel: true, keepVideo: true, keepOther: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			video, other := filepath.Join(dir, "clip.mp4"), filepath.Join(dir, "notes.txt")
			ass := filepath.Join(dir, "clip.ass")
			for _, path := range []string{video, other, ass} {
				require.NoError(t, os.WriteFile(path, []byte("内容"), 0600))
			}
			files := []pipeline.FileInfo{pipeline.NewVideoFileInfo(video), {Path: other, Type: pipeline.FileTypeOther}}
			files[0].Metadata = map[string]any{"origin": "test"}
			if tc.siblingVideo {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "clip.flv"), []byte("原片"), 0600))
			}
			if tc.failUpload {
				path := filepath.Join(dir, "fail.mp4")
				require.NoError(t, os.WriteFile(path, []byte("内容"), 0600))
				files = append(files, pipeline.NewVideoFileInfo(path))
			}
			config := pipeline.ConvertLegacyConfig(&configs.OnRecordFinished{
				UploadTiming: tc.timing,
				CloudUpload: configs.CloudUpload{
					Enable: true, StorageName: "test", UploadPathTmpl: "/{{ .FileName }}",
					DeleteAfterUpload: tc.deleteAfter, DeleteAllAfterUpload: tc.deleteAll,
				},
			})
			if tc.parallel {
				config.Stages = []pipeline.StageConfig{{Parallel: []pipeline.StageConfig{
					{Name: "passthrough"},
					{Name: pipeline.StageNameCloudUpload, Options: map[string]any{
						pipeline.OptionStorage: "backup", pipeline.OptionFileTypes: []string{"video"},
					}},
					config.Stages[0],
				}}}
			}
			executor := pipeline.NewExecutor(nil)
			RegisterBuiltinStages(executor)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pc := &pipeline.PipelineContext{Ctx: ctx, Logger: livelogger.New(livelogger.DefaultBufferSize, nil)}
			results, err := executor.Execute(pc, config, files, 0, nil, func(_ int, result pipeline.StageResult) {
				require.FileExists(t, video, "管道结束前必须可以读取视频")
				require.Nil(t, result.InputFiles[0].Metadata["uploaded"], "不能改写重试时的输入")
				if tc.deleteAfter && !tc.deleteAll {
					require.False(t, result.OutputFiles[0].Deletable, "后续自定义命令仍需处理成品")
				}
				if tc.cancel {
					cancel()
				}
			})
			if tc.failUpload {
				require.ErrorContains(t, err, "部分文件上传失败")
				require.FileExists(t, files[2].Path)
			} else if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(pc.LastStageFiles), 2)
				require.Equal(t, true, pc.LastStageFiles[0].Metadata["uploaded"], "摘要应保留上传状态")
				require.NotEqual(t, true, pc.LastStageFiles[1].Metadata["uploaded"])
				var kept []string
				for _, f := range results[0].OutputFiles {
					kept = append(kept, f.Path)
				}
				require.Equal(t, tc.keepVideo, slices.Contains(kept, video))
				require.Equal(t, tc.keepOther, slices.Contains(kept, other))
			}
			for path, keep := range map[string]bool{video: tc.keepVideo, ass: tc.keepVideo || tc.siblingVideo, other: tc.keepOther} {
				if keep {
					require.FileExists(t, path)
				} else {
					require.NoFileExists(t, path)
				}
			}
		})
	}
}
