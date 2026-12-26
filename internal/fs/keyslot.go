package fs

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"

	"mergedrive/internal/disk"
)

// 钥匙槽（v2）：卷的数据密钥（DEK）与口令分开。
//
//	口令 --PBKDF2--> KEK --AES-GCM--> 包住 DEK 存进超级块
//	数据块永远用 DEK 加解密，所以换口令只重包 32 字节，
//	不存在"整卷重写到一半掉电、卷半新半旧不可读"的窗口。
//
// 老卷（v1，DEK 就是 PBKDF2(口令) 本身）打开后第一次 rekey 会自动升级到 v2：
// 那时 DEK 已经在内存里，同样只重包、不动数据。

const (
	dekLen     = 32
	wrappedLen = dekLen + 16 // GCM 认证标签
)

// wrapKey 用 KEK 包住 DEK，返回 nonce 与密文。
func wrapKey(kek, dek []byte) (nonce [12]byte, wrapped [wrappedLen]byte, err error) {
	blk, err := aes.NewCipher(kek)
	if err != nil {
		return nonce, wrapped, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nonce, wrapped, err
	}
	if _, err = rand.Read(nonce[:]); err != nil {
		return nonce, wrapped, err
	}
	ct := aead.Seal(nil, nonce[:], dek, nil)
	if len(ct) != wrappedLen {
		return nonce, wrapped, fmt.Errorf("钥匙槽长度异常: %d", len(ct))
	}
	copy(wrapped[:], ct)
	return nonce, wrapped, nil
}

// unwrapKey 用 KEK 打开钥匙槽，拿回 DEK。
func unwrapKey(kek []byte, nonce [12]byte, wrapped [wrappedLen]byte) ([]byte, error) {
	blk, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	dek, err := aead.Open(nil, nonce[:], wrapped[:], nil)
	if err != nil || len(dek) != dekLen {
		return nil, fmt.Errorf("%w: 钥匙槽打不开（口令不对，或超级块里的钥匙槽被改坏）", ErrBadPass)
	}
	return dek, nil
}

// keyFromPass 按超级块的 KDF 参数派生出能开这个卷的 DEK。
// 返回的 second 是"数据密钥的来源"，只用于文案（钥匙槽 / 老式直接派生）。
func (s *Super) keyFromPass(pass string) (dek []byte, viaSlot bool, err error) {
	kek := disk.DeriveKey(pass, s.Salt[:], int(s.KDFIter))
	if s.Flags&FlagKeySlot != 0 {
		dek, err = unwrapKey(kek, s.KeyNonce, s.WrappedKey)
		return dek, true, err
	}
	return kek, false, nil
}

// recoverAlphabet 避开易混字符（0/O、1/I/L），恢复码方便手抄口述。
const recoverAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// genRecoveryCode 生成 24 位恢复码。
func genRecoveryCode() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = recoverAlphabet[int(b[i])%len(recoverAlphabet)]
	}
	return string(b), nil
}

// keyFromRecovery 用恢复码派生 KEK 打开恢复钥匙槽，拿回 DEK。
func (s *Super) keyFromRecovery(code string) ([]byte, error) {
	kek := disk.DeriveKey(code, s.Salt[:], int(s.KDFIter))
	return unwrapKey(kek, s.RecoverNonce, s.RecoverWrapped)
}

// HasRecovery 报告是否已启用恢复钥匙槽。
func (fs *FS) HasRecovery() bool { return fs.sup.Flags&FlagRecover != 0 }

