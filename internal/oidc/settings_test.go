package oidc

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// newSettingsTestDB 建立含 settings 表的臨時資料庫。
func newSettingsTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

// putSetting 以 settings 表慣例（JSON 編碼字串值）寫入一筆設定。
func putSetting(t *testing.T, db *database.DB, key, value string) {
	t.Helper()
	raw, _ := json.Marshal(value)
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, string(raw)); err != nil {
		t.Fatal(err)
	}
}

// settings 表為空時沿用 base（config.yaml / env）並完成正規化。
func TestLoadSettingsConfigFallsBackToBase(t *testing.T) {
	db := newSettingsTestDB(t)
	var key [crypt.KeySize]byte
	base := Config{
		Enabled:              true,
		Issuer:               "https://idp.example.com/",
		ClientID:             "omniarchive",
		ClientSecret:         "base-secret",
		RedirectURL:          "https://tg.example.com/api/auth/oidc/callback",
		AllowedEmails:        []string{"Owner@Example.com"},
		OwnerEmail:           "Owner@Example.com",
		RequireEmailVerified: true,
	}
	cfg := LoadSettingsConfig(context.Background(), db, key, base)
	if !cfg.Enabled || cfg.Issuer != base.Issuer || cfg.ClientSecret != "base-secret" {
		t.Fatalf("應沿用 base 設定，得 %+v", cfg)
	}
	if len(cfg.Scopes) == 0 || cfg.Scopes[0] != "openid" || cfg.UsernameClaim != "preferred_username" {
		t.Fatalf("應補齊預設值，得 %+v", cfg)
	}
	if len(cfg.AllowedEmails) != 1 || cfg.AllowedEmails[0] != "owner@example.com" {
		t.Fatalf("email 白名單應正規化為小寫，得 %v", cfg.AllowedEmails)
	}
	if cfg.OwnerEmail != "owner@example.com" || !cfg.RequireEmailVerified {
		t.Fatalf("owner_email 應正規化且 require_email_verified 預設 true，得 %+v", cfg)
	}
}

// Web 保存的 settings 覆蓋 base；secret 以 AES-GCM 密文存於 client_secret_enc。
func TestLoadSettingsConfigOverridesBase(t *testing.T) {
	db := newSettingsTestDB(t)
	var key [crypt.KeySize]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	enc, err := crypt.EncryptBase64(key, []byte("web-secret"))
	if err != nil {
		t.Fatal(err)
	}
	putSetting(t, db, SettingEnabled, "true")
	putSetting(t, db, SettingIssuer, "https://web-idp.example.com/")
	putSetting(t, db, SettingClientID, "web-client")
	putSetting(t, db, SettingClientSecret, enc)
	putSetting(t, db, SettingRedirectURL, "https://tg.example.com/cb")
	putSetting(t, db, SettingScopes, `["openid","email"]`)
	putSetting(t, db, SettingUsernameClaim, "email")
	putSetting(t, db, SettingAllowedEmails, `["a@example.com","b@example.com"]`)
	putSetting(t, db, SettingOwnerEmail, " WebOwner@Example.com ")
	putSetting(t, db, SettingRequireEmailVerified, "false")
	// 舊鍵（本地登入開關）與 owner_sub 不得影響 OIDC 設定
	putSetting(t, db, "auth.local_login_enabled", "true")
	putSetting(t, db, SettingOwnerSub, "user-sub-1234567890")

	base := Config{
		Enabled:      false,
		Issuer:       "https://base-idp.example.com/",
		ClientID:     "base-client",
		ClientSecret: "base-secret",
		RedirectURL:  "https://base.example.com/cb",
		OwnerEmail:   "baseowner@example.com",
	}
	cfg := LoadSettingsConfig(context.Background(), db, key, base)
	if !cfg.Enabled || cfg.Issuer != "https://web-idp.example.com/" ||
		cfg.ClientID != "web-client" || cfg.ClientSecret != "web-secret" ||
		cfg.RedirectURL != "https://tg.example.com/cb" ||
		cfg.UsernameClaim != "email" || len(cfg.Scopes) != 2 {
		t.Fatalf("settings 應覆蓋 base，得 %+v", cfg)
	}
	if len(cfg.AllowedEmails) != 2 || cfg.AllowedEmails[0] != "a@example.com" {
		t.Fatalf("白名單不符，得 %v", cfg.AllowedEmails)
	}
	if cfg.OwnerEmail != "webowner@example.com" || cfg.RequireEmailVerified {
		t.Fatalf("owner_email/require_email_verified 應由 settings 覆蓋，得 %+v", cfg)
	}
}

// 密文損壞時沿用 base secret，不得讓登入中斷。
func TestLoadSettingsConfigKeepsBaseSecretOnDecryptFailure(t *testing.T) {
	db := newSettingsTestDB(t)
	var key [crypt.KeySize]byte
	putSetting(t, db, SettingEnabled, "true")
	putSetting(t, db, SettingIssuer, "https://idp.example.com/")
	putSetting(t, db, SettingClientID, "client")
	putSetting(t, db, SettingRedirectURL, "https://tg.example.com/cb")
	putSetting(t, db, SettingClientSecret, "not-a-valid-ciphertext")

	cfg := LoadSettingsConfig(context.Background(), db, key, Config{ClientSecret: "base-secret", OwnerEmail: "owner@example.com"})
	if cfg.ClientSecret != "base-secret" {
		t.Fatalf("解密失敗時應沿用 base secret，得 %q", cfg.ClientSecret)
	}
	if !cfg.Enabled || cfg.Issuer != "https://idp.example.com/" {
		t.Fatalf("其餘設定仍應生效，得 %+v", cfg)
	}
}
