package streamprobe

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ErrClassicFLV 表示首个视频标签为传统格式，交给原有修复器处理。
var ErrClassicFLV = errors.New("传统 FLV 视频")

// EnhancedFLVStats 只保留计数和工作缓冲大小，不保存帧或关键帧索引。
type EnhancedFLVStats struct {
	Frames, Keyframes, FixedSizes int
	BufferBytes                   int
	TruncatedBytes                int
}

// RepairEnhancedFLV 检查 Enhanced FLV，修正 PreviousTagSize（包括末尾缺失的长度）。
// dst 为 nil 时只检查。保留完整标签的负载、时间戳和位置，避免破坏脚本中的索引。
// 不依赖下一关键帧来释放数据，单个标签的长度由 FLV 的 24 位 DataSize 限定。
func RepairEnhancedFLV(ctx context.Context, src io.Reader, dst io.Writer) (stats EnhancedFLVStats, err error) {
	const bufferSize = 128 << 10
	r := bufio.NewReaderSize(src, bufferSize)
	stats.BufferBytes = bufferSize
	var w *bufio.Writer
	if dst != nil {
		w = bufio.NewWriterSize(dst, bufferSize)
		stats.BufferBytes += bufferSize
	}
	var header [flvHeaderSize + flvPrevTagSizeLen]byte
	if _, err = io.ReadFull(r, header[:]); err != nil {
		return stats, fmt.Errorf("读取 FLV 文件头失败: %w", err)
	}
	if string(header[:4]) != "FLV\x01" || binary.BigEndian.Uint32(header[5:9]) != flvHeaderSize {
		return stats, ErrNotFLV
	}
	if binary.BigEndian.Uint32(header[9:]) != 0 {
		clear(header[9:])
		stats.FixedSizes++
	}
	if w != nil {
		if _, err = w.Write(header[:]); err != nil {
			return stats, err
		}
	}

	var th [flvTagHeaderSize]byte
	var trailer [flvPrevTagSizeLen]byte
	var body []byte
	var videoConfig [sha256.Size]byte
	var hasConfig bool
	var lastVideoTS int64
	for offset := int64(len(header)); ; {
		if err = ctx.Err(); err != nil {
			return stats, err
		}
		n, err := io.ReadFull(r, th[:])
		if err == io.EOF {
			break
		} else if err != nil {
			if err == io.ErrUnexpectedEOF && stats.Keyframes > 0 && int64(n)*9 <= offset {
				stats.TruncatedBytes = n
				break
			}
			return stats, fmt.Errorf("偏移 %d 处的 FLV 标签头不完整: %w", offset, err)
		}
		size := int(th[1])<<16 | int(th[2])<<8 | int(th[3])
		if size == 0 || (th[0] != flvTagAudio && th[0] != flvTagVideo && th[0] != flvTagScript) {
			return stats, fmt.Errorf("偏移 %d 处的 FLV 标签无效（类型 %d，长度 %d）", offset, th[0], size)
		}
		if size > cap(body) {
			n := max(size, min(cap(body)*2, 1<<24))
			stats.BufferBytes += n - cap(body)
			body = make([]byte, n)
		}
		body = body[:size]
		if n, err := io.ReadFull(r, body); err != nil {
			// 断电或强制停止时最后一个标签可能只写了一部分。只在已有
			// 可播放关键帧且完整部分至少占原片 90% 时舍弃残尾，读错误不能吞掉。
			tail := flvTagHeaderSize + n
			if (err == io.EOF || err == io.ErrUnexpectedEOF) && stats.Keyframes > 0 && int64(tail)*9 <= offset {
				stats.TruncatedBytes = tail
				break
			}
			return stats, fmt.Errorf("偏移 %d 处的 FLV 标签数据不完整: %w", offset, err)
		}
		if th[0] == flvTagVideo {
			if body[0]&0x80 == 0 && !hasConfig && stats.Frames == 0 {
				return stats, ErrClassicFLV
			}
			if len(body) < 5 || body[0]&0x80 == 0 || string(body[1:5]) != fourCCHEVC {
				return stats, fmt.Errorf("偏移 %d 处不是支持的 Enhanced HEVC 视频标签", offset)
			}
			switch body[0] & 0x0f {
			case enhancedPacketTypeSequenceStart:
				config := sha256.Sum256(body[5:])
				if len(body) == 5 || (hasConfig && videoConfig != config) {
					return stats, fmt.Errorf("偏移 %d 处 HEVC 解码配置缺失或变化，无法安全修复为单个文件", offset)
				}
				videoConfig, hasConfig = config, true
			case 1, 3: // CodedFrames 含 3 字节合成时间偏移，CodedFramesX 不含。
				if !hasConfig || !isVideoFrame(body) || (body[0]&0x0f == 1 && len(body) <= 8) {
					return stats, fmt.Errorf("偏移 %d 处 HEVC 帧缺少解码配置或数据", offset)
				}
				ts := flvTagTimestamp(th[:])
				if ts < lastVideoTS {
					return stats, fmt.Errorf("偏移 %d 处视频解码时间戳回退（%d → %d ms），无法安全修复", offset, lastVideoTS, ts)
				}
				lastVideoTS = ts
				stats.Frames++
				if (body[0]>>4)&7 == 1 {
					stats.Keyframes++
				}
			case 2, 4: // SequenceEnd 和 Metadata 不参与帧统计。
			default:
				return stats, fmt.Errorf("偏移 %d 处的 Enhanced FLV 包类型 %d 暂不支持", offset, body[0]&0x0f)
			}
		}

		_, err = io.ReadFull(r, trailer[:])
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return stats, err
		}
		expected := uint32(flvTagHeaderSize + size)
		if err != nil || binary.BigEndian.Uint32(trailer[:]) != expected {
			binary.BigEndian.PutUint32(trailer[:], expected)
			stats.FixedSizes++
		}
		if w != nil {
			if _, err = w.Write(th[:]); err != nil {
				return stats, err
			}
			if _, err = w.Write(body); err != nil {
				return stats, err
			}
			if _, err = w.Write(trailer[:]); err != nil {
				return stats, err
			}
		}
		offset += int64(expected) + flvPrevTagSizeLen
	}
	if !hasConfig && stats.Frames == 0 {
		return stats, ErrClassicFLV
	}
	if stats.Keyframes == 0 {
		return stats, errors.New("未找到 Enhanced HEVC 视频关键帧")
	}
	if w != nil {
		return stats, w.Flush()
	}
	return stats, nil
}
