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

	// Fake ffmpeg binary: fails on sample001.flv, creates valid output on sample002.flv.
	fakeFFmpeg := filepath.Join(tmpDir, "fake-ffmpeg.sh")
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

	if _, statErr := os.Stat(badFLV); statErr != nil {
		t.Fatalf("expected failed source %s to remain on disk, stat error: %v", badFLV, statErr)
	}
	var sawGoodMP4 bool
	for _, f := range out {
		if f.Path == goodMP4 {
			sawGoodMP4 = true
		}
	}
	if !sawGoodMP4 {
		t.Fatalf("expected converted sibling %s in stage output", goodMP4)
	}
}
