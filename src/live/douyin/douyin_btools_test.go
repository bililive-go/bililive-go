package douyin

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDouyinStreamCandidates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/bgo/stream-info", r.URL.Path)
		assert.Equal(t, "douyin", r.URL.Query().Get("platform"))
		assert.Equal(t, "123", r.URL.Query().Get("roomId"))
		assert.Equal(t, "1", r.URL.Query().Get("streams"))
		assert.False(t, r.URL.Query().Has("dev"))
		_, _ = io.WriteString(w, `{"stream":"https://cdn/origin.flv","streams":[
			{"quality":"origin","name":"原画","format":"flv","url":"https://cdn/origin.flv","codec":"264","resolution":"720x1270","fps":30,"bitRate":2048000},
			{"quality":"origin","name":"原画","format":"hls","url":"https://cdn/origin.m3u8"},
			{"quality":"real_origin","format":"flv","url":"https://cdn/a.flv?only_audio=1"},
			{"quality":"real_origin","format":"flv","url":"https://cdn/b.flv","onlyAudio":true},
			{"quality":"real_origin","name":"真原画","format":"flv","url":"https://cdn/a.flv?sig=a%2Fb+c","resolution":"1088x1920"},
			{"quality":"ao","name":"音频流","format":"flv","url":"https://cdn/a.flv?only_audio=1","onlyAudio":true},
			{"quality":"hd","format":"hls","url":"invalid"},
			{"quality":"ld","format":"flv","url":"rtmp://cdn/path"}
		]}`)
	}))
	defer server.Close()
	oldPort := btoolsConsts.port
	btoolsConsts.port = server.Listener.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { btoolsConsts.port = oldPort })

	l := &btoolsLive{roomId: "123"}
	got, err := l.GetStreamInfos()
	require.NoError(t, err)
	require.Len(t, got, 4)
	assert.Equal(t, "origin", got[0].Quality)
	assert.Equal(t, 2048, got[0].Bitrate)
	assert.Equal(t, 720, got[0].Width)
	assert.Equal(t, 1270, got[0].Height)
	assert.Equal(t, 30.0, got[0].FrameRate)
	assert.Equal(t, "h264", got[0].AttributesForStreamSelect["codec"])
	assert.Equal(t, "hls", got[1].AttributesForStreamSelect["format_name"])
	assert.Equal(t, "real_origin", got[2].AttributesForStreamSelect["画质"])
	assert.Equal(t, "真原画", got[2].Description)
	assert.Equal(t, 1088, got[2].Width)
	assert.Equal(t, 1920, got[2].Height)
	assert.Equal(t, "https://cdn/a.flv?sig=a%2Fb+c", got[2].Url.String())
	assert.Empty(t, got[2].Codec)
	assert.Equal(t, "ao", got[3].Quality)
}

func TestInvalidDouyinResolution(t *testing.T) {
	for _, raw := range []string{"", "0x720", "-640x480", "720x", "720xabc", "720x1280x2", "999999999999999999999x720"} {
		w, h := parseStreamResolution(raw)
		assert.Zero(t, w, raw)
		assert.Zero(t, h, raw)
	}
}

func TestDouyinLegacyStream(t *testing.T) {
	resp := streamInfoResp{Stream: "https://cdn/default.flv"}
	streams, err := resp.streamInfos()
	require.NoError(t, err)
	require.Len(t, streams, 1)
	assert.Equal(t, resp.Stream, streams[0].Url.String())
	assert.Empty(t, streams[0].Quality)
	assert.Empty(t, streams[0].AttributesForStreamSelect)
	for _, raw := range []string{"", "relative", "rtmp://cdn/path", "http://", "https://cdn/%gh"} {
		_, err := (streamInfoResp{Stream: raw}).streamInfos()
		assert.Error(t, err)
	}
}

func TestDouyinStreamVariants(t *testing.T) {
	origin := btoolsStream{Quality: "origin", Format: "flv", URL: "https://cdn/a.flv"}
	backup := origin
	backup.URL = "https://cdn/b.flv"
	streams, err := (streamInfoResp{Streams: []btoolsStream{origin, origin, backup}}).streamInfos()
	require.NoError(t, err)
	require.Len(t, streams, 2)
	assert.Equal(t, "0", streams[0].AttributesForStreamSelect["index"])
	assert.Equal(t, "1", streams[1].AttributesForStreamSelect["index"])
	origin.OnlyAudio = true
	_, err = (streamInfoResp{Stream: origin.URL, Streams: []btoolsStream{origin}}).streamInfos()
	assert.Error(t, err)
}
