package bilibili

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hr3lxphr6j/requests"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestBilibiliLive(t *testing.T, playInfoBody string) *Live {
	t.Helper()
	roomURL, err := url.Parse("https://live.bilibili.com/123456")
	if err != nil {
		t.Fatalf("解析测试房间 URL 失败: %v", err)
	}
	built, err := (&builder{}).Build(roomURL)
	if err != nil {
		t.Fatalf("构造 B 站 Live 实例失败: %v", err)
	}
	l := built.(*Live)
	l.realID = "123456"
	l.SetOptions(live.MustNewOptions())
	l.RequestSession = requests.NewSession(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(playInfoBody)),
				Request:    req,
			}, nil
		}),
	})
	return l
}

func swapBilibiliTestConfig(t *testing.T) {
	t.Helper()
	prev := configs.GetCurrentConfig()
	configs.SetCurrentConfig(configs.NewConfig())
	t.Cleanup(func() {
		configs.SetCurrentConfig(prev)
	})
}

func TestIsSupportedStreamURL(t *testing.T) {
	tests := []struct {
		name   string
		rawURL string
		want   bool
	}{
		{name: "标准 https 地址", rawURL: "https://cn-gotcha01.bilivideo.com/live-bvc/stream.flv?k=v", want: true},
		{name: "标准 http 地址", rawURL: "http://cn-gotcha01.bilivideo.com/live-bvc/stream.flv", want: true},
		{name: "大写 HTTPS 协议", rawURL: "HTTPS://cn-gotcha01.bilivideo.com/live-bvc/stream.m3u8", want: true},
		{name: "bilipc 非标准协议", rawURL: "bilipc://12345/live-bvc/stream.flv", want: false},
		{name: "rtmp 协议", rawURL: "rtmp://live.example.com/app/stream", want: false},
		{name: "quic 协议", rawURL: "quic://live.example.com/stream.flv", want: false},
		{name: "缺少协议的裸字符串", rawURL: "bilipc/live-bvc/stream.flv", want: false},
		{name: "缺少主机名", rawURL: "https:///live-bvc/stream.flv", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.rawURL)
			if err != nil {
				t.Fatalf("解析 URL %q 失败: %v", tt.rawURL, err)
			}
			if got := isSupportedStreamURL(u); got != tt.want {
				t.Fatalf("isSupportedStreamURL(%q) = %v, 期望 %v", tt.rawURL, got, tt.want)
			}
		})
	}

	if isSupportedStreamURL(nil) {
		t.Fatal("isSupportedStreamURL(nil) 应返回 false")
	}
}

