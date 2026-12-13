package recorders

import (
	"time"

	"github.com/bililive-go/bililive-go/src/configs"
	"github.com/bililive-go/bililive-go/src/live"
)

const douyinVideoStartTimeout = 6 * time.Second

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
	var origin *live.StreamUrlInfo
	candidates := make([]*live.StreamUrlInfo, 0, len(streams))
	for _, s := range streams {
		if s == nil || (s.Quality == "ao" && quality != "ao") {
			continue
		}
		candidates = append(candidates, s)
		if s.Quality == "real_origin" || s.Quality == "ao" {
			continue
		}
		if fallback == nil {
			fallback = s
		}
		if origin == nil && s.Quality == "origin" && s.Format == "flv" {
			origin = s
		}
	}
	if origin != nil {
		fallback = origin
	}
	if quality == "" && len(attrs) == 0 && fallback != nil {
		return fallback, nil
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
