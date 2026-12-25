package lzfse

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// maxPayloadBytes 是单个 LZVN/LZFSE 块允许的声明大小上限（64 MiB）。
// APFS 的压缩块远小于这个值，超过就是畸形输入，不能照单分配。
const maxPayloadBytes = 64 << 20

type lzvnDecoder struct {
	r      io.Reader
	w      io.Writer
	buffer *bytes.Buffer

	header struct {
		n_raw_bytes     uint32
		n_payload_bytes uint32
	}
}

// at the beginning of each lzvn block
func newLzvnDecoder(r io.Reader, w io.Writer) (*lzvnDecoder, error) {
	decoder := &lzvnDecoder{
		r: r,
		w: w,
	}

	// 注意：不能对 decoder.header 直接 binary.Read —— 它的字段未导出，
	// 反射赋值会 panic（reflect.Value.SetUint using value obtained using
	// unexported field），导致所有 LZVN 块解码失败。这里逐字段显式读。
	var raw struct {
		NRaw     uint32
		NPayload uint32
	}
	if err := binary.Read(r, binary.LittleEndian, &raw); err != nil {
		return nil, err
	}
	decoder.header.n_raw_bytes = raw.NRaw
	decoder.header.n_payload_bytes = raw.NPayload

	// 容量直接取镜像里的 u32，等于把内存分配权交给输入：0xFFFFFFFF 会让
	// make 直接 fatal OOM（recover 也救不回来）。这里按 64 MiB 上限夹紧。
	if decoder.header.n_payload_bytes > maxPayloadBytes {
		return nil, fmt.Errorf("LZVN 块声明的大小 %d 超过上限 %d", decoder.header.n_payload_bytes, maxPayloadBytes)
	}

	b := make([]byte, 0, decoder.header.n_payload_bytes)
	decoder.buffer = bytes.NewBuffer(b)

	return decoder, nil
}

type lzvnOpCode byte

const (
	nop lzvnOpCode = iota
	end_of_stream
	undefined

	small_literal
	large_literal

	small_match
	large_match

	small_distance
	large_distance
	medium_distance
	previous_distance
)

var opcode_table = [256]lzvnOpCode{
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, end_of_stream, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, nop, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, nop, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, undefined, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, undefined, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, undefined, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, undefined, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, undefined, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
	undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance,
	medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance,
	medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance,
	medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance, medium_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	small_distance, small_distance, small_distance, small_distance, small_distance, small_distance, previous_distance, large_distance,
	undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
	undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
	large_literal, small_literal, small_literal, small_literal, small_literal, small_literal, small_literal, small_literal,
	small_literal, small_literal, small_literal, small_literal, small_literal, small_literal, small_literal, small_literal,
	large_match, small_match, small_match, small_match, small_match, small_match, small_match, small_match,
	small_match, small_match, small_match, small_match, small_match, small_match, small_match, small_match,
}

type lzvnOp struct {
	code lzvnOpCode
	l    byte
	m    byte
	d    uint16
}

func newLzvnOp(r io.Reader, op *lzvnOp) (*lzvnOp, error) {
	if nil == op {
		op = &lzvnOp{}
	}

	var first_byte byte
	if err := binary.Read(r, binary.LittleEndian, &first_byte); err != nil {
		return nil, err
	}

	op.code = opcode_table[first_byte]
	switch op.code {
	case small_distance:
		var second_byte byte
		if err := binary.Read(r, binary.LittleEndian, &second_byte); err != nil {
			return nil, err
		}

		op.l = extractByte(first_byte, 6, 2)
		op.m = extractByte(first_byte, 3, 3) + 3
		op.d = (extractUint16(uint16(first_byte), 0, 3) << 8) | uint16(second_byte)

	case medium_distance:
		var bytes2and3 uint16
		if err := binary.Read(r, binary.LittleEndian, &bytes2and3); err != nil {
			return nil, err
		}

		op.l = extractByte(first_byte, 3, 2)
		op.m = ((extractByte(first_byte, 0, 3) << 2) | byte(extractUint16(bytes2and3, 0, 2)) + 3)
		op.d = extractUint16(bytes2and3, 2, 14)

	case large_distance:
		var bytes2and3 uint16
		if err := binary.Read(r, binary.LittleEndian, &bytes2and3); err != nil {
			return nil, err
		}

		op.l = extractByte(first_byte, 6, 2)
		op.m = extractByte(first_byte, 3, 3) + 3
		op.d = bytes2and3

	case previous_distance:
		op.l = extractByte(first_byte, 6, 2)
		op.m = extractByte(first_byte, 3, 3) + 3

	case small_match:
		op.m = extractByte(first_byte, 0, 4)

	case large_match:
		var second_byte byte
		if err := binary.Read(r, binary.LittleEndian, &second_byte); err != nil {
			return nil, err
		}
		op.m = second_byte + 16

	case small_literal:
		op.l = extractByte(first_byte, 0, 4)

	case large_literal:
		var second_byte byte
		if err := binary.Read(r, binary.LittleEndian, &second_byte); err != nil {
			return nil, err
		}
		op.l = second_byte + 16

	case end_of_stream:
		var b [7]byte
		if n, err := r.Read(b[:]); n != 7 {
			return nil, err
		}
	}

	return op, nil
}

