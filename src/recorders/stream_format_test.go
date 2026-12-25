package recorders

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bililive-go/bililive-go/src/configs"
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

	// 统一格式规范化（供 saveCurrentStreamInfo / updateAvailableStreams 复用）
	assert.Equal(t, "hls", detectStreamFormat("", hlsWithFlvDir))
	assert.Equal(t, "flv", detectStreamFormat("", plainFlv))
	assert.Equal(t, "hls", detectStreamFormat("HLS", plainFlv))
	assert.Equal(t, "fmp4", detectStreamFormat("fmp4", opaqueURL))
	assert.Equal(t, "", detectStreamFormat("", opaqueURL))
}

func TestShouldSegmentFLV(t *testing.T) {
	feature := configs.Feature{EnableFlvProxySegment: true}
	for _, tc := range []struct {
		rawURL, format string
		want           bool
	}{
		{"https://cdn.example.com/live", " FLV ", true},
		{"http://cdn.example.com/live.FLV?token=123", "", true},
		{"https://cdn.example.com/live?FORMAT=FLV", "", true},
		{"https://cdn.example.com/live.flv", "hls", false},
		{"https://cdn.example.com/live.flv/index.m3u8?format=flv", "", false},
		{"https://cdn.example.com/live?format=flv", "fmp4", false},
		{"https://cdn.example.com/live?other_format=flv", "", false},
		{"https://cdn.example.com/live", "", false},
		{"rtmp://cdn.example.com/live.flv", "flv", false},
	} {
		u, err := url.Parse(tc.rawURL)
		require.NoError(t, err)
		assert.Equal(t, tc.want, shouldSegmentFLV(feature, tc.format, u), "%s %q", tc.rawURL, tc.format)
	}
	u, err := url.Parse("http://cdn.example.com/live.flv")
	require.NoError(t, err)
	assert.False(t, shouldSegmentFLV(configs.Feature{}, "flv", u))
	feature.DownloaderType = configs.DownloaderNative
	assert.False(t, shouldSegmentFLV(feature, "flv", u))
	feature.DownloaderType = configs.DownloaderBililiveRecorder
	assert.False(t, shouldSegmentFLV(feature, "flv", u))
}

func TestReplaceFileExt(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		ext      string
		want     string
	}{
		{name: "标准 flv 换 ts", fileName: "/recordings/room.flv", ext: ".ts", want: "/recordings/room.ts"},
		{name: "ts 换 aac", fileName: "/recordings/room.ts", ext: ".aac", want: "/recordings/room.aac"},
		{name: "无后缀追加 ts", fileName: "/recordings/room", ext: ".ts", want: "/recordings/room.ts"},
		{name: "父目录含点且无后缀", fileName: "/data/v1.0/room", ext: ".aac", want: "/data/v1.0/room.aac"},
		{name: "极短文件名不越界", fileName: "a", ext: ".ts", want: "a.ts"},
		{name: "较长后缀正确替换", fileName: "/recordings/room.mpegts", ext: ".ts", want: "/recordings/room.ts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, replaceFileExt(tt.fileName, tt.ext))
		})
	}
}
