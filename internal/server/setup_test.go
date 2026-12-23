package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// newUninitializedServer 建立尚未完成 OOBE 的測試 Server。
func newUninitializedServer(t *testing.T) (*Server, *database.DB) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(cfg.Paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, [crypt.KeySize]byte{})
	if err != nil {
		t.Fatal(err)
	}
	return srv, db
}

func setupStatus(t *testing.T, h http.Handler) bool {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/setup/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status 應回 200，得 %d", rec.Code)
	}
	var st struct {
		Initialized bool `json:"initialized"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status 回應格式錯誤: %v（%s）", err, rec.Body.String())
	}
	return st.Initialized
}

// 未完成設定時 status 回 initialized=false，且不再提供建議使用者名稱或本地登入資訊。
func TestSetupStatusBeforeInitialization(t *testing.T) {
	srv, _ := newUninitializedServer(t)
	req := httptest.NewRequest("GET", "/api/setup/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status 應回 200，得 %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["initialized"] != false {
		t.Fatalf("空資料庫應為未初始化，得 %s", rec.Body.String())
	}
	for _, removed := range []string{"suggested_username", "local_login_enabled"} {
		if _, exists := body[removed]; exists {
			t.Fatalf("OOBE 不再提供 %s：%s", removed, rec.Body.String())
		}
	}
}

// OOBE 驗證：必須有合法 owner_email、OIDC 必須啟用且連線測試通過；
// 任一失敗都不得留下部分設定或 OOBE 完成旗標。
func TestSetupValidation(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	valid := oidcReqForIdP(idp, "owner@example.com")
	badSecret := valid
	badSecret.ClientSecret = "wrong-secret"
	disabled := valid
	disabled.Enabled = false

	cases := []struct {
		name   string
		email  string
		oidc   *oidcSettingsRequest
		status int
	}{
		{"missing owner_email", "", &valid, http.StatusBadRequest},
		{"invalid owner_email", "not-an-email", &valid, http.StatusBadRequest},
		{"missing oidc", "owner@example.com", nil, http.StatusBadRequest},
		{"oidc disabled", "owner@example.com", &disabled, http.StatusBadRequest},
		{"oidc test failed", "owner@example.com", &badSecret, http.StatusBadRequest},
	}
	for _, tc := range cases {
		rec := postSetupWithOIDC(t, h, tc.email, tc.oidc)
		if rec.Code != tc.status {
			t.Errorf("%s: 應回 %d，得 %d（%s）", tc.name, tc.status, rec.Code, rec.Body.String())
		}
		if tc.name == "oidc test failed" && !strings.Contains(rec.Body.String(), "OIDC_TEST_FAILED") {
			t.Errorf("測試失敗應回 OIDC_TEST_FAILED：%s", rec.Body.String())
		}
	}

	// 失敗的嘗試不得寫入任何 OIDC 設定或 OOBE 完成旗標
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key IN (?, ?, ?)`,
		setupCompletedSetting, settingOIDCEnabled, settingOwnerEmail).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("驗證失敗不應寫入設定，實際寫入 %d 筆", n)
	}
	if setupStatus(t, h) {
		t.Fatal("失敗後仍應為未初始化")
	}
}

// 完成 OOBE 後：OOBE 端點全部 404、原設定不會被覆寫。
func TestSetupRejectedAfterCompletion(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	valid := oidcReqForIdP(idp, "owner@example.com")
	if rec := postSetupWithOIDC(t, h, "owner@example.com", &valid); rec.Code != http.StatusOK {
		t.Fatalf("首次設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	// 嘗試以不同 owner_email 再次設定 → 404
	other := oidcReqForIdP(idp, "attacker@example.com")
	rec := postSetupWithOIDC(t, h, "attacker@example.com", &other)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("完成後 setup 應回 404，得 %d（%s）", rec.Code, rec.Body.String())
	}
	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerEmail).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if decodeSettingValue(t, &raw) != "owner@example.com" {
		t.Fatalf("原 owner_email 不應被覆寫，得 %q", raw)
	}
}

// 舊版 settings 鍵（admin_password_hash 等）不影響純 SSO OOBE。
func TestSetupIgnoresLegacyPasswordSettings(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('auth.admin_password_hash', '"pbkdf2-sha256$legacy"', 0)`); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	valid := oidcReqForIdP(idp, "owner@example.com")
	if rec := postSetupWithOIDC(t, h, "owner@example.com", &valid); rec.Code != http.StatusOK {
		t.Fatalf("舊密碼鍵存在時仍應完成 SSO 設定，得 %d（%s）", rec.Code, rec.Body.String())
	}
}
