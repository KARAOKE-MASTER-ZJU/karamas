package mp4

import (
	"bytes"
	"crypto/aes"
	"encoding/hex"
	"slices"
	"testing"
)

func fromHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 明文字节不消耗密钥流，跨子样本保持连续。数据来自 NIST SP 800-38A F.5.1。
func TestClearGapsDoNotConsumeKeystream(t *testing.T) {
	key := Key(fromHex(t, "2b7e151628aed2a6abf7158809cf4f3c"))
	join := func(first, second string) []byte {
		return slices.Concat([]byte("clear"), fromHex(t, first), []byte("gap"), fromHex(t, second))
	}
	payload := join("874d6191b620e3261bef6864990db6ce", "9806f66b7970fdff8617187bb9fffdff")
	info := &reader{data: slices.Concat(fromHex(t, "f0f1f2f3f4f5f6f7f8f9fafbfcfdfeff"), []byte{0, 2, 0, 5, 0, 0, 0, 16, 0, 3, 0, 0, 0, 16})}
	if err := decryptSample(payload, info, true, encryption{ivSize: 16, protected: true}, map[Key]Key{{}: key}); err != nil {
		t.Fatal(err)
	}
	if want := join("6bc1bee22e409f96e93d7e117393172a", "ae2d8a571e03ac9c9eb76fac45af8e51"); !bytes.Equal(payload, want) {
		t.Errorf("解密结果为 %x", payload)
	}
}

// CENC 的计数器只有低 64 位，回绕时不能向高 64 位进位。
func TestCounterWrapsWithinLow64Bits(t *testing.T) {
	block, err := aes.NewCipher(make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	iv := [16]byte{7, 8: 255, 255, 255, 255, 255, 255, 255, 255}
	got := make([]byte, 40)
	stream := &ctr64{block: block, iv: iv}
	for _, part := range [][]byte{got[:5], got[5:17], got[17:]} {
		stream.xor(part)
	}
	want := make([]byte, 48)
	block.Encrypt(want, iv[:])
	for i := range byte(2) {
		block.Encrypt(want[16*(i+1):], []byte{7, 15: i})
	}
	if !bytes.Equal(got, want[:40]) {
		t.Errorf("密钥流为 %x，应为 %x", got, want[:40])
	}
}
