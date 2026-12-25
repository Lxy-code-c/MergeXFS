package disk

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"testing"
)

// 同一个块号重写两次，密文必须不同（否则就是 GCM nonce 复用）。
func TestSealSameBlockTwiceDiffers(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	s, err := NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	// 明文故意做成"同一个块号、改了一个字节"——旧实现下 nonce 完全一样。
	p1 := make([]byte, PayloadSize)
	p2 := make([]byte, PayloadSize)
	copy(p1, "余额: 100 元")
	copy(p2, "余额: 900 元")

	a := make([]byte, BlockSize)
	b := make([]byte, BlockSize)
	if err := s.Seal(7, p1, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Seal(7, p2, b); err != nil {
		t.Fatal(err)
	}
	if salt := binary.BigEndian.Uint32(a[12:16]); salt == 0 {
		t.Fatal("新写入的块盐不能是 0（0 是旧格式标记）")
	}
	if bytes.Equal(a[48:], b[48:]) {
		t.Fatal("同一块号两次写入的密文相同 = nonce 复用了")
	}
	if bytes.Equal(a[12:16], b[12:16]) {
		t.Fatal("两次写入用了同一个盐")
	}
	// 两条密文都得能各自解回原样
	out := make([]byte, PayloadSize)
	if err := s.Unseal(7, a, out); err != nil || !bytes.Equal(out, p1) {
		t.Fatalf("第一份解不回来: %v", err)
	}
	if err := s.Unseal(7, b, out); err != nil || !bytes.Equal(out, p2) {
		t.Fatalf("第二份解不回来: %v", err)
	}
}

// 旧卷（盐恒为 0、AAD 只有块号）必须还能读——不然后果是"升级就打不开老卷"。
func TestUnsealLegacyBlock(t *testing.T) {
	key := bytes.Repeat([]byte{0x22}, 32)
	s, err := NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(blk)

	payload := make([]byte, PayloadSize)
	copy(payload, "旧格式明文")
	// 按 v0.1.24 的写法手工封块：盐 0、nonce=块号||0、AAD=头 8 字节
	phys := make([]byte, BlockSize)
	binary.BigEndian.PutUint64(phys[0:8], 42)
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[0:8], 42)
	ct := aead.Seal(nil, nonce[:], payload, phys[0:8])
	copy(phys[48:], ct[:PayloadSize])
	copy(phys[16:32], ct[PayloadSize:])

	out := make([]byte, PayloadSize)
	if err := s.Unseal(42, phys, out); err != nil {
		t.Fatalf("旧格式块读不出来: %v", err)
	}
	if !bytes.Equal(out, payload) {
		t.Fatal("旧格式块解出的明文不对")
	}
}

// 盐在 AAD 里：改一个字节就必须报损坏，而不是悄悄解出错的明文。
func TestTamperSaltRejected(t *testing.T) {
	s, err := NewSealer(bytes.Repeat([]byte{0x33}, 32))
	if err != nil {
		t.Fatal(err)
	}
	phys := make([]byte, BlockSize)
	if err := s.Seal(9, bytes.Repeat([]byte{0xAB}, PayloadSize), phys); err != nil {
		t.Fatal(err)
	}
	phys[13] ^= 0x80
	out := make([]byte, PayloadSize)
	if err := s.Unseal(9, phys, out); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("改盐后应当报 ErrCorrupt，实际 %v", err)
	}
}

// 密文里不能出现明文片段（别把 payload 原样留在块里）。
func TestCiphertextHidesPlaintext(t *testing.T) {
	s, _ := NewSealer(bytes.Repeat([]byte{0x44}, 32))
	payload := make([]byte, PayloadSize)
	copy(payload, "MXFS-SECRET-MARKER-0123456789")
	phys := make([]byte, BlockSize)
	if err := s.Seal(3, payload, phys); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(phys, []byte("MXFS-SECRET-MARKER")) {
		t.Fatal("明文出现在物理块里")
	}
}
