// Package crypt 提供 AES-256-GCM 加密助手。
//
// 用途：Telegram session（可冒用帳號）與壓縮包密碼庫的靜態保護。
// 金鑰為本地 master key 檔案（0o600，32 位元組隨機），首次使用時自動生成。
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// KeySize 為 AES-256 金鑰長度（位元組）。
const KeySize = 32

// ErrCiphertextTooShort 表示密文長度不足以容納 nonce，多半為檔案損毀或格式錯誤。
var ErrCiphertextTooShort = errors.New("crypt: 密文長度不足")

// EnsureKey 載入 master key；檔案不存在時生成 32 位元組隨機金鑰並以 0o600 寫入。
// 冪等且並發安全：多程序同時首次啟動時僅一方成功建立，其餘改讀其金鑰，
// 絕不讓不同程序各自使用未落盤的金鑰造成後續加密資料無法解密。
func EnsureKey(path string) ([KeySize]byte, error) {
	var key [KeySize]byte
	if data, err := os.ReadFile(path); err == nil {
		if len(data) != KeySize {
			return key, fmt.Errorf("crypt: master key 長度為 %d 位元組，預期 %d（檔案可能損毀）", len(data), KeySize)
		}
		copy(key[:], data)
		// 既有金鑰也必須收緊權限：備份還原、手工複製或事後被 chmod 成 0644 時，
		// 同機其他使用者可讀取金鑰並解密所有 session、API hash 與密碼庫。
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(path, 0o600)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return key, fmt.Errorf("crypt: 讀取 master key 失敗: %w", err)
	}

	if _, err := rand.Read(key[:]); err != nil {
		return key, fmt.Errorf("crypt: 生成金鑰失敗: %w", err)
	}
	created, err := writeKeyFileExclusive(path, key[:])
	if err != nil {
		return key, err
	}
	if created {
		return key, nil
	}
	// 其他程序已搶先建立：丟棄本地候選金鑰，改讀磁碟上的既有金鑰
	data, err := os.ReadFile(path)
	if err != nil {
		return key, fmt.Errorf("crypt: 讀取並行建立的 master key 失敗: %w", err)
	}
	if len(data) != KeySize {
		return key, fmt.Errorf("crypt: master key 長度為 %d 位元組，預期 %d", len(data), KeySize)
	}
	copy(key[:], data)
	return key, nil
}

// writeKeyFileExclusive 以唯一臨時檔 + 原子 hard link（不存在才建立）寫入
// 金鑰；回傳 created=false 表示目標已存在（由其他程序建立），呼叫方須改讀
// 既有金鑰，不可覆寫或繼續使用自己的候選值。
func writeKeyFileExclusive(path string, data []byte) (bool, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return false, fmt.Errorf("crypt: 建立金鑰目錄失敗: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".master-key-*.tmp")
	if err != nil {
		return false, fmt.Errorf("crypt: 建立金鑰臨時檔失敗: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("crypt: 寫入金鑰臨時檔失敗: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("crypt: 刷寫金鑰臨時檔失敗: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("crypt: 關閉金鑰臨時檔失敗: %w", err)
	}

	// hard link 在目標已存在時原子失敗，不會覆寫贏家已寫入的金鑰
	if err := os.Link(tmpPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		// 少數檔案系統不支援 hard link：退回 O_EXCL 直接建立（仍保證不覆寫）
		f, oerr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(oerr, os.ErrExist) {
			return false, nil
		}
		if oerr != nil {
			return false, fmt.Errorf("crypt: 建立 master key 失敗: %w", oerr)
		}
		if _, werr := f.Write(data); werr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return false, fmt.Errorf("crypt: 寫入 master key 失敗: %w", werr)
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return false, fmt.Errorf("crypt: 刷寫 master key 失敗: %w", serr)
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(path)
			return false, fmt.Errorf("crypt: 關閉 master key 失敗: %w", cerr)
		}
		return true, nil
	}
	cleanup = false
	_ = os.Remove(tmpPath) // link 已建立目標，移除自己的臨時檔
	return true, nil
}

// Encrypt 以 AES-256-GCM 加密；輸出為 nonce || ciphertext。
func Encrypt(key [KeySize]byte, plaintext []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("crypt: 生成 nonce 失敗: %w", err)
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt 解密 Encrypt 的輸出；金鑰錯誤或密文遭篡改時回傳錯誤。
func Decrypt(key [KeySize]byte, data []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(data) < gcm.NonceSize() {
		return nil, ErrCiphertextTooShort
	}
	nonce, ciphertext := data[:gcm.NonceSize()], data[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ciphertext, nil)
}

// EncryptBase64 加密後以標準 Base64 字串回傳，便於存入文字設定欄位。
func EncryptBase64(key [KeySize]byte, plaintext []byte) (string, error) {
	enc, err := Encrypt(key, plaintext)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(enc), nil
}

// DecryptBase64 解碼標準 Base64 密文字串並解密。
func DecryptBase64(key [KeySize]byte, encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("crypt: Base64 解碼失敗: %w", err)
	}
	return Decrypt(key, raw)
}

func newGCM(key [KeySize]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("crypt: 建立 AES cipher 失敗: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypt: 建立 GCM 失敗: %w", err)
	}
	return gcm, nil
}
