// Package lzfse 是 github.com/blacktop/lzfse-cgo 的纯 Go 替身，
// 让 go-apfs 能在没有 cgo / mingw 的情况下交叉编译到 windows。
package lzfse

import (
	"bytes"
	"io"

	pure "mergedrive.local/lzgo"
)

// maxDecodedBytes 是单块解压输出的上限：有上限才不会被"解压炸弹"拖死内存。
const maxDecodedBytes = 1 << 30 // 1 GiB

// DecodeBuffer 解码 LZFSE 流（bvx- 系列块）。
// 解码器内部已把畸形输入转成错误，这里再加一层 recover 兜底：任何漏网的 panic
// 都只让这一块返回 nil，不会带走整个进程（批量扫描时尤其重要）。
func DecodeBuffer(src []byte) (out []byte) {
	if len(src) < 4 {
		return nil
	}
	defer func() {
		if v := recover(); v != nil {
			out = nil
		}
	}()
	out, err := io.ReadAll(io.LimitReader(pure.NewReader(bytes.NewReader(src)), maxDecodedBytes))
	if err != nil {
		return nil
	}
	return out
}

// DecodeLZVNBuffer 解码裸 LZVN 数据；不支持时返回 0，调用方按失败处理。
func DecodeLZVNBuffer(src, dst []byte) uint {
	if len(src) >= 4 {
		switch string(src[:4]) {
		case "bvxn", "bvx1", "bvx2", "bvx-":
			out := DecodeBuffer(src)
			if len(out) > 0 {
				n := copy(dst, out)
				return uint(n)
			}
		}
	}
	return 0
}

// LzBitMapDecompressLen 尚未实现，返回失败状态。
func LzBitMapDecompressLen(src, dst []byte) (int, int) {
	return -1, 0
}

// EncodeBuffer / EncodeLZVNBuffer 仅占位。
func EncodeBuffer(src []byte) []byte        { return nil }
func EncodeLZVNBuffer(src, dst []byte) uint { return 0 }

// DecodeBufferInto 解码到预分配缓冲区。
func DecodeBufferInto(src, dst []byte) int {
	out := DecodeBuffer(src)
	if len(out) == 0 {
		return 0
	}
	if len(out) > len(dst) {
		out = out[:len(dst)]
	}
	copy(dst, out)
	return len(out)
}

func DecodeScratchSize() uint                              { return 0 }
func EncodeScratchSize() uint                              { return 0 }
func DecodeBufferWithScratch(src, dst, scratch []byte) int { return DecodeBufferInto(src, dst) }
