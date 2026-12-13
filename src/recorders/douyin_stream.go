package recorders

import (
	"cmp"
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
)

const douyinVideoStartTimeout = 6 * time.Second

func douyinPixels(s *live.StreamUrlInfo) int64 {
	if s == nil || s.Width <= 0 || s.Height <= 0 {
		return 0
	}
	return int64(s.Width) * int64(s.Height)
}

// 同一档位有多条线路时，优先已知的较高分辨率，像素数相同时优先 FLV。
func betterDouyinStream(current, candidate *live.StreamUrlInfo) *live.StreamUrlInfo {
	a, b := douyinPixels(current), douyinPixels(candidate)
	if current == nil || b > a || (b == a && current.Format != "flv" && candidate.Format == "flv") {
		return candidate
	}
	return current
}

// 抖音的 ao 是独立的纯音频档，不能因格式或编码碰巧匹配而成为视频录制的回退流。
// 真原画由音频地址派生，失效时固定优先原画 FLV，不让其他偏好覆盖回退顺序。
func (r *recorder) selectDouyinStream(streams []*live.StreamUrlInfo, preference configs.StreamPreference) (selected, fallback *live.StreamUrlInfo) {
	attrs := preferenceAttributes(preference)
	quality := preferenceQuality(preference)
	if quality == "" {
		quality = attrs["画质"]
		// 仅在属性中配置画质时，也要让通用选择器优先匹配该档位。只修改本次偏好副本。
		if quality != "" {
			preference.Quality = &quality
		}
	}
	var origin, originFLV, realOrigin *live.StreamUrlInfo
	candidates := make([]*live.StreamUrlInfo, 0, len(streams))
	for _, s := range streams {
		if s == nil || (s.Quality == "ao" && quality != "ao") {
			continue
		}
		candidates = append(candidates, s)
		switch s.Quality {
		case "real_origin":
			realOrigin = betterDouyinStream(realOrigin, s)
		case "ao":
			continue
		case "origin":
			origin = betterDouyinStream(origin, s)
			if s.Format == "flv" {
				originFLV = betterDouyinStream(originFLV, s)
			}
		default:
			if fallback == nil {
				fallback = s
			}
		}
	}
	fallback = cmp.Or(originFLV, origin, fallback)
	if quality == "" && len(attrs) == 0 {
		if realOrigin == nil {
			return cmp.Or(origin, fallback), nil
		}
		// 仅在双方都给出标称宽高且原画严格更高时，才放弃真原画。
		if pixels := douyinPixels(realOrigin); pixels > 0 && douyinPixels(origin) > pixels {
			return origin, nil
		}
		return realOrigin, fallback
	}
	selected = r.selectPreferredStream(candidates, preference)
	if selected == nil {
		return nil, nil
	}
	if quality == "real_origin" && selected.Quality != "real_origin" {
		return fallback, nil
	}
	if selected.Quality != "real_origin" {
		return selected, nil
	}
	return selected, fallback
}
