package service

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// settings 表的 key 常數（運行時設置熱更新；架構 §5.6）。
const (
	settingTelegramAPIID   = "telegram.api_id"
	settingTelegramAPIHash = "telegram.api_hash" // AES-GCM 加密存儲
)

// ErrCredentialsNotSet 表示 Telegram API 憑證未配置（settings 與啟動配置皆無）。
var ErrCredentialsNotSet = errors.New("telegram: API 憑證未配置（請於 Web 設定頁或環境變數提供）")

// CredentialStore 管理 Telegram API 憑證：settings 表優先（Web 熱更新），
// 回退啟動配置（YAML/環境變數）。API Hash 以 AES-256-GCM 加密落庫。
type CredentialStore struct {
	db  *database.DB
	key [crypt.KeySize]byte
	cfg config.TelegramConfig
}

// NewCredentialStore 建立憑證存儲。
func NewCredentialStore(db *database.DB, key [crypt.KeySize]byte, cfg config.TelegramConfig) *CredentialStore {
	return &CredentialStore{db: db, key: key, cfg: cfg}
}

// TelegramCredentials 為解析後的憑證。
type TelegramCredentials struct {
	APIID   int
	APIHash string
	// Source 標明來源：settings（Web 填寫）| startup（YAML/環境變數）
	Source string
}

// GetTelegramCredentials 依序解析：settings 表 → 啟動配置。
// 兩者皆缺時回傳 ErrCredentialsNotSet。
func (s *CredentialStore) GetTelegramCredentials(ctx context.Context) (TelegramCredentials, error) {
	// settings 表（Web 設置優先：用戶可直接於介面填寫）
	var idStr string
	err := s.db.QueryRowContext(ctx,
		"SELECT value FROM settings WHERE key = ?", settingTelegramAPIID).Scan(&idStr)
	if err == nil {
		id, parseErr := strconv.Atoi(strings.Trim(idStr, `"`))
		if parseErr == nil && id != 0 {
			var hash string
			hashErr := s.db.QueryRowContext(ctx,
				"SELECT value FROM settings WHERE key = ?", settingTelegramAPIHash).Scan(&hash)
			if hashErr == nil && hash != "" {
				dec, decErr := s.decryptHash(hash)
				if decErr == nil && dec != "" {
					return TelegramCredentials{APIID: id, APIHash: dec, Source: "settings"}, nil
				}
			}
			// 有 ID 無 hash（或解密失敗）→ 結合啟動配置的 hash
			if s.cfg.APIHash != "" {
				return TelegramCredentials{APIID: id, APIHash: s.cfg.APIHash, Source: "settings"}, nil
			}
			return TelegramCredentials{}, ErrCredentialsNotSet
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return TelegramCredentials{}, err
	}

	// 回退啟動配置
	if s.cfg.APIID != 0 && s.cfg.APIHash != "" {
		return TelegramCredentials{APIID: s.cfg.APIID, APIHash: s.cfg.APIHash, Source: "startup"}, nil
	}
	return TelegramCredentials{}, ErrCredentialsNotSet
}

// SetTelegramCredentials 寫入 settings 表（Web 表單來源）；
// API Hash 加密落庫（明文僅存在請求主體與內存）。
func (s *CredentialStore) SetTelegramCredentials(ctx context.Context, apiID int, apiHash string) error {
	if apiID <= 0 {
		return errors.New("API ID 需為正整數")
	}
	if strings.TrimSpace(apiHash) == "" {
		return errors.New("API Hash 不可為空")
	}
	sealed, err := crypt.Encrypt(s.key, []byte(apiHash))
	if err != nil {
		return fmt.Errorf("API Hash 加密失敗: %w", err)
	}
	enc := base64.StdEncoding.EncodeToString(sealed)
	now := time.Now().UnixMilli()
	for _, kv := range [][2]string{
		{settingTelegramAPIID, strconv.Itoa(apiID)},
		{settingTelegramAPIHash, enc},
	} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			kv[0], kv[1], now); err != nil {
			return fmt.Errorf("寫入憑證設定失敗: %w", err)
		}
	}
	return nil
}

// decryptHash 解密 settings 中的 API Hash（base64(AES-GCM)）。
func (s *CredentialStore) decryptHash(enc string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	plain, err := crypt.Decrypt(s.key, raw)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// CredentialsSet 回傳憑證是否已配置（供 UI 狀態判斷）。
func (s *CredentialStore) CredentialsSet(ctx context.Context) bool {
	_, err := s.GetTelegramCredentials(ctx)
	return err == nil
}
