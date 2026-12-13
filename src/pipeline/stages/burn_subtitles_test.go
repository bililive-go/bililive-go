package stages

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/pipeline"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
)

func TestBurnSubtitlesUppercaseMKVDeleteSource(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil && os.Getenv("BGO_REQUIRE_MEDIA_TESTS") != "1" {
		t.Skip("字幕烧录测试需要 FFmpeg")
	}
	require.NoError(t, err)
	dir := t.TempDir()
	source := filepath.Join(dir, "clip.01.MKV")
	target := filepath.Join(dir, "clip.01.burned.mkv")
	run := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), ffmpeg, args...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run("-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=160x120:rate=5:duration=1", "-c:v", "libx264", source)
	const ass = `[Script Info]
ScriptType: v4.00+
[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, Bold, Italic, Alignment
Style: Default,Arial,20,&H00FFFFFF,0,0,2
[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:00.80,Default,,0,0,0,,字幕
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "clip.01.ass"), []byte(ass), 0o600))
	executor := pipeline.NewExecutor(nil)
	executor.RegisterStage(pipeline.StageNameBurnSubtitles, NewBurnSubtitlesStage)
	ctx := &pipeline.PipelineContext{Ctx: t.Context(), FFmpegPath: ffmpeg, Logger: livelogger.New(0, nil)}
	cfg := &pipeline.PipelineConfig{Stages: []pipeline.StageConfig{{
		Name:    pipeline.StageNameBurnSubtitles,
		Options: map[string]any{pipeline.OptionBurnDeleteSource: true},
	}}}
	_, err = executor.Execute(ctx, cfg, []pipeline.FileInfo{pipeline.NewVideoFileInfo(source)}, 0, nil, nil)
	require.NoError(t, err)
	require.NoFileExists(t, source)
	require.FileExists(t, target)
	run("-nostdin", "-v", "error", "-xerror", "-i", target, "-map", "0:v:0", "-abort_on", "empty_output", "-f", "null", "-")
}
