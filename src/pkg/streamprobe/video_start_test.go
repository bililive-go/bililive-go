package streamprobe

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRequireVideoFrame(t *testing.T) {
	for _, tt := range []struct {
		name  string
		tag   testTag
		video bool
	}{
		{"音频", audioTag(40, 1), false},
		{"仅视频配置", videoConfigTag(40), false},
		{"视频配置结束", testTag{tagType: flvTagVideo, body: []byte{0x17, 2, 0, 0, 0, 1}}, false},
		{"AVC", videoTag(40, true, 1), true},
		{"HEVC", testTag{tagType: flvTagVideo, body: []byte{0x1c, 1, 0, 0, 0, 1}}, true},
		{"增强型HEVC", testTag{tagType: flvTagVideo, body: []byte{0x93, 'h', 'v', 'c', '1', 1}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := flvStream(append(connectionStart(), tt.tag)...)
			_, _, err := parseFLVStreamInfo(bytes.NewReader(data), maxProbeTags, true)
			if tt.video {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			_, _, err = parseFLVStreamInfo(bytes.NewReader(data), maxProbeTags, false)
			require.NoError(t, err)
		})
	}
}

func TestVideoStartTimeout(t *testing.T) {
	upstream := newFakeUpstream(t, sendThen(flvStream(connectionStart()...), func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	u, err := url.Parse(upstream.URL + "/stream.flv")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	probe := New(Config{UpstreamURL: u, VideoStartTimeout: 150 * time.Millisecond})
	defer probe.Stop()
	require.Error(t, probe.Start(ctx))
	require.NoError(t, ctx.Err())
	require.Nil(t, probe.LocalURL())
}