func TestGetStreamInfos_FiltersEmptyFormatAndUnsupportedSchemes(t *testing.T) {
	swapBilibiliTestConfig(t)

	// 包含空 format（bilipc 协议）、混合在正常 format 下的 bilipc:// / rtmp:// / 空 host 地址，
	// 以及合法的 http / https FLV 与 HLS 流。
	body := `{
		"code": 0,
		"data": {
			"playurl_info": {
				"playurl": {
					"stream": [
						{
							"protocol_name": "bilipc",
							"format": [
								{
									"format_name": "bilipc",
									"codec": [
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn": [10000],
											"base_url": "/live-bvc/bilipc.flv",
											"url_info": [
												{"host": "bilipc://pc-node", "extra": "?a=1"},
												{"host": "https://should-skip-empty-format.bilivideo.com", "extra": "?a=2"}
											]
										}
									]
								}
							]
						},
						{
							"protocol_name": "http_stream",
							"format": [
								{
									"format_name": "flv",
									"codec": [
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn": [10000],
											"base_url": "/live-bvc/stream.flv",
											"url_info": [
												{"host": "bilipc://invalid-scheme", "extra": "?k=1"},
												{"host": "rtmp://invalid-rtmp.example.com", "extra": "?k=2"},
												{"host": "https://", "extra": "?k=3"},
												{"host": "https://d1.bilivideo.com", "extra": "?k=4"},
												{"host": "http://d2.bilivideo.com", "extra": "?k=5"}
											]
										}
									]
								}
							]
						},
						{
							"protocol_name": "http_hls",
							"format": [
								{
									"format_name": "fmp4",
									"codec": [
										{
											"codec_name": "hevc",
											"current_qn": 10000,
											"accept_qn": [10000],
											"base_url": "/live-bvc/stream.m3u8",
											"url_info": [
												{"host": "HTTPS://hls1.bilivideo.com", "extra": "?m=1"}
											]
										}
									]
								}
							]
						}
					]
				}
			}
		}
	}`

	l := newTestBilibiliLive(t, body)
	infos, err := l.GetStreamInfos()
	if err != nil {
		t.Fatalf("GetStreamInfos 返回意外错误: %v", err)
	}

	if len(infos) != 3 {
		t.Fatalf("期望保留 3 条合法 http/https 流，实际得到 %d 条", len(infos))
	}

	want := []struct {
		url    string
		format string
		codec  string
	}{
		{url: "https://d1.bilivideo.com/live-bvc/stream.flv?k=4", format: "flv", codec: "h264"},
		{url: "http://d2.bilivideo.com/live-bvc/stream.flv?k=5", format: "flv", codec: "h264"},
		{url: "https://hls1.bilivideo.com/live-bvc/stream.m3u8?m=1", format: "hls", codec: "h265"},
	}

	for i, w := range want {
		got := infos[i]
		if got.Url == nil || got.Url.String() != w.url {
			t.Fatalf("第 %d 条流 URL 不符: 得到 %v, 期望 %s", i, got.Url, w.url)
		}
		if got.Format != w.format {
			t.Fatalf("第 %d 条流 Format 不符: 得到 %q, 期望 %q", i, got.Format, w.format)
		}
		if got.Codec != w.codec {
			t.Fatalf("第 %d 条流 Codec 不符: 得到 %q, 期望 %q", i, got.Codec, w.codec)
		}
	}
}

func TestGetStreamInfos_AllFilteredDoesNotLeakViaFallback(t *testing.T) {
	swapBilibiliTestConfig(t)

	tests := []struct {
		name         string
		body         string
		wantErrMatch string
	}{
		{
			name: "全部流均为未知空格式",
			body: `{
				"code": 0,
				"data": {
					"playurl_info": {
						"playurl": {
							"stream": [
								{
									"protocol_name": "bilipc",
									"format": [
										{
											"format_name": "bilipc",
											"codec": [
												{
													"codec_name": "avc",
													"current_qn": 10000,
													"accept_qn": [10000],
													"base_url": "/live-bvc/stream",
													"url_info": [
														{"host": "bilipc://node1", "extra": "?e=1"}
													]
												}
											]
										}
									]
								}
							]
						}
					}
				}
			}`,
			wantErrMatch: "已过滤 1 个",
		},
		{
			name: "格式合法但全部流为 bilipc 非标准协议",
			body: `{
				"code": 0,
				"data": {
					"playurl_info": {
						"playurl": {
							"stream": [
								{
									"protocol_name": "http_stream",
									"format": [
										{
											"format_name": "flv",
											"codec": [
												{
													"codec_name": "avc",
													"current_qn": 10000,
													"accept_qn": [10000],
													"base_url": "/live-bvc/stream.flv",
													"url_info": [
														{"host": "bilipc://node1", "extra": "?e=1"},
														{"host": "quic://node2", "extra": "?e=2"}
													]
												}
											]
										}
									]
								}
							]
						}
					}
				}
			}`,
			wantErrMatch: "已过滤 2 个",
		},
		{
			name: "无任何流节点",
			body: `{
				"code": 0,
				"data": {
					"playurl_info": {
						"playurl": {
							"stream": []
						}
					}
				}
			}`,
			wantErrMatch: "未获取到可用的哔哩哔哩直播流",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newTestBilibiliLive(t, tt.body)
			infos, err := l.GetStreamInfos()
			if err == nil {
				t.Fatalf("期望返回错误，但成功返回了 %d 条流: %+v", len(infos), infos)
			}
			if len(infos) != 0 {
				t.Fatalf("失败时不应返回任何流，实际返回 %d 条", len(infos))
			}
			if !strings.Contains(err.Error(), tt.wantErrMatch) {
				t.Fatalf("错误信息不符合预期: 得到 %q, 期望包含 %q", err.Error(), tt.wantErrMatch)
			}
		})
	}
}

