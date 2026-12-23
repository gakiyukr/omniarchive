// Package adminauth 管理 Web 管理員的登入憑證。
//
// 憑證存於 settings 表：使用者名稱以明文保存，密碼只存 PBKDF2-SHA256 雜湊
// （每次設定重新產生隨機鹽），資料庫外洩也無法還原密碼。憑證不存在即代表
// 尚未完成初始化（OOBE）；伺服器與 CLI 共用同一套讀寫與驗證邏輯，
// 「忘記密碼」由 CLI 直接覆寫雜湊即可，不需要舊密碼。
package adminauth

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
)

const (
	// SettingUsername 為管理員使用者名稱（明文 JSON 字串）。
	SettingUsername = "auth.admin_username"
	// SettingHash 為密碼雜湊（格式見 hashScheme）。
	SettingHash = "auth.admin_password_hash"
	// settingLegacyEnc 為舊版以 AES 可逆加密保存的密碼；改為雜湊後一律刪除，
	// 避免舊密文長期殘留。
	settingLegacyEnc = "auth.admin_password_enc"

	hashScheme     = "pbkdf2-sha256"
	hashIterations = 600000
	saltBytes      = 16
	keyBytes       = 32
)

var (
	// ErrNotInitialized 表示尚未設定管理員憑證。
	ErrNotInitialized = errors.New("adminauth: 管理員憑證尚未初始化")
	// ErrInvalidCredentials 表示使用者名稱或密碼格式不符政策。
	ErrInvalidCredentials = errors.New("adminauth: 憑證格式不符")
	// ErrAlreadyInitialized 表示已初始化，不可重複設定。
	ErrAlreadyInitialized = errors.New("adminauth: 管理員憑證已初始化")
)

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,32}$`)

// ValidateUsername 檢查使用者名稱：3–32 個英數、底線、點或連字號。
// 限制字元集可避免顯示、URL 與日誌上的歧義。
func ValidateUsername(v string) error {
	if !usernameRe.MatchString(strings.TrimSpace(v)) {
		return fmt.Errorf("%w：使用者名稱需為 3–32 個英文字母、數字、底線、點或連字號", ErrInvalidCredentials)
	}
	return nil
}

// ValidatePassword 檢查密碼：8–128 字元且不含控制字元。
// 與 Web 修改密碼端點共用同一條政策，避免兩處規則漂移。
func ValidatePassword(v string) error {
	runes := []rune(v)
	if len(runes) < 8 || len(runes) > 128 {
		return fmt.Errorf("%w：密碼長度必須為 8–128 個字元", ErrInvalidCredentials)
	}
	if strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("%w：密碼不可包含控制字元", ErrInvalidCredentials)
	}
	return nil
}

// hashPassword 產生 `pbkdf2-sha256$<iter>$<salt-b64>$<key-b64>` 形式的雜湊。
func hashPassword(password string) (string, error) {
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("adminauth: 生成鹽失敗: %w", err)
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, hashIterations, keyBytes)
	if err != nil {
		return "", fmt.Errorf("adminauth: 派生金鑰失敗: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", hashScheme, hashIterations,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(key)), nil
}

// verifyHash 以雜湊中記錄的參數重新派生並以常數時間比對。
func verifyHash(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(want) < 16 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// readSetting 讀取 settings 表中的 JSON 字串值；不存在或格式不符回空字串。
func readSetting(ctx context.Context, db *database.DB, key string) string {
	if db == nil {
		return ""
	}
	var raw string
	if err := db.QueryRowContext(ctx,
		"SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
		return ""
	}
	var v string
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		return v
	}
	return strings.Trim(raw, `"`)
}

// Initialized 回報管理員憑證是否已設定（雜湊存在且格式可辨識）。
func Initialized(ctx context.Context, db *database.DB) bool {
	h := strings.TrimSpace(readSetting(ctx, db, SettingHash))
	if h == "" {
		return false
	}
	return strings.HasPrefix(h, hashScheme+"$")
}

