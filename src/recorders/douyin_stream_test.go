package recorders

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/instance"
	"github.com/bililive-go/bililive-go/src/live"
	livemock "github.com/bililive-go/bililive-go/src/live/mock"
	"github.com/bililive-go/bililive-go/src/pkg/events"
	"github.com/bililive-go/bililive-go/src/pkg/livelogger"
	"github.com/bililive-go/bililive-go/src/pkg/parser"
	parsermock "github.com/bililive-go/bililive-go/src/pkg/parser/mock"
	"github.com/bililive-go/bililive-go/src/pkg/simplecache"
	"github.com/bililive-go/bililive-go/src/pkg/streamprobe"
	"github.com/bililive-go/bililive-go/src/types"
)

func TestSelectDouyinStream(t *testing.T) {
	r := &recorder{}
	origin := &live.StreamUrlInfo{Quality: "origin", Format: "flv"}
	hls := &live.StreamUrlInfo{Quality: "origin", Format: "hls", AttributesForStreamSelect: map[string]string{"format_name": "hls"}}
	ao := &live.StreamUrlInfo{Quality: "ao", Format: "flv"}
	real := &live.StreamUrlInfo{Quality: "real_origin", Format: "flv"}
	streams := []*live.StreamUrlInfo{origin, hls, ao, real}
	selected, fallback := r.selectDouyinStream(streams, configs.StreamPreference{})
	require.Same(t, real, selected)
	require.Same(t, origin, fallback)
	selected, _ = r.selectDouyinStream(streams, configs.StreamPreference{Quality: qualityOf("ao")})
	require.Same(t, ao, selected)
	preference := configs.StreamPreference{Quality: qualityOf("origin"), Attributes: &map[string]string{"format_name": "hls"}}
	selected, _ = r.selectDouyinStream(streams, preference)
	require.Same(t, hls, selected)
	preference.Quality = qualityOf("real_origin")
	selected, fallback = r.selectDouyinStream(streams, preference)
	require.Same(t, real, selected)
	require.Same(t, origin, fallback)
	selected, _ = r.selectDouyinStream(streams[:3], preference)
	require.Same(t, origin, selected)
	selected, _ = r.selectDouyinStream([]*live.StreamUrlInfo{ao}, preference)
	require.Nil(t, selected)
}

func TestDouyinDefaultResolution(t *testing.T) {
	origin := &live.StreamUrlInfo{Quality: "origin", Format: "flv", Width: 1920, Height: 1080}
	real := &live.StreamUrlInfo{Quality: "real_origin", Format: "flv", Width: 1080, Height: 1920}
	small := &live.StreamUrlInfo{Quality: "real_origin", Format: "flv", Width: 1280, Height: 720}
	large := &live.StreamUrlInfo{Quality: "real_origin", Format: "hls", Width: 1088, Height: 1920}
	unknown := &live.StreamUrlInfo{Quality: "real_origin", Format: "flv"}
	unknownOrigin := &live.StreamUrlInfo{Quality: "origin", Format: "flv"}
	legacy := &live.StreamUrlInfo{Url: &url.URL{Scheme: "https", Host: "example.com"}}
	hls := &live.StreamUrlInfo{Quality: "origin", Format: "hls", Width: 1920, Height: 1080}
	hd := &live.StreamUrlInfo{Quality: "hd", Format: "flv"}
	ao := &live.StreamUrlInfo{Quality: "ao", Format: "flv"}
	for _, tt := range []struct {
		name           string
		streams        []*live.StreamUrlInfo
		want, fallback *live.StreamUrlInfo
	}{
		{"横竖屏等像素优先真原画", []*live.StreamUrlInfo{origin, real}, real, origin},
		{"原画像素更多", []*live.StreamUrlInfo{small, origin}, origin, nil},
		{"同档位选较高分辨率", []*live.StreamUrlInfo{origin, small, large}, large, origin},
		{"真原画缺少分辨率", []*live.StreamUrlInfo{origin, unknown}, unknown, origin},
		{"原画缺少分辨率", []*live.StreamUrlInfo{unknownOrigin, real}, real, unknownOrigin},
		{"旧工具只提供默认流", []*live.StreamUrlInfo{legacy}, legacy, nil},
		{"原画只有HLS", []*live.StreamUrlInfo{hd, hls, small}, hls, nil},
		{"原画同分辨率优先FLV", []*live.StreamUrlInfo{hls, origin, small}, origin, nil},
		{"无真原画", []*live.StreamUrlInfo{ao, hd, origin}, origin, nil},
		{"无原画", []*live.StreamUrlInfo{nil, ao, hd, real}, real, hd},
		{"只有真原画", []*live.StreamUrlInfo{real}, real, nil},
		{"仅有音频", []*live.StreamUrlInfo{ao}, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, fallback := (&recorder{}).selectDouyinStream(tt.streams, configs.StreamPreference{})
			require.Same(t, tt.want, got)
			require.Same(t, tt.fallback, fallback)
		})
	}

	// 手动选择低分辨率档位也应生效。
	selected, fallback := (&recorder{}).selectDouyinStream([]*live.StreamUrlInfo{origin, small}, configs.StreamPreference{Quality: qualityOf("real_origin")})
	require.Same(t, small, selected)
	require.Same(t, origin, fallback)
}

