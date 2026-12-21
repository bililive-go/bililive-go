package streamprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAVCFillerFilter(t *testing.T) {
	var filter avcFillerFilter
	for _, width := range []int{4, 1, 2} {
		config := []byte{0x17, 0, 0, 0, 0, 1, 0x64, 0, 31, 0xfc | byte(width-1)}
		_, err := filter.filter(config)
		require.NoError(t, err)
		pack := func(nals ...[]byte) []byte {
			frame := []byte{0x17, 1, 0, 0, 42}
			for _, nal := range nals {
				size := binary.BigEndian.AppendUint32(nil, uint32(len(nal)))
				frame = append(frame, size[4-width:]...)
				frame = append(frame, nal...)
			}
			return frame
		}
		filler := []byte{0x0c, 0xff, 0xff, 0x80}
		slice := []byte{0x65, 0x0c, 0xff, 0x80}
		sei := []byte{0x06, 0xff, 0x80}
		aud := []byte{0x09, 0x10}
		invalid := []byte{0x0c, 0xfe, 0x80}
		before := filter.filler
		got, err := filter.filter(pack(aud, filler, sei, slice, filler, invalid))
		require.NoError(t, err)
		require.Equal(t, pack(aud, sei, slice, invalid), got)
		require.Equal(t, int64(2*(width+len(filler))), filter.filler-before)
	}
}

func TestVerifyAVCFillerRemoval(t *testing.T) {
	config := testTag{tagType: flvTagVideo, body: []byte{0x17, 0, 0, 0, 0, 1, 0x64, 0, 31, 0xff}}
	key := testTag{tagType: flvTagVideo, body: []byte{0x17, 1, 0, 0, 0, 0, 0, 0, 2, 0x65, 1}}
	padded := key
	padded.body = append(bytes.Clone(key.body), 0, 0, 0, 3, 0x0c, 0xff, 0x80)
	sound := audioTag(10, 1)
	save := func(t *testing.T, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "录像.flv")
		require.NoError(t, os.WriteFile(path, data, 0644))
		return path
	}
	// 两段中仅第一段去掉了填充。允许元数据、时间戳和音视频交错方式变化。
	input := save(t, flvStream(scriptTag(), config, padded, sound, config, padded))
	first := save(t, flvStream(config, audioTag(20, 1), key))
	second := save(t, flvStream(config, padded))
	removed, err := VerifyAVCFillerRemoval(t.Context(), input, []string{first, second})
	require.NoError(t, err)
	require.Equal(t, int64(7), removed)

	truncated := flvStream(config, key, sound)
	badSize := bytes.Clone(truncated)
	badSize[len(badSize)-1]++
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"丢失音频", flvStream(config, key)},
		{"音频内容改变", flvStream(config, key, audioTag(10, 2))},
		{"没有移除填充", flvStream(config, padded, sound)},
		{"没有配置", flvStream(key, sound)},
		{"没有视频帧", flvStream(config, sound)},
		{"标签截断", truncated[:len(truncated)-1]},
		{"标签长度错误", badSize},
		{"非 AVC", flvStream(enhancedTag(0, 0x90, 1), key, sound)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := VerifyAVCFillerRemoval(t.Context(), input, []string{save(t, tc.data), second})
			require.Error(t, err)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = VerifyAVCFillerRemoval(ctx, input, []string{first, second})
	require.ErrorIs(t, err, context.Canceled)
}

func TestAVCFillerFilterRejectsMalformedNAL(t *testing.T) {
	for _, payload := range [][]byte{
		{}, {0, 0, 0}, {0, 0, 0, 0}, {0, 0, 0, 2, 0x65}, {0xff, 0xff, 0xff, 0xff},
	} {
		filter := avcFillerFilter{lengthSize: 4}
		_, err := filter.filter(append([]byte{0x17, 1, 0, 0, 0}, payload...))
		require.Error(t, err)
	}
}
