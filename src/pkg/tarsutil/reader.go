// Package tarsutil 为虎牙取流和弹幕提供带长度检查的 Tars 读取方法。
package tarsutil

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/TarsCloud/TarsGo/tars/protocol/codec"
)

// ReadBytes 读取 Tars 的 byte 向量。
func ReadBytes(r *codec.Reader, tag byte) ([]byte, error) {
	if _, err := r.SkipTo(codec.SimpleList, tag, true); err != nil {
		return nil, err
	}
	if _, err := r.SkipTo(codec.BYTE, 0, true); err != nil {
		return nil, err
	}
	var size int32
	if err := r.ReadInt32(&size, 0, true); err != nil {
		return nil, err
	}
	return readExact(r, int(size))
}

// TarsGo 的 Len 是缓冲区总长。Next 在数据不足时只返回剩余部分，仍须核对实际长度。
func readExact(r *codec.Reader, size int) ([]byte, error) {
	if size < 0 || size > r.Len() {
		return nil, fmt.Errorf("虎牙消息长度异常: %d", size)
	}
	data := r.Next(size)
	if len(data) != size {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}

// ReadString 读取 Tars 字符串。TarsGo 的 ReadString 不检查实际读到的字节数，需自行读取长度前缀。
func ReadString(r *codec.Reader, tag byte, required bool) (string, error) {
	ok, typ, err := r.SkipToNoCheck(tag, required)
	if err != nil || !ok {
		return "", err
	}
	var size int
	switch typ {
	case codec.STRING1:
		prefix, err := readExact(r, 1)
		if err != nil {
			return "", err
		}
		size = int(prefix[0])
	case codec.STRING4:
		prefix, err := readExact(r, 4)
		if err != nil {
			return "", err
		}
		size = int(binary.BigEndian.Uint32(prefix))
	default:
		return "", fmt.Errorf("虎牙字段 %d 不是字符串，类型为 %d", tag, typ)
	}
	data, err := readExact(r, size)
	return string(data), err
}
