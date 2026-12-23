package telegram

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/omniarchive/internal/crypt"
)

// sessionPathLocks 依 session 檔路徑序列化讀寫：多個 Manager（各工作任務
// 或 Web 請求各自建立連線）與多執行緒可能同時存取同一份加密 session 檔；
// 未序列化時共用固定 .tmp 會互相截斷、rename 失敗或寫出混合密文造成損毀。
var sessionPathLocks sync.Map // map[string]*sync.Mutex

func sessionLock(path string) *sync.Mutex {
	mu, _ := sessionPathLocks.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// EncryptedFileStorage 實作 gotd session.Storage：將 MTProto session 以
// AES-256-GCM 加密後寫入單一檔案（0o600）。
//
// Session 為高度敏感資料（可冒用帳號、甚至解密歷史消息，見 gotd 官方註釋），
// 絕不以明文落盤；加密金鑰為 data 目錄的 master.key。
type EncryptedFileStorage struct {
	// Path 為加密 session 檔案路徑（通常為 <data_dir>/session.enc）。
	Path string
	// Key 為 AES-256 master key。
	Key [crypt.KeySize]byte
}

// 編譯期斷言：EncryptedFileStorage 滿足 gotd session.Storage 接口。
var _ session.Storage = (*EncryptedFileStorage)(nil)

// LoadSession 讀取並解密 session；檔案不存在時回傳 session.ErrNotFound
// （gotd 約定：Storage 實作以該錯誤表示「尚未有 session」）。
func (s *EncryptedFileStorage) LoadSession(ctx context.Context) ([]byte, error) {
	_ = ctx // 接口要求；本地檔案讀取不使用 context
	mu := sessionLock(s.Path)
	mu.Lock()
	defer mu.Unlock()

	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, session.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("telegram: 讀取 session 檔失敗: %w", err)
	}
	plain, err := crypt.Decrypt(s.Key, data)
	if err != nil {
		return nil, fmt.Errorf("telegram: session 解密失敗（master.key 是否與建立 session 時一致？）: %w", err)
	}
	return plain, nil
}

// StoreSession 加密後以「唯一臨時檔 + fsync + rename」原子寫入；
// 同路徑寫入以 sessionLock 序列化，避免半寫入或互相覆寫損毀 session。
func (s *EncryptedFileStorage) StoreSession(ctx context.Context, data []byte) error {
	_ = ctx
	sealed, err := crypt.Encrypt(s.Key, data)
	if err != nil {
		return fmt.Errorf("telegram: session 加密失敗: %w", err)
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("telegram: 建立 session 目錄失敗: %w", err)
	}

	mu := sessionLock(s.Path)
	mu.Lock()
	defer mu.Unlock()

	// 唯一臨時檔（0600，CreateTemp 建立）：即使未來有未經鎖的呼叫者，
	// 也不會與其他寫入共用同一個 .tmp 而互相截斷。
	tmpFile, err := os.CreateTemp(dir, "."+filepath.Base(s.Path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("telegram: 建立 session 臨時檔失敗: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(sealed); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("telegram: 寫入 session 臨時檔失敗: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("telegram: 刷寫 session 臨時檔失敗: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("telegram: 關閉 session 臨時檔失敗: %w", err)
	}
	if err := os.Rename(tmpPath, s.Path); err != nil {
		return fmt.Errorf("telegram: 原子化 session 檔失敗: %w", err)
	}
	cleanup = false
	return nil
}

// Clear 刪除本地加密 session 檔（登出時使用）；檔案不存在視為成功。
func (s *EncryptedFileStorage) Clear(ctx context.Context) error {
	_ = ctx
	mu := sessionLock(s.Path)
	mu.Lock()
	defer mu.Unlock()

	if err := os.Remove(s.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("telegram: 刪除 session 檔失敗: %w", err)
	}
	return nil
}

// Exists 回傳本地是否已有加密 session 檔（診斷與提示用）。
func (s *EncryptedFileStorage) Exists() bool {
	mu := sessionLock(s.Path)
	mu.Lock()
	defer mu.Unlock()
	_, err := os.Stat(s.Path)
	return err == nil
}
