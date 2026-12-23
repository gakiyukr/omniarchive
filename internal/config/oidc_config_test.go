package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// OIDC 設定、owner_email 與 require_email_verified 可完整由 config.yaml 提供；
// 舊版 username / rescue_password / local_login_enabled 鍵會被安全忽略而非報錯。
func TestOIDCConfigFromYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yaml := `
storage:
  data_dir: ` + filepath.ToSlash(dir) + `
auth:
  username: legacy-admin
  rescue_password: legacy-rescue-pass
  local_login_enabled: true
  owner_email: " Owner@Example.COM "
  require_email_verified: false
  oidc:
    enabled: true
    issuer: https://idp.example.com/.well-known/openid-configuration
    client_id: omniarchive
    client_secret: yaml-secret
    redirect_url: https://tg.example.com/api/auth/oidc/callback
    scopes: [openid, email]
    username_claim: email
    allowed_emails: [Owner@Example.com]
`
	if err := os.WriteFile(yamlPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(yamlPath, Overrides{})
	if err != nil {
		t.Fatalf("舊鍵應被忽略且 Load 成功: %v", err)
	}
	if cfg.Auth.OwnerEmail != "owner@example.com" {
		t.Errorf("owner_email 應正規化為小寫去空白，得 %q", cfg.Auth.OwnerEmail)
	}
	if cfg.Auth.RequireEmailVerified {
		t.Error("require_email_verified: false 應生效")
	}
	o := cfg.Auth.OIDC
	if !o.Enabled || o.Issuer != "https://idp.example.com" || o.ClientID != "omniarchive" ||
		o.ClientSecret != "yaml-secret" || o.UsernameClaim != "email" {
		t.Errorf("OIDC 設定不符: %+v", o)
	}
	if len(o.AllowedEmails) != 1 || o.AllowedEmails[0] != "owner@example.com" {
		t.Errorf("allowed_emails 應正規化為小寫，得 %v", o.AllowedEmails)
	}
}

// 環境變數覆蓋 config.yaml 的 client_secret、owner_email 與 require_email_verified；
// 舊的救援密碼／本地登入環境變數不再有作用。
func TestOIDCEnvOverridesYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yaml := `
storage:
  data_dir: ` + filepath.ToSlash(dir) + `
auth:
  owner_email: yaml@example.com
  require_email_verified: true
  oidc:
    enabled: true
    issuer: https://idp.example.com/
    client_id: omniarchive
    client_secret: yaml-secret
    redirect_url: https://tg.example.com/api/auth/oidc/callback
`
	if err := os.WriteFile(yamlPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMNIARCHIVE_OIDC_CLIENT_SECRET", "env-secret")
	t.Setenv("OMNIARCHIVE_OWNER_EMAIL", "EnvOwner@Example.COM")
	t.Setenv("OMNIARCHIVE_OIDC_REQUIRE_EMAIL_VERIFIED", "false")
	t.Setenv("OMNIARCHIVE_RESCUE_PASSWORD", "ignored-rescue")
	t.Setenv("OMNIARCHIVE_LOCAL_LOGIN_ENABLED", "true")
	cfg, err := Load(yamlPath, Overrides{})
	if err != nil {
		t.Fatalf("Load 失敗: %v", err)
	}
	if cfg.Auth.OIDC.ClientSecret != "env-secret" {
		t.Errorf("環境變數應覆蓋 client_secret，得 %q", cfg.Auth.OIDC.ClientSecret)
	}
	if cfg.Auth.OwnerEmail != "envowner@example.com" {
		t.Errorf("環境變數應覆蓋 owner_email，得 %q", cfg.Auth.OwnerEmail)
	}
	if cfg.Auth.RequireEmailVerified {
		t.Error("環境變數應覆蓋 require_email_verified 為 false")
	}
}

// 啟用 OIDC 但缺少或填錯 owner_email 時拒絕啟動（避免登入目標未定義）。
func TestOIDCEnabledRequiresOwnerEmail(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yaml := `
storage:
  data_dir: ` + filepath.ToSlash(dir) + `
auth:
  oidc:
    enabled: true
    issuer: https://idp.example.com/
    client_id: omniarchive
    redirect_url: https://tg.example.com/api/auth/oidc/callback
`
	if err := os.WriteFile(yamlPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(yamlPath, Overrides{}); err == nil {
		t.Fatal("啟用 OIDC 卻沒有 owner_email 時應回錯")
	} else if !strings.Contains(err.Error(), "owner_email") {
		t.Fatalf("錯誤訊息應指出 owner_email，得 %v", err)
	}
}
