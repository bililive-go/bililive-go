package recorders

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/pkg/streamprobe"
)

func TestStreamFormatDetectionPrefersExplicitFormatAndHandlesMixedPaths(t *testing.T) {
	hlsWithFlvDir, err := url.Parse("https://cdn.example.com/archive.flv/index.M3U8?token=1")
	require.NoError(t, err)
	plainFlv, err := url.Parse("https://cdn.example.com/live/room.FLV?token=1")
	require.NoError(t, err)
	opaqueURL, err := url.Parse("https://cdn.example.com/live/channel")
	require.NoError(t, err)

	// 路径中含 .flv 目录但实际为 .M3U8 播放列表：无论显式 Format 或按 URL 推断都不应被判为 FLV
	assert.False(t, streamprobe.IsStreamFLV(hlsWithFlvDir))
	assert.True(t, streamprobe.IsStreamHLS(hlsWithFlvDir))
	assert.False(t, isStreamFLV("hls", hlsWithFlvDir))
	assert.True(t, isStreamHLS("hls", hlsWithFlvDir))
	assert.False(t, isStreamFLV("", hlsWithFlvDir))
	assert.True(t, isStreamHLS("", hlsWithFlvDir))

	// 显式 Format 优先于 URL 推断
	assert.False(t, isStreamFLV("hls", plainFlv))
	assert.True(t, isStreamHLS("hls", plainFlv))
	assert.True(t, isStreamFLV("flv", opaqueURL))
	assert.False(t, isStreamHLS("flv", opaqueURL))

	// 显式 Format 缺失时按 URL 推断
	assert.True(t, isStreamFLV("", plainFlv))
	assert.False(t, isStreamHLS("", plainFlv))
}
