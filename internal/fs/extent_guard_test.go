package fs

import (
	"encoding/binary"
	"testing"
)

// 损坏/构造过的镜像可以给出 RawLen 高达 4 GB 的 extent 记录。
// 读文件时会 make([]byte, e.RawLen)，不校验就等于让别人决定分配多大内存。
func TestDecodeExtentRejectsOversizedLen(t *testing.T) {
	ok := make([]byte, 28)
	binary.BigEndian.PutUint32(ok[0:4], ChunkSize)
	binary.BigEndian.PutUint32(ok[4:8], 100)
	if _, err := decodeExtent(ok); err != nil {
		t.Fatalf("正常的 extent 不该被拒：%v", err)
	}

	big := make([]byte, 28)
	binary.BigEndian.PutUint32(big[0:4], 4_000_000_000)
	binary.BigEndian.PutUint32(big[4:8], 100)
	if _, err := decodeExtent(big); err != ErrCorrupt {
		t.Fatalf("RawLen 4e9 应判为损坏，得到 %v", err)
	}

	bigStored := make([]byte, 28)
	binary.BigEndian.PutUint32(bigStored[0:4], 100)
	binary.BigEndian.PutUint32(bigStored[4:8], 4_000_000_000)
	if _, err := decodeExtent(bigStored); err != ErrCorrupt {
		t.Fatalf("StoredLen 4e9 应判为损坏，得到 %v", err)
	}

	if _, err := decodeExtent(make([]byte, 20)); err != ErrCorrupt {
		t.Fatalf("短记录应判为损坏，得到 %v", err)
	}
}
