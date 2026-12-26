package disk

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func TestSealRoundtripPlainAndEncrypted(t *testing.T) {
	for _, enc := range []bool{false, true} {
		var key []byte
		if enc {
			key = DeriveKey("s3cret", []byte("0123456789abcdef"), 1000)
		}
		s, err := NewSealer(key)
		if err != nil {
			t.Fatal(err)
		}
		payload := make([]byte, PayloadSize)
		rand.Read(payload)
		phys := make([]byte, BlockSize)
		if err := s.Seal(7, payload, phys); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, PayloadSize)
		if err := s.Unseal(7, phys, got); err != nil {
			t.Fatalf("enc=%v %v", enc, err)
		}
		if !bytes.Equal(payload, got) {
			t.Fatalf("enc=%v 内容不一致", enc)
		}
		// 破坏 1 字节必须被检出
		phys[100] ^= 0x01
		if err := s.Unseal(7, phys, got); err == nil {
			t.Fatalf("enc=%v 未检测到损坏", enc)
		}
		// 块号错位必须被检出
		phys[100] ^= 0x01
		if err := s.Unseal(8, phys, got); err == nil {
			t.Fatalf("enc=%v 未检测到块号错位", enc)
		}
	}
}

func TestKDFDeterministic(t *testing.T) {
	a := DeriveKey("pass", []byte("salt------------"), 2000)
	b := DeriveKey("pass", []byte("salt------------"), 2000)
	c := DeriveKey("pass2", []byte("salt------------"), 2000)
	if !bytes.Equal(a, b) || bytes.Equal(a, c) || len(a) != 32 {
		t.Fatal("KDF 不正确")
	}
}

func TestOpenFileExclusiveLock(t *testing.T) {
	p := t.TempDir() + "/lock.mxfs"
	if err := CreateFile(p, 16); err != nil {
		t.Fatal(err)
	}
	d1, err := OpenFile(p, nil, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer d1.Close()
	if _, err := OpenFile(p, nil, 16); err == nil {
		t.Fatal("第二个进程应被独占锁挡住，却打开成功了")
	} else {
		t.Log("第二个进程被锁挡住:", err)
	}
}
