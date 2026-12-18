package crypt

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestEnsureKeyGeneratesAndReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")

	key1, err := EnsureKey(path)
	if err != nil {
		t.Fatalf("首次生成金鑰失敗: %v", err)
	}
	key2, err := EnsureKey(path)
	if err != nil {
		t.Fatalf("重複載入金鑰失敗: %v", err)
	}
	if key1 != key2 {
		t.Fatal("重複呼叫 EnsureKey 不應重新生成金鑰")
	}

	// 金鑰檔權限應為 0600（Windows 忽略權限，不在此斷言）
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != KeySize {
		t.Errorf("金鑰檔大小應為 %d 位元組，得 %d", KeySize, info.Size())
	}
}

func TestEnsureKeyRejectsCorrupted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureKey(path); err == nil {
		t.Fatal("長度錯誤的金鑰檔應回傳錯誤")
	}
}

func TestEncryptDecryptRoundtrip(t *testing.T) {
	var key [KeySize]byte
	// 固定測試金鑰
	for i := range key {
		key[i] = byte(i)
	}

	plain := []byte("session-data-測試資料-1234567890")
	sealed, err := Encrypt(key, plain)
	if err != nil {
		t.Fatalf("加密失敗: %v", err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("密文中不可出現明文片段")
	}

	got, err := Decrypt(key, sealed)
	if err != nil {
		t.Fatalf("解密失敗: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("往返資料不一致：得 %q", got)
	}
}

func TestDecryptWrongKey(t *testing.T) {
	var key1, key2 [KeySize]byte
	key1[0] = 1
	key2[0] = 2

	sealed, err := Encrypt(key1, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(key2, sealed); err == nil {
		t.Fatal("錯誤金鑰解密應回傳錯誤")
	}
}

func TestDecryptTampered(t *testing.T) {
	var key [KeySize]byte
	sealed, err := Encrypt(key, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	sealed[len(sealed)-1] ^= 0xFF // 篡改最後一個位元組
	if _, err := Decrypt(key, sealed); err == nil {
		t.Fatal("遭篡改的密文解密應回傳錯誤")
	}
}

func TestDecryptTooShort(t *testing.T) {
	var key [KeySize]byte
	if _, err := Decrypt(key, []byte("abc")); err == nil {
		t.Fatal("過短密文應回傳 ErrCiphertextTooShort")
	}
}

// 多個 goroutine 同時首次 EnsureKey：所有呼叫必須取得同一把落盤金鑰，
// 且不殘留任何臨時檔。
func TestEnsureKeyConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	const workers = 8
	var (
		wg   sync.WaitGroup
		keys [workers][KeySize]byte
		errs [workers]error
	)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			keys[i], errs[i] = EnsureKey(path)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d EnsureKey 失敗: %v", i, errs[i])
		}
		if keys[i] != keys[0] {
			t.Fatalf("worker %d 取得不同金鑰（表示存在競態）", i)
		}
	}
	onDisk, err := EnsureKey(path)
	if err != nil || onDisk != keys[0] {
		t.Fatalf("磁碟金鑰與併發結果不一致: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "master.key" {
			t.Errorf("不應殘留臨時檔：%s", e.Name())
		}
	}
}
