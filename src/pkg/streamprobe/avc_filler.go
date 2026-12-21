package streamprobe

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
)

// VerifyAVCFillerRemoval 核对录播姬修复前后的音视频内容，返回实际移除的 H.264 填充字节数。
// 只在体积检查未通过时调用。分轨顺序计算摘要，允许重建脚本索引、调整时间戳和音视频交错顺序。
func VerifyAVCFillerRemoval(ctx context.Context, original string, parts []string) (int64, error) {
	before := avcContent{video: sha256.New(), audio: sha256.New()}
	if err := before.scan(ctx, original); err != nil {
		return 0, fmt.Errorf("核对原片失败: %w", err)
	}
	if before.filler == 0 {
		return 0, errors.New("原片没有 H.264 填充数据")
	}
	after := avcContent{video: sha256.New(), audio: sha256.New()}
	for i, path := range parts {
		if err := after.scan(ctx, path); err != nil {
			return 0, fmt.Errorf("核对修复分段 %d 失败: %w", i+1, err)
		}
	}
	if !bytes.Equal(before.video.Sum(nil), after.video.Sum(nil)) ||
		!bytes.Equal(before.audio.Sum(nil), after.audio.Sum(nil)) {
		return 0, errors.New("移除填充后音视频内容仍不一致")
	}
	if after.filler >= before.filler {
		return 0, errors.New("修复后 H.264 填充数据未减少")
	}
	return before.filler - after.filler, nil
}

type avcContent struct {
	video, audio hash.Hash
	filler       int64
}

func (c *avcContent) scan(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 128<<10)
	var header [flvHeaderSize + flvPrevTagSizeLen]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	if string(header[:4]) != "FLV\x01" || binary.BigEndian.Uint32(header[5:9]) != flvHeaderSize ||
		binary.BigEndian.Uint32(header[9:]) != 0 {
		return ErrNotFLV
	}

	var th [flvTagHeaderSize]byte
	var buf []byte
	var avc avcFillerFilter
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.ReadFull(r, th[:]); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		size := int(th[1])<<16 | int(th[2])<<8 | int(th[3])
		if size == 0 {
			return errors.New("FLV 标签为空")
		}
		// 复用单个标签缓冲，长度由 24 位 DataSize 限制。
		n := size + flvPrevTagSizeLen
		if n > cap(buf) {
			buf = make([]byte, max(n, min(cap(buf)*2, 1<<24)))
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return err
		}
		if binary.BigEndian.Uint32(buf[size:n]) != uint32(flvTagHeaderSize+size) {
			return errors.New("FLV 标签长度不匹配")
		}
		body := buf[:size]
		var track hash.Hash
		switch th[0] {
		case flvTagScript:
			continue
		case flvTagAudio:
			track = c.audio
		case flvTagVideo:
			track = c.video
			body, err = avc.filter(body)
			if err != nil {
				return err
			}
			if len(body) == 0 {
				continue
			}
		default:
			return fmt.Errorf("未知的 FLV 标签类型 %d", th[0])
		}
		// 将长度计入摘要，防止相同字节被重分帧后误判为内容一致。
		binary.BigEndian.PutUint32(th[:4], uint32(len(body)))
		track.Write(th[:4])
		track.Write(body)
	}
	if !avc.hasFrame {
		return errors.New("没有 AVC 视频帧")
	}
	c.filler += avc.filler
	return nil
}

type avcFillerFilter struct {
	lengthSize int
	hasFrame   bool
	filler     int64
}

// filter 原地移除 filler_data NAL，保留其他 NAL、长度前缀和合成时间偏移。
func (v *avcFillerFilter) filter(body []byte) ([]byte, error) {
	if len(body) < 5 || body[0]&0x80 != 0 || body[0]&0x0f != codecAVC {
		return nil, errors.New("非传统 AVC 视频标签")
	}
	data := body[5:]
	switch body[1] {
	case avcSeqHeader:
		// AVCDecoderConfigurationRecord 的 lengthSizeMinusOne 允许 1、2 或 4 字节长度。
		if len(data) < 5 || data[0] != 1 || data[4]&3 == 2 {
			return nil, errors.New("AVC 解码配置无效")
		}
		v.lengthSize = int(data[4]&3) + 1
		return body, nil
	case avcNALU:
		if v.lengthSize == 0 || len(data) == 0 {
			return nil, errors.New("缺少 AVC 解码配置或帧数据")
		}
	case 2: // 序列结束标记不含帧数据。
		if len(data) != 0 {
			return nil, errors.New("AVC 序列结束标记无效")
		}
		return nil, nil
	default:
		return nil, errors.New("未知的 AVC 包类型")
	}
	out := body[:5]
	for len(data) > 0 {
		if len(data) < v.lengthSize {
			return nil, errors.New("AVC NAL 长度字段不完整")
		}
		var size uint32
		for _, b := range data[:v.lengthSize] {
			size = size<<8 | uint32(b)
		}
		if size == 0 || size > uint32(len(data)-v.lengthSize) {
			return nil, errors.New("AVC NAL 长度无效")
		}
		end := v.lengthSize + int(size)
		nal := data[v.lengthSize:end]
		if typ := nal[0] & 0x1f; typ >= 1 && typ <= 5 {
			v.hasFrame = true
		}
		// filler_data 的负载为连续的 0xff 和结尾的 rbsp_trailing_bits。
		if nal[0] == 0x0c && len(nal) >= 2 && nal[len(nal)-1] == 0x80 &&
			bytes.Count(nal[1:len(nal)-1], []byte{0xff}) == len(nal)-2 {
			v.filler += int64(end)
		} else {
			out = append(out, data[:end]...)
		}
		data = data[end:]
	}
	if len(out) == 5 {
		return nil, nil
	}
	return out, nil
}
