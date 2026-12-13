package recorders

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestSelectDouyinStream(t *testing.T) {
	r := &recorder{}
	origin := &live.StreamUrlInfo{Quality: "origin", Format: "flv"}
	hls := &live.StreamUrlInfo{Quality: "origin", Format: "hls", AttributesForStreamSelect: map[string]string{"format_name": "hls"}}
	ao := &live.StreamUrlInfo{Quality: "ao", Format: "flv"}
	real := &live.StreamUrlInfo{Quality: "real_origin", Format: "flv"}
	streams := []*live.StreamUrlInfo{origin, hls, ao, real}
	selected, _ := r.selectDouyinStream(streams, configs.StreamPreference{})
	require.Same(t, origin, selected)
	selected, _ = r.selectDouyinStream(streams, configs.StreamPreference{Quality: qualityOf("ao")})
	require.Same(t, ao, selected)
	preference := configs.StreamPreference{Quality: qualityOf("origin"), Attributes: &map[string]string{"format_name": "hls"}}
	selected, _ = r.selectDouyinStream(streams, preference)
	require.Same(t, hls, selected)
	preference.Quality = qualityOf("real_origin")
	selected, fallback := r.selectDouyinStream(streams, preference)
	require.Same(t, real, selected)
	require.Same(t, origin, fallback)
	selected, _ = r.selectDouyinStream(streams[:3], preference)
	require.Same(t, origin, selected)
	selected, _ = r.selectDouyinStream([]*live.StreamUrlInfo{ao}, preference)
	require.Nil(t, selected)
}

// 用真实 FLV 和 FFmpeg 校验最终产物，同时保证选中真原画后复用探测连接。
func TestTryRecordFFmpegDouyinFallback(t *testing.T) {
	isolateRecordingTestProxyEnv(t)
	ffmpegPath, ffprobePath := requireMediaTools(t)
	dir := t.TempDir()
	for name, size := range map[string]string{"origin": "160x120", "real_origin": "320x240"} {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out, err := exec.CommandContext(ctx, ffmpegPath, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
			"testsrc2=size="+size+":rate=10", "-t", "1", "-c:v", "libx264", "-f", "flv", filepath.Join(dir, name+".flv")).CombinedOutput()
		cancel()
		require.NoError(t, err, string(out))
	}
	for _, tt := range []struct {
		name, quality, mode, want    string
		realRequests, originRequests int32
	}{
		{"默认原画", "", "video", "origin", 0, 1},
		{"选中真原画", "real_origin", "video", "real_origin", 1, 0},
		{"无真原画", "real_origin", "missing", "origin", 0, 1},
		{"真原画打不开", "real_origin", "error", "origin", 1, 1},
		{"真原画纯音频", "real_origin", "audio", "origin", 1, 1},
		{"真原画内容无效", "real_origin", "invalid", "origin", 1, 1},
		{"真原画HLS失效", "real_origin", "hls", "origin", 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var realRequests, originRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/origin.flv" {
					originRequests.Add(1)
					http.ServeFile(w, req, filepath.Join(dir, "origin.flv"))
					return
				}
				realRequests.Add(1)
				switch tt.mode {
				case "video":
					http.ServeFile(w, req, filepath.Join(dir, "real_origin.flv"))
				case "audio":
					_, _ = w.Write(recordingFLVFixture())
				case "invalid":
					_, _ = w.Write([]byte("not a stream"))
				default:
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			makeStream := func(quality, format string) *live.StreamUrlInfo {
				u, err := url.Parse(server.URL + "/" + quality + "." + format)
				require.NoError(t, err)
				return &live.StreamUrlInfo{Url: u, Quality: quality, Format: format,
					AttributesForStreamSelect: map[string]string{"画质": quality, "format_name": format}}
			}
			streams := []*live.StreamUrlInfo{makeStream("origin", "flv")}
			if tt.mode == "hls" {
				streams = append(streams, makeStream("real_origin", "hls"))
			} else if tt.mode != "missing" {
				streams = append(streams, makeStream("real_origin", "flv"))
			}
			restore := swapTestConfig(t)
			defer restore()
			cfg := configs.GetCurrentConfig()
			cfg.OutPutPath = t.TempDir()
			cfg.OutputTmpl = "douyin.flv"
			cfg.FfmpegPath = ffmpegPath
			cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
			cfg.Feature.FfmpegReconnect = false
			cfg.OnRecordFinished.FixFlvAtFirst = false
			cfg.OnRecordFinished.ConvertToMp4 = false
			const roomURL = "https://live.douyin.com/123"
			if tt.quality != "" {
				setRoomPreference(cfg, roomURL, configs.StreamPreference{Quality: qualityOf(tt.quality)})
			}

			room := livemock.NewMockLive(gomock.NewController(t))
			room.EXPECT().GetRawUrl().Return(roomURL).AnyTimes()
			room.EXPECT().GetLogger().Return(testLogger()).AnyTimes()
			room.EXPECT().GetPlatformCNName().Return("抖音").AnyTimes()
			room.EXPECT().GetOptions().Return(live.MustNewOptions()).AnyTimes()
			room.EXPECT().GetLiveId().Return(types.LiveID("douyin-test")).AnyTimes()
			room.EXPECT().GetStreamInfos().Return(streams, nil)
			inst := &instance.Instance{Cache: simplecache.New[live.Live, *live.Info]()}
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), instance.Key, inst), 15*time.Second)
			defer cancel()
			events.NewDispatcher(ctx)
			inst.Cache.Set(room, &live.Info{Live: room, RoomName: "测试"})
			rec, err := NewRecorder(ctx, room)
			require.NoError(t, err)
			r := rec.(*recorder)
			defer stopRecordingTestParser(t, r)
			r.tryRecord(ctx)
			require.Equal(t, tt.realRequests, realRequests.Load())
			require.Equal(t, tt.originRequests, originRequests.Load())
			status, err := r.GetStatus()
			require.NoError(t, err)
			require.Equal(t, tt.want, status["stream_quality"])
			cached, err := inst.Cache.Get(room)
			require.NoError(t, err)
			require.Len(t, cached.AvailableStreams, len(streams))
			out, err := exec.CommandContext(ctx, ffprobePath, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width", "-of", "csv=p=0", filepath.Join(cfg.OutPutPath, "douyin.flv")).CombinedOutput()
			require.NoError(t, err, string(out))
			if tt.want == "real_origin" {
				require.Equal(t, "320\n", string(out))
			} else {
				require.Equal(t, "160\n", string(out))
			}
		})
	}
}