// SetupRecovery 生成恢复码并把 DEK 用恢复码派生的 KEK 再包一份存进超级块；
// 返回的恢复码只在本次打印，卷上不落明文，丢了只能重新生成一份。
func (fs *FS) SetupRecovery() (string, error) {
	if !fs.sup.Encrypted() {
		return "", fmt.Errorf("这个卷没有加密，没有恢复密钥可设")
	}
	if len(fs.vkey) != dekLen {
		return "", fmt.Errorf("%w: 内存里没有数据密钥", ErrCorrupt)
	}
	code, err := genRecoveryCode()
	if err != nil {
		return "", err
	}
	kek := disk.DeriveKey(code, fs.sup.Salt[:], int(fs.sup.KDFIter))
	nonce, wrapped, err := wrapKey(kek, fs.vkey)
	if err != nil {
		return "", err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.ro {
		return "", ErrReadOnly
	}
	fs.sup.RecoverNonce = nonce
	fs.sup.RecoverWrapped = wrapped
	fs.sup.Flags |= FlagRecover
	fs.sup.Gen++
	buf := fs.sup.encode()
	if fs.sup.Gen%2 == 0 {
		if err := fs.dev.WriteRaw(SuperB, buf); err != nil {
			return "", err
		}
		if err := fs.dev.Sync(); err != nil {
			return "", err
		}
		return code, fs.dev.WriteRaw(SuperA, buf)
	}
	if err := fs.dev.WriteRaw(SuperA, buf); err != nil {
		return "", err
	}
	if err := fs.dev.Sync(); err != nil {
		return "", err
	}
	return code, fs.dev.WriteRaw(SuperB, buf)
}

// Rekey 换口令：只重包钥匙槽，数据块一个都不动。
//
// 掉电窗口：两个超级块槽依次写，任一时刻至少有一个槽是完整可用的；
// 两次写之间掉电的话，旧口令和新口令都能开（各自对应一个槽），
// 下次成功写入就把两边都收敛到新口令。
func (fs *FS) Rekey(newPass string) error {
	if !fs.sup.Encrypted() {
		return fmt.Errorf("这个卷没有加密，没有口令可换（要加密请在 mkfs 时给 --pass）")
	}
	if len(newPass) < 8 {
		return fmt.Errorf("新口令至少 8 个字符")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.ro {
		return ErrReadOnly
	}
	if len(fs.vkey) != dekLen {
		return fmt.Errorf("%w: 内存里没有数据密钥", ErrCorrupt)
	}
	// 沿用本卷既有 salt 与迭代次数：恢复钥匙槽的 KEK 也是用这份 salt 派生的，
	// 换口令若换 salt，旧恢复码就解不开恢复槽；DEK 没变，无需动恢复槽。
	iter := int(fs.sup.KDFIter)
	if iter == 0 {
		iter = 120000
	}
	kek := disk.DeriveKey(newPass, fs.sup.Salt[:], iter)
	nonce, wrapped, err := wrapKey(kek, fs.vkey)
	if err != nil {
		return err
	}
	// 老卷第一次换口令时顺便升级成 v2 钥匙槽（数据密钥不变，所以同样不用重写数据）。
	fs.sup.KDFIter = uint32(iter)
	fs.sup.KeyNonce = nonce
	fs.sup.WrappedKey = wrapped
	fs.sup.Flags |= FlagEncrypted | FlagKeySlot
	if fs.sup.Version < 2 {
		fs.sup.Version = 2
	}
	fs.sup.Gen++
	buf := fs.sup.encode()
	// 先写"当前不用的那个槽"，再写另一个；两个都写，避免下次打开靠代次侥幸。
	if fs.sup.Gen%2 == 0 {
		if err := fs.dev.WriteRaw(SuperB, buf); err != nil {
			return err
		}
		if err := fs.dev.Sync(); err != nil {
			return err
		}
		return fs.dev.WriteRaw(SuperA, buf)
	}
	if err := fs.dev.WriteRaw(SuperA, buf); err != nil {
		return err
	}
	if err := fs.dev.Sync(); err != nil {
		return err
	}
	return fs.dev.WriteRaw(SuperB, buf)
}

// KeySlot 报告这个卷是否已用钥匙槽（v2）保存数据密钥。
func (fs *FS) KeySlot() bool { return fs.sup.Flags&FlagKeySlot != 0 }
