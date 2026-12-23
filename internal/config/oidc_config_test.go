package config

import (
	"os"
	"path/filepath"
	"testing"
)

// OIDC 設定（含 client_secret）與救援密碼可完整由 config.yaml 提供。
func TestOIDCConfigFromYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yaml := `
storage:
  data_dir: ` + filepath.ToSlash(dir) + `
auth:
  username: ops
  rescue_password: rescue-password-1
  local_login_enabled: true
  oidc:
    enabled: true
    issuer: https://idp.example.com/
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
		t.Fatalf("Load 失敗: %v", err)
	}
	if cfg.Auth.RescuePassword != "rescue-password-1" {
		t.Errorf("rescue_password 應由 YAML 讀入，得 %q", cfg.Auth.RescuePassword)
	}
	if !cfg.Auth.LocalLoginEnabled {
		t.Error("local_login_enabled 應為 true")
	}
	o := cfg.Auth.OIDC
	if !o.Enabled || o.Issuer != "https://idp.example.com/" || o.ClientID != "omniarchive" ||
		o.ClientSecret != "yaml-secret" || o.UsernameClaim != "email" {
		t.Errorf("OIDC 設定不符: %+v", o)
	}
	if len(o.AllowedEmails) != 1 || o.AllowedEmails[0] != "owner@example.com" {
		t.Errorf("allowed_emails 應正規化為小寫，得 %v", o.AllowedEmails)
	}
}

// 環境變數覆蓋 config.yaml 的 client_secret、救援密碼與本地登入開關。
func TestOIDCEnvOverridesYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yaml := `
storage:
  data_dir: ` + filepath.ToSlash(dir) + `
auth:
  rescue_password: yaml-rescue-1
  local_login_enabled: false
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
	t.Setenv("OMNIARCHIVE_RESCUE_PASSWORD", "env-rescue-1")
	t.Setenv("OMNIARCHIVE_LOCAL_LOGIN_ENABLED", "true")
	cfg, err := Load(yamlPath, Overrides{})
	if err != nil {
		t.Fatalf("Load 失敗: %v", err)
	}
	if cfg.Auth.OIDC.ClientSecret != "env-secret" {
		t.Errorf("環境變數應覆蓋 client_secret，得 %q", cfg.Auth.OIDC.ClientSecret)
	}
	if cfg.Auth.RescuePassword != "env-rescue-1" {
		t.Errorf("環境變數應覆蓋 rescue_password，得 %q", cfg.Auth.RescuePassword)
	}
	if !cfg.Auth.LocalLoginEnabled {
		t.Error("環境變數應覆蓋 local_login_enabled")
	}
}