func TestDouyinAttributePreference(t *testing.T) {
	stream := func(quality, codec, index string) *live.StreamUrlInfo {
		return &live.StreamUrlInfo{Quality: quality, Format: "flv", Codec: codec, AttributesForStreamSelect: map[string]string{
			"画质": quality, "format_name": "flv", "codec": codec, "index": index,
		}}
	}
	origin := stream("origin", "h264", "0")
	real := stream("real_origin", "h265", "0")
	backup := stream("real_origin", "h265", "1")
	streams := []*live.StreamUrlInfo{origin, real, backup}
	r := &recorder{}
	pref := configs.StreamPreference{Attributes: &map[string]string{"画质": "real_origin", "format_name": "flv", "codec": "h264"}}
	selected, fallback := r.selectDouyinStream(streams, pref)
	require.Same(t, real, selected)
	require.Same(t, origin, fallback)
	require.Nil(t, pref.Quality)

	// 显式画质优先，旧属性不能反向覆盖它。
	pref.Quality = qualityOf("origin")
	selected, _ = r.selectDouyinStream(streams, pref)
	require.Same(t, origin, selected)

	parent := &configs.StreamPreference{Attributes: &backup.AttributesForStreamSelect}
	child := &configs.StreamPreference{Attributes: &real.AttributesForStreamSelect}
	selected, _ = r.selectDouyinStream(streams, *parent)
	require.Same(t, backup, selected)
	selected, _ = r.selectDouyinStream(streams, *configs.MergeStreamPreference(parent, child))
	require.Same(t, real, selected)
}

// 用虚拟时钟模拟下载器长时间阻塞后退出，等待时长不能代替本次产出判断。
func TestDouyinFallbackAfterSlowDownload(t *testing.T) {
	restore := swapTestConfig(t)
	defer restore()
	cfg := configs.GetCurrentConfig()
	exe, err := os.Executable()
	require.NoError(t, err)
	cfg.FfmpegPath = exe
	cfg.Feature.DownloaderType = configs.DownloaderFFmpeg
	resolved := cfg.ResolveConfigForRoom(&configs.LiveRoom{}, configs.PlatformKeyDouyin)
	original := newParser
	defer func() { newParser = original }()
	for _, tt := range []struct {
		name               string
		err                error
		stale, stop, retry bool
	}{
		{"超时报错", context.DeadlineExceeded, false, false, true},
		{"正常退出但无产出", nil, false, false, true},
		{"只有同名旧文件", nil, true, false, true},
		{"主动停止", context.Canceled, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "recording.flv")
			if tt.stale {
				require.NoError(t, os.WriteFile(file, []byte("旧文件"), 0o600))
			}
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				room := livemock.NewMockLive(ctrl)
				room.EXPECT().GetRawUrl().Return("https://live.douyin.com/123").AnyTimes()
				room.EXPECT().GetLogger().Return(testLogger()).AnyTimes()
				r := &recorder{Live: room, parserLock: new(sync.RWMutex), stop: make(chan struct{})}
				p := parsermock.NewMockParser(ctrl)
				newParser = func(*url.URL, configs.DownloaderType, map[string]string, *livelogger.LiveLogger) (parser.Parser, error) {
					return p, nil
				}
				// 单独验证下载结果，跳过 FLV/HLS 网络探测。
				s := &live.StreamUrlInfo{Url: &url.URL{Scheme: "https", Host: "example.com"}, Quality: "real_origin"}
				p.EXPECT().ParseLiveStream(gomock.Any(), s, room, file).DoAndReturn(func(context.Context, *live.StreamUrlInfo, live.Live, string) error {
					time.Sleep(fastFailThreshold + time.Second)
					if tt.stop {
						close(r.stop)
					}
					return tt.err
				})
				retry := r.recordSelectedStream(t.Context(), t.Context(), cfg, resolved, &live.Info{}, file, s, true)
				require.True(t, r.lastAttemptHeldStream)
				require.Equal(t, tt.retry, retry)
			})
		})
	}
}