// Username 回傳已設定的使用者名稱；尚未初始化時回空字串。
func Username(ctx context.Context, db *database.DB) string {
	return strings.TrimSpace(readSetting(ctx, db, SettingUsername))
}

// Verify 以常數時間比對密碼雜湊；未初始化一律回 false。
func Verify(ctx context.Context, db *database.DB, password string) bool {
	h := strings.TrimSpace(readSetting(ctx, db, SettingHash))
	if h == "" {
		return false
	}
	return verifyHash(h, password)
}

// Initialize 於尚未初始化時設定管理員憑證；已初始化回 ErrAlreadyInitialized。
// 檢查與寫入在同一事務，避免 OOBE 端點的並發請求互相覆寫。
func Initialize(ctx context.Context, db *database.DB, username, password string) error {
	return setCredentials(ctx, db, username, password, true)
}

// SetCredentials 設定或覆寫管理員使用者名稱與密碼（同一事務）。
// 覆寫時不需要舊密碼——這是 CLI「忘記密碼」救援路徑的基礎；
// Web 修改密碼端點會在呼叫前自行驗證舊密碼。
func SetCredentials(ctx context.Context, db *database.DB, username, password string) error {
	return setCredentials(ctx, db, username, password, false)
}

func setCredentials(ctx context.Context, db *database.DB, username, password string, requireEmpty bool) error {
	username = strings.TrimSpace(username)
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if err := ValidatePassword(password); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	userJSON, err := json.Marshal(username)
	if err != nil {
		return err
	}
	hashJSON, err := json.Marshal(hash)
	if err != nil {
		return err
	}
	now := nowMillis()
	return db.WithTx(func(tx *sql.Tx) error {
		if requireEmpty {
			var existing string
			err := tx.QueryRowContext(ctx,
				"SELECT value FROM settings WHERE key = ?", SettingHash).Scan(&existing)
			if err == nil && strings.TrimSpace(existing) != "" {
				return ErrAlreadyInitialized
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for _, kv := range [][2]string{
			{SettingUsername, string(userJSON)},
			{SettingHash, string(hashJSON)},
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				kv[0], kv[1], now); err != nil {
				return fmt.Errorf("adminauth: 寫入管理員憑證失敗: %w", err)
			}
		}
		// 舊版 AES 可逆密碼已不再使用：一併清除，避免殘留可解密資料。
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM settings WHERE key = ?`, settingLegacyEnc); err != nil {
			return err
		}
		return nil
	})
}

// SetPassword 只更新密碼、保留現有使用者名稱。
func SetPassword(ctx context.Context, db *database.DB, password string) error {
	username := Username(ctx, db)
	if username == "" {
		return ErrNotInitialized
	}
	return SetCredentials(ctx, db, username, password)
}

// SetUsername 只更新使用者名稱、保留現有密碼雜湊。
func SetUsername(ctx context.Context, db *database.DB, username string) error {
	username = strings.TrimSpace(username)
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if !Initialized(ctx, db) {
		return ErrNotInitialized
	}
	userJSON, err := json.Marshal(username)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		SettingUsername, string(userJSON), nowMillis())
	if err != nil {
		return fmt.Errorf("adminauth: 寫入使用者名稱失敗: %w", err)
	}
	return nil
}

// EnsureRescuePassword 確保本地管理員憑證等於宣告的救援密碼（config / env）。
// 未初始化時直接初始化；已初始化且使用者名稱與密碼皆相符時不動作（避免每次
// 啟動重算雜湊），否則覆寫——語義與 admin reset-password 相同，不需要舊密碼。
// 呼叫端負責只在救援密碼非空時呼叫。
func EnsureRescuePassword(ctx context.Context, db *database.DB, username, password string) error {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if err := ValidatePassword(password); err != nil {
		return err
	}
	if Initialized(ctx, db) && Username(ctx, db) == username && Verify(ctx, db, password) {
		return nil
	}
	return SetCredentials(ctx, db, username, password)
}

// nowMillis 回傳 UTC 毫秒時間戳，與 settings 表的 updated_at 慣例一致。
func nowMillis() int64 { return time.Now().UnixMilli() }
