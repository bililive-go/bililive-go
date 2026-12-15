package streamprobe

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func enhancedTag(ts uint32, control byte, payload ...byte) testTag {
	return testTag{tagType: flvTagVideo, ts: ts, body: append([]byte{control, 'h', 'v', 'c', '1'}, payload...)}
}

func TestRepairEnhancedFLV(t *testing.T) {
	original := flvStream(
		scriptTag(), audioConfigTag(0), enhancedTag(0, 0x90, 1),
		enhancedTag(0, 0x91, 0, 0, 33, 1), audioTag(20, 1),
		enhancedTag(33, 0xa3, 2), enhancedTag(0, 0x90, 1),
		enhancedTag(0x01000001, 0x93, 3), enhancedTag(0x01000002, 0x92),
	)
	damaged := bytes.Clone(original[:len(original)-2])
	damaged[12] = 15
	damaged[len(testFLVHeader())+len(scriptTag().bytes())-1] = 0
	var output bytes.Buffer
	stats, err := RepairEnhancedFLV(t.Context(), bytes.NewReader(damaged), &output)
	require.NoError(t, err)
	require.Equal(t, 3, stats.FixedSizes)
	require.Equal(t, 3, stats.Frames)
	require.Equal(t, 2, stats.Keyframes)
	require.Equal(t, original, output.Bytes())
	stats, err = RepairEnhancedFLV(t.Context(), &output, nil)
	require.NoError(t, err)
	require.Zero(t, stats.FixedSizes)
}

// 重复读取同一批标签，不用在测试中构造整段录像。包含超长无关键帧间隔。
type repeatedTags struct {
	data []byte
	left int
}

func (r *repeatedTags) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	offset := (len(r.data) - r.left%len(r.data)) % len(r.data)
	n := copy(p[:min(len(p), r.left)], r.data[offset:])
	r.left -= n
	return n, nil
}

func TestRepairEnhancedFLVLongGOP(t *testing.T) {
	start := flvStream(enhancedTag(0, 0x90, 1), enhancedTag(0, 0x93, 1))
	batch := bytes.Repeat(append(enhancedTag(1, 0xa3, 2).bytes(), audioTag(1, 1).bytes()...), 1024)
	scan := func(n int) EnhancedFLVStats {
		r := io.MultiReader(bytes.NewReader(start), &repeatedTags{batch, len(batch) * n})
		stats, err := RepairEnhancedFLV(t.Context(), r, io.Discard)
		require.NoError(t, err)
		require.Equal(t, 1+1024*n, stats.Frames)
		require.Equal(t, 1, stats.Keyframes)
		return stats
	}
	short := scan(1)
	long := scan(422)
	require.Equal(t, short.BufferBytes, long.BufferBytes)
	require.Less(t, long.BufferBytes, 1<<20)
}

func TestRepairEnhancedFLVTruncatedLastTag(t *testing.T) {
	start := flvStream(enhancedTag(0, 0x90, 1), enhancedTag(2, 0x93, make([]byte, 1024)...))
	last := enhancedTag(15, 0xa3, make([]byte, 256)...).bytes()
	for _, n := range []int{7, 11, 40} {
		var output bytes.Buffer
		stats, err := RepairEnhancedFLV(t.Context(), bytes.NewReader(append(bytes.Clone(start), last[:n]...)), &output)
		require.NoError(t, err)
		require.Equal(t, n, stats.TruncatedBytes)
		require.Equal(t, start, output.Bytes())
	}
	_, err := RepairEnhancedFLV(t.Context(), bytes.NewReader(append(start, last[:200]...)), nil)
	require.ErrorContains(t, err, "不完整")
}

func TestRepairEnhancedFLVRejectsUnsafeInput(t *testing.T) {
	config := enhancedTag(0, 0x90, 1)
	key := enhancedTag(2, 0x93, 1)
	data := flvStream(config, key)
	for _, tt := range []struct {
		name string
		data []byte
		want string
	}{
		{"头部截断", data[:5], "文件头"},
		{"标签头截断", append(flvStream(config), 9), "标签头"},
		{"帧截断", data[:len(data)-5], "不完整"},
		{"没有关键帧", flvStream(config, enhancedTag(1, 0xa3, 1)), "关键帧"},
		{"只有配置", flvStream(config), "关键帧"},
		{"配置变化", flvStream(config, key, enhancedTag(3, 0x90, 2)), "解码配置"},
		{"缺少解码配置", flvStream(key), "解码配置"},
		{"回退", flvStream(config, key, enhancedTag(1, 0xa3, 1)), "时间戳回退"},
		{"视频类型切换", flvStream(config, key, videoTag(33, true, 1)), "HEVC"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RepairEnhancedFLV(t.Context(), bytes.NewReader(tt.data), nil)
			require.ErrorContains(t, err, tt.want)
		})
	}
	_, err := RepairEnhancedFLV(t.Context(), bytes.NewReader(flvStream(scriptTag(), videoConfigTag(0))), nil)
	require.ErrorIs(t, err, ErrClassicFLV)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = RepairEnhancedFLV(ctx, bytes.NewReader(data), io.Discard)
	require.ErrorIs(t, err, context.Canceled)
}