// 构造保留视频轨声明、媒体段中却只有音频的两种 HLS。
func makeDouyinHLSFixtures(t *testing.T, ffmpegPath, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ffmpegPath, append([]string{"-nostdin", "-v", "error"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	// 把音频放在轨道 1，纯音频媒体段与双轨 init 中的音频轨 ID 一致。
	run("-i", "real_origin.flv", "-f", "lavfi", "-i", "anullsrc", "-t", "1", "-map", "1:a", "-map", "0:v",
		"-c:a", "aac", "-c:v", "copy", "-f", "hls", "-hls_segment_type", "fmp4", "av.m3u8")
	run("-f", "lavfi", "-i", "anullsrc", "-t", "1", "-c:a", "aac", "-f", "hls", "-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "audio-init.mp4", "audio.m3u8")
	run("-i", "av.m3u8", "-map", "0:v", "-map", "0:a", "-c", "copy", "-f", "hls", "-mpegts_start_pid", "256", "ts.m3u8")
	// 从 TS 中移除所有视频包，保留 PAT、PMT 和音频包。
	data, err := os.ReadFile(filepath.Join(dir, "ts0.ts"))
	require.NoError(t, err)
	var audio []byte
	for len(data) >= 188 {
		if pid := int(data[1]&0x1f)<<8 | int(data[2]); pid != 256 {
			audio = append(audio, data[:188]...)
		}
		data = data[188:]
	}
	require.NotEmpty(t, audio)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "audio.ts"), audio, 0o600))
}

// 用真实 FLV、HLS 和 FFmpeg 校验最终产物，同时保证选中真原画后复用 FLV 探测连接。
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
	makeDouyinHLSFixtures(t, ffmpegPath, dir)
	for _, tt := range []struct {
		name, quality, mode, want    string
		realRequests, originRequests int32
	}{
		{"默认真原画", "", "video", "real_origin", 1, 0},
		{"默认原画分辨率更高", "", "origin-larger", "origin", 0, 1},
		{"默认真原画纯音频", "", "audio", "origin", 1, 1},
		{"手动选择原画", "origin", "video", "origin", 0, 1},
		{"选中真原画", "real_origin", "video", "real_origin", 1, 0},
		{"无真原画", "real_origin", "missing", "origin", 0, 1},
		{"真原画打不开", "real_origin", "error", "origin", 1, 1},
		{"真原画纯音频", "real_origin", "audio", "origin", 1, 1},
		{"真原画内容无效", "real_origin", "invalid", "origin", 1, 1},
		{"真原画HLS失效", "real_origin", "hls", "origin", 1, 1},
		{"TS有视频帧", "real_origin", "hls-ts", "real_origin", 2, 0},
		{"TS仅PMT声明视频轨", "real_origin", "hls-ts-audio", "origin", 1, 1},
		{"fMP4有视频帧", "real_origin", "hls-fmp4", "real_origin", 2, 0},
		{"fMP4仅init声明视频轨", "real_origin", "hls-fmp4-audio", "origin", 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var realRequests, originRequests atomic.Int32
			isHLS := strings.HasPrefix(tt.mode, "hls")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/origin.flv" {
					originRequests.Add(1)
					http.ServeFile(w, req, filepath.Join(dir, "origin.flv"))
					return
				}
				if isHLS && req.URL.Path != "/real_origin.m3u8" {
					file := filepath.Base(req.URL.Path)
					if tt.mode == "hls-ts-audio" && file == "ts0.ts" {
						file = "audio.ts"
					}
					if tt.mode == "hls-fmp4-audio" && file == "av0.m4s" {
						file = "audio0.m4s"
					}
					http.ServeFile(w, req, filepath.Join(dir, file))
					return
				}
				realRequests.Add(1)
				switch tt.mode {
				case "hls-ts", "hls-ts-audio":
					http.ServeFile(w, req, filepath.Join(dir, "ts.m3u8"))
				case "hls-fmp4", "hls-fmp4-audio":
					http.ServeFile(w, req, filepath.Join(dir, "av.m3u8"))
				case "video", "origin-larger":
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
			if isHLS {
				s := makeStream("real_origin", "hls")
				s.Url.Path = "/real_origin.m3u8"
				if strings.HasSuffix(tt.mode, "-audio") {
					// 普通元数据探测能读出视频编码，严格探测必须确认没有视频样本。
					meta, err := streamprobe.ProbeHLS(t.Context(), s.Url, nil, nil)
					require.NoError(t, err)
					require.NotEmpty(t, meta.VideoCodec)
					checked, err := streamprobe.ProbeHLSVideo(t.Context(), s.Url, nil)
					require.NoError(t, err)
					require.False(t, checked.HasVideoFrame)
					realRequests.Store(0)
				}
				streams = append(streams, s)
			} else if tt.mode != "missing" {
				streams = append(streams, makeStream("real_origin", "flv"))
			}
			if tt.mode == "origin-larger" {
				streams[0].Width, streams[0].Height = 160, 120
				streams[1].Width, streams[1].Height = 128, 96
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
			output := "douyin.flv"
			if isHLS && tt.want == "real_origin" {
				output = "douyin.ts"
			}
			out, err := exec.CommandContext(ctx, ffprobePath, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width", "-of", "csv=p=0", filepath.Join(cfg.OutPutPath, output)).CombinedOutput()
			require.NoError(t, err, string(out))
			if tt.want == "real_origin" {
				require.True(t, strings.HasPrefix(string(out), "320\n"), string(out))
			} else {
				require.Equal(t, "160\n", string(out))
			}
		})
	}
}