func (dec *lzvnDecoder) Decode() error {
	var op *lzvnOp
	var opErr error

loop:
	for {
		// Get the operation
		if op, opErr = newLzvnOp(dec.r, op); opErr != nil {
			return opErr
		}

		switch op.code {
		// Distance operations
		case small_distance:
			fallthrough
		case medium_distance:
			fallthrough
		case large_distance:
			fallthrough
		case previous_distance:
			dec.copyLiteralAndMatch(op.l, op.m, op.d)

		// Match operations
		case small_match:
			fallthrough
		case large_match:
			dec.copyMatch(op.m, op.d)

		// Literal operations
		case small_literal:
			fallthrough
		case large_literal:
			dec.copyLiteral(op.l)

		// Other operations
		case nop:
		case end_of_stream:
			break loop
		case undefined:
			// 压缩流里的未定义操作码属于损坏/恶意输入，不能 panic 带走整个进程。
			return fmt.Errorf("LZVN 未定义操作码（已解码 %d 字节）", dec.buffer.Len())
		}
	}

	if _, err := dec.w.Write(dec.buffer.Bytes()); err != nil {
		return err
	}

	return nil
}

func decodeLZVNBlock(cr *cachedReader, cw *cachedWriter) error {
	if decoder, err := newLzvnDecoder(cr, cw); err != nil {
		return err
	} else {
		return decoder.Decode()
	}
}

func bufferCopyMD(buf *bytes.Buffer, m, d int) error {
	if m <= 0 {
		return nil
	}
	// 距离/长度都来自压缩流，必须自己校验区间：越界切片会直接 panic，
	// 而 d 大于已输出长度时 start 会变成负数。
	if d <= 0 || d > buf.Len() {
		return fmt.Errorf("LZVN 回溯距离非法：d=%d, 已输出=%d", d, buf.Len())
	}
	start := buf.Len() - d
	if start+m > buf.Len() {
		return fmt.Errorf("LZVN 回溯长度越界：start=%d, m=%d, 已输出=%d", start, m, buf.Len())
	}
	src := buf.Bytes()
	toCopy := src[start : start+m]

	if n, err := buf.Write(toCopy); err != nil {
		return err
	} else if n != len(toCopy) {
		return fmt.Errorf("LZVN 回溯写入不完整：写入 %d 字节，应为 %d", n, len(toCopy))
	}

	return nil
}

// copyMatch copies M bytes from output - D to output
func (dec *lzvnDecoder) copyMatch(m byte, d uint16) error {
	return bufferCopyMD(dec.buffer, int(m), int(d))
}

// copyLiteral copies L bytes from src to dst
func (dec *lzvnDecoder) copyLiteral(l byte) error {
	if _, err := io.CopyN(dec.buffer, dec.r, int64(l)); err != nil {
		return err
	}

	return nil
}

// copyLiteralAndMatch copies a literal and then a match from output - d to output
func (dec *lzvnDecoder) copyLiteralAndMatch(l, m byte, d uint16) error {
	if err := dec.copyLiteral(l); err != nil {
		return err
	}

	return dec.copyMatch(m, d)
}

func extract64(container uint64, lsb, width int) uint64 {
	if width == 64 {
		return container
	}
	return (container >> lsb) & ((1 << width) - 1)
}

func extractByte(container byte, lsb, width int) byte {
	return byte(extract64(uint64(container), lsb, width))
}

func extractUint16(container uint16, lsb, width int) uint16 {
	return uint16(extract64(uint64(container), lsb, width))
}