func TestGetStreamInfos_FallbackKeepsSupportedHTTPStreamsOnly(t *testing.T) {
	swapBilibiliTestConfig(t)

	// accept_qn 为空触发 fallback：仅保留合法 https 地址，同时过滤其中的 bilipc:// 地址。
	body := `{
		"code": 0,
		"data": {
			"playurl_info": {
				"playurl": {
					"stream": [
						{
							"protocol_name": "http_stream",
							"format": [
								{
									"format_name": "flv",
									"codec": [
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn": [],
											"base_url": "/live-bvc/fallback.flv",
											"url_info": [
												{"host": "bilipc://fallback-skip", "extra": "?x=1"},
												{"host": "https://fallback-ok.bilivideo.com", "extra": "?x=2"}
											]
										}
									]
								}
							]
						}
					]
				}
			}
		}
	}`

	l := newTestBilibiliLive(t, body)
	infos, err := l.GetStreamInfos()
	if err != nil {
		t.Fatalf("fallback 场景返回意外错误: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("fallback 期望返回 1 条合法流，实际得到 %d 条", len(infos))
	}
	if infos[0].Url.String() != "https://fallback-ok.bilivideo.com/live-bvc/fallback.flv?x=2" {
		t.Fatalf("fallback 流 URL 不符: %s", infos[0].Url.String())
	}
	if infos[0].Format != "flv" {
		t.Fatalf("fallback 流 Format 不符: 得到 %q, 期望 \"flv\"", infos[0].Format)
	}
}

func TestGetStreamInfos_FallbackHEVCFilteredFallsBackToAVCFLV(t *testing.T) {
	swapBilibiliTestConfig(t)

	// options.Quality == 0 时 fallback 优先检查 stream.1.format.1.codec.1（HEVC），
	// 当该分支全部被协议过滤后，应自动继续回退到 stream.0.format.0.codec.0（AVC FLV）。
	body := `{
		"code": 0,
		"data": {
			"playurl_info": {
				"playurl": {
					"stream": [
						{
							"protocol_name": "http_stream",
							"format": [
								{
									"format_name": "flv",
									"codec": [
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn": [],
											"base_url": "/live-bvc/avc-fallback.flv",
											"url_info": [
												{"host": "https://avc-ok.bilivideo.com", "extra": "?k=avc"}
											]
										}
									]
								}
							]
						},
						{
							"protocol_name": "http_hls",
							"format": [
								{
									"format_name": "ts",
									"codec": []
								},
								{
									"format_name": "fmp4",
									"codec": [
										{
											"codec_name": "avc",
											"current_qn": 10000,
											"accept_qn": [],
											"base_url": "/live-bvc/hevc0.m3u8",
											"url_info": []
										},
										{
											"codec_name": "hevc",
											"current_qn": 10000,
											"accept_qn": [],
											"base_url": "/live-bvc/hevc1.m3u8",
											"url_info": [
												{"host": "bilipc://unsupported-hevc", "extra": "?k=hevc"}
											]
										}
									]
								}
							]
						}
					]
				}
			}
		}
	}`

	l := newTestBilibiliLive(t, body)
	infos, err := l.GetStreamInfos()
	if err != nil {
		t.Fatalf("HEVC fallback 被过滤后回退 AVC FLV 失败: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("期望回退返回 1 条 AVC FLV 流，实际得到 %d 条", len(infos))
	}
	if infos[0].Url.String() != "https://avc-ok.bilivideo.com/live-bvc/avc-fallback.flv?k=avc" {
		t.Fatalf("回退流 URL 不符: %s", infos[0].Url.String())
	}
	if infos[0].Format != "flv" {
		t.Fatalf("回退流 Format 不符: 得到 %q, 期望 \"flv\"", infos[0].Format)
	}
}
