package stages

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bililive-go/bililive-go/src/pipeline"
)

func writeFakeFFmpeg(t *testing.T, dir string) string {
	t.Helper()
	fakeFFmpeg := filepath.Join(dir, "fake-ffmpeg.sh")
	script := `#!/bin/sh
input=""
prev=""
last=""
for arg in "$@"; do
  if [ "$prev" = "-i" ]; then
    input="$arg"
  fi
  prev="$arg"
  last="$arg"
done
# probeInput calls end with -i <input>; keep probes read-only.
[ "$last" = "$input" ] && exit 1
case "$input" in
  *sample001.flv)
    echo "dimensions not set" >&2
    exit 1
    ;;
  *sample002.flv)
    printf 'fake-mp4-content' > "$last"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeFFmpeg
}

func TestConvertMp4Stage_ContinuesAfterSingleSegmentFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub script test is unix-only")
	}

	tmpDir := t.TempDir()
	badFLV := filepath.Join(tmpDir, "sample001.flv")
	goodFLV := filepath.Join(tmpDir, "sample002.flv")
	if err := os.WriteFile(badFLV, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodFLV, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := writeFakeFFmpeg(t, tmpDir)

	stage := &ConvertMp4Stage{
		deleteSource: true,
	}
	ctx := &pipeline.PipelineContext{
		Ctx:        context.Background(),
		FFmpegPath: fakeFFmpeg,
	}
	input := []pipeline.FileInfo{
		{Path: badFLV, Type: pipeline.FileTypeVideo, Deletable: true},
		{Path: goodFLV, Type: pipeline.FileTypeVideo},
	}

	out, err := stage.Execute(ctx, input)
	if err == nil {
		t.Fatalf("expected partial failure error, got nil")
	}
	if !strings.Contains(err.Error(), "sample001.flv") {
		t.Fatalf("expected error to mention failed segment sample001.flv, got: %v", err)
	}

	goodMP4 := filepath.Join(tmpDir, "sample002.mp4")
	if _, statErr := os.Stat(goodMP4); statErr != nil {
		t.Fatalf("expected healthy sibling %s to be converted, stat error: %v", goodMP4, statErr)
	}

	// Both source FLVs must remain intact byte-for-byte.
	if b, readErr := os.ReadFile(badFLV); readErr != nil || string(b) != "bad" {
		t.Fatalf("expected %s to keep original bytes, got %q (err=%v)", badFLV, string(b), readErr)
	}
	if b, readErr := os.ReadFile(goodFLV); readErr != nil || string(b) != "good" {
		t.Fatalf("expected %s to keep original bytes, got %q (err=%v)", goodFLV, string(b), readErr)
	}

	var sawGoodMP4 bool
	for _, f := range out {
		if f.Path == goodMP4 && f.SourcePath == goodFLV {
			sawGoodMP4 = true
		}
	}
	if !sawGoodMP4 {
		t.Fatalf("expected converted sibling %s with SourcePath %s in stage output", goodMP4, goodFLV)
	}
}

func TestExecutor_RecordsPartialConvertMp4OutputOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub script test is unix-only")
	}

	tmpDir := t.TempDir()
	badFLV := filepath.Join(tmpDir, "sample001.flv")
	goodFLV := filepath.Join(tmpDir, "sample002.flv")
	if err := os.WriteFile(badFLV, []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodFLV, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFFmpeg := writeFakeFFmpeg(t, tmpDir)
	exec := pipeline.NewExecutor(nil)
	RegisterBuiltinStages(exec)
	enabled := true
	cfg := &pipeline.PipelineConfig{
		Stages: []pipeline.StageConfig{
			{
				Name:    pipeline.StageNameConvertMp4,
				Enabled: &enabled,
				Options: map[string]any{"delete_source": true},
			},
		},
	}
	ctx := &pipeline.PipelineContext{
		Ctx:        context.Background(),
		FFmpegPath: fakeFFmpeg,
	}
	input := []pipeline.FileInfo{
		{Path: badFLV, Type: pipeline.FileTypeVideo},
		{Path: goodFLV, Type: pipeline.FileTypeVideo},
	}

	results, err := exec.Execute(ctx, cfg, input, 0, nil, nil)
	if err == nil {
		t.Fatalf("expected executor error on partial convert_mp4 failure, got nil")
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 stage result, got %d", len(results))
	}
	if results[0].Status != pipeline.StageStatusFailed {
		t.Fatalf("expected stage status failed, got %s", results[0].Status)
	}

	goodMP4 := filepath.Join(tmpDir, "sample002.mp4")
	var sawGoodMP4 bool
	for _, f := range results[0].OutputFiles {
		if f.Path == goodMP4 && f.SourcePath == goodFLV {
			sawGoodMP4 = true
		}
	}
	if !sawGoodMP4 {
		t.Fatalf("expected failed stage OutputFiles to include %s with SourcePath %s, got %+v", goodMP4, goodFLV, results[0].OutputFiles)
	}

	// Both source FLVs must remain on disk (deleteMarkedFiles must not run on failure).
	if b, readErr := os.ReadFile(badFLV); readErr != nil || string(b) != "bad" {
		t.Fatalf("expected %s to remain intact on disk, got %q (err=%v)", badFLV, string(b), readErr)
	}
	if b, readErr := os.ReadFile(goodFLV); readErr != nil || string(b) != "good" {
		t.Fatalf("expected %s to remain intact on disk, got %q (err=%v)", goodFLV, string(b), readErr)
	}
}
