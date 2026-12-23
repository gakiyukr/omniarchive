package oidc

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/gakiyukr/omniarchive/internal/crypt"
)

// settings 表鍵名：OIDC 設定、所有者身分與應急登入。Web 設定頁與 CLI 共用同一組鍵，
// 寫入只經專用端點（需先通過連線測試），不在通用 PUT /api/settings 白名單內。
const (
	SettingEnabled              = "auth.oidc.enabled"
	SettingIssuer               = "auth.oidc.issuer"
	SettingClientID             = "auth.oidc.client_id"
	SettingClientSecret         = "auth.oidc.client_secret_enc"
	SettingRedirectURL          = "auth.oidc.redirect_url"
	SettingScopes               = "auth.oidc.scopes"
	SettingUsernameClaim        = "auth.oidc.username_claim"
	SettingAllowedEmails        = "auth.oidc.allowed_emails"
	SettingRequireEmailVerified = "auth.oidc.require_email_verified"
	SettingOwnerEmail           = "auth.owner_email"
	SettingOwnerSub             = "auth.owner_sub"
	SettingEmergencyToken       = "auth.emergency_token"
)

// SettingReader 為讀取 settings 表的最小介面（*database.DB 滿足）。
type SettingReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// LoadSettingsConfig 以 settings 表（Web 保存，優先）覆蓋 base（config.yaml / env），
// 回傳正規化後的執行期設定。key 用於解密 client_secret_enc；解密失敗時沿用 base。
// 讀不到 settings 表（尚未遷移或無資料）時回傳 base 的正規化結果。
func LoadSettingsConfig(ctx context.Context, db SettingReader, key [crypt.KeySize]byte, base Config) Config {
	cfg := base
	if db == nil {
		_ = Normalize(&cfg)
		return cfg
	}
	read := func(k string) string {
		var raw string
		if err := db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", k).Scan(&raw); err != nil {
			return ""
		}
		var v string
		if err := json.Unmarshal([]byte(raw), &v); err == nil {
			return v
		}
		return strings.Trim(raw, `"`)
	}
	if v := read(SettingEnabled); v != "" {
		cfg.Enabled = strings.EqualFold(v, "true")
	}
	if v := read(SettingIssuer); v != "" {
		cfg.Issuer = v
	}
	if v := read(SettingClientID); v != "" {
		cfg.ClientID = v
	}
	if v := read(SettingRedirectURL); v != "" {
		cfg.RedirectURL = v
	}
	if v := read(SettingUsernameClaim); v != "" {
		cfg.UsernameClaim = v
	}
	if v := read(SettingRequireEmailVerified); v != "" {
		cfg.RequireEmailVerified = strings.EqualFold(v, "true")
	}
	if v := read(SettingOwnerEmail); v != "" {
		cfg.OwnerEmail = NormalizeEmail(v)
	}
	if list := parseStringList(read(SettingScopes)); len(list) > 0 {
		cfg.Scopes = list
	}
	if list := parseStringList(read(SettingAllowedEmails)); list != nil {
		cfg.AllowedEmails = list
	}
	if enc := read(SettingClientSecret); enc != "" {
		if plain, err := crypt.DecryptBase64(key, enc); err == nil {
			cfg.ClientSecret = string(plain)
		}
	}
	_ = Normalize(&cfg)
	return cfg
}

// parseStringList 解析以 JSON 字串陣列保存的設定值；未設定時回 nil。
// 同時容忍逗號分隔的舊格式。
func parseStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err == nil {
		return list
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
