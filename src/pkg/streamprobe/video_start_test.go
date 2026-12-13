package streamprobe

import (
	"bytes"
	"context"
	"io"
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

func TestVideoStartAfterManyAudioTags(t *testing.T) {
	// 没有脚本标签，首帧前的音频已经超过普通元数据探测的标签上限。
	tags := []testTag{videoConfigTag(0)}
	for i := 0; i < 3*maxProbeTags; i++ {
		tags = append(tags, audioTag(uint32(i*20), 1))
	}
	data := flvStream(append(tags, videoTag(2000, true, 2))...)
	info, buffered, err := parseFLVStreamInfo(bytes.NewReader(data), maxProbeTags, false)
	require.NoError(t, err)
	require.False(t, info.HasVideoFrame)
	require.Less(t, len(buffered), len(data))

	// 首帧之后上游暂停。探测应立即成功，通知回调的耗时也不能取消后续录制。
	resume := make(chan struct{})
	upstream := newFakeUpstream(t, sendThen(data, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-resume:
		case <-r.Context().Done():
		}
	}))
	u, err := url.Parse(upstream.URL + "/stream.flv")
	require.NoError(t, err)
	const timeout = 250 * time.Millisecond
	probe := New(Config{UpstreamURL: u, VideoStartTimeout: timeout, OnProbed: func(info *StreamHeaderInfo) {
		require.True(t, info.HasVideoFrame)
		time.Sleep(timeout + 20*time.Millisecond)
	}})
	defer probe.Stop()
	require.NoError(t, probe.Start(t.Context()))
	close(resume)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(probe.LocalURL().String())
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.EqualValues(t, 1, upstream.requests.Load())
}

func TestVideoStartBufferLimit(t *testing.T) {
	// 只有标签头，声明的标签体加上已缓存数据超过上限，应在分配和读取标签体之前拒绝。
	data := append(testFLVHeader(), flvTagVideo, byte(maxVideoProbeBytes>>16), 0, 0, 0, 0, 0, 0, 0, 0, 0)
	_, _, err := parseFLVStreamInfo(bytes.NewReader(data), maxProbeTags, true)
	require.ErrorContains(t, err, "超出缓冲上限")
}

func TestHLSVideoNALs(t *testing.T) {
	for _, tt := range []struct {
		name          string
		parse         func([]byte, *StreamHeaderInfo)
		config, frame []byte
	}{
		{"H264", parseH264NALUnits, []byte{0x67, 0x42}, []byte{0x65, 0x88}},
		{"H265", parseH265NALUnits, []byte{0x42, 0x01, 0x01}, []byte{0x26, 0x01, 0x80}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params := append([]byte{0, 0, 1}, tt.config...)
			var info StreamHeaderInfo
			tt.parse(params, &info)
			require.False(t, info.HasVideoFrame)
			header := append([]byte{0, 0, 1}, tt.frame[:len(tt.frame)-1]...)
			tt.parse(append(append(header, 0), params...), &info)
			require.False(t, info.HasVideoFrame)
			tt.parse(append(append(params, 0, 0, 0, 1), tt.frame...), &info)
			require.True(t, info.HasVideoFrame)
		})
	}
}
