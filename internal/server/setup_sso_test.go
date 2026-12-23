package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/adminauth"
	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// resetSetupLimiter 清空 OOBE 限流狀態，避免測試之間互相影響額度。
func resetSetupLimiter() {
	setupLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}
}

// oidcReqForIdP 產生指向測試 IdP 的 OOBE OIDC 設定請求。
func oidcReqForIdP(idp *testIdP, localLogin bool) oidcSettingsRequest {
	return oidcSettingsRequest{
		Enabled:           true,
		Issuer:            idp.issuer,
		ClientID:          idp.clientID,
		ClientSecret:      idp.clientSecret,
		RedirectURL:       "https://tg.example.com/api/auth/oidc/callback",
		Scopes:            []string{"openid", "profile", "email"},
		UsernameClaim:     "preferred_username",
		LocalLoginEnabled: localLogin,
	}
}

// postSetupWithOIDC 送出帶可選 OIDC 設定的 OOBE 初始化請求。
func postSetupWithOIDC(t *testing.T, h http.Handler, username, pw string, oidcReq *oidcSettingsRequest) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"username": username, "password": pw}
	if oidcReq != nil {
		body["oidc"] = oidcReq
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/setup", bytes.NewReader(raw))
	req.RemoteAddr = "203.0.113.30:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// OOBE 可一併設定 SSO：測試連線通過後寫入設定，完成後 OOBE 端點全部永久 404，
// 且 SSO 立即生效（start 可重定向至 IdP）。
func TestSetupWithOIDCSettings(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	req := oidcReqForIdP(idp, true)
	rec := postSetupWithOIDC(t, h, "ops-admin", "first-setup-password-1", &req)
	if rec.Code != http.StatusOK {
		t.Fatalf("OOBE 帶 SSO 設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	if !adminauth.Initialized(context.Background(), db) {
		t.Fatal("本地管理員憑證應已初始化")
	}
	cfg := srv.oidcConfig(context.Background())
	if !cfg.Enabled || cfg.Issuer != idp.issuer || cfg.ClientSecret != idp.clientSecret {
		t.Fatalf("OIDC 設定應已寫入，得 %+v", cfg)
	}
	if !srv.localLoginEnabled(context.Background()) {
		t.Fatal("local_login_enabled=true 應保留本地登入")
	}

	// SSO 立即生效：start 應 302 至 IdP
	startReq := httptest.NewRequest("GET", "/api/auth/oidc/start", nil)
	startW := httptest.NewRecorder()
	h.ServeHTTP(startW, startReq)
	if startW.Code != http.StatusFound {
		t.Fatalf("start 應 302，得 %d（%s）", startW.Code, startW.Body.String())
	}

	// OOBE 完成後端點永久廢棄
	for _, probe := range []struct{ method, path string }{
		{"GET", "/api/setup/status"},
		{"POST", "/api/setup"},
		{"POST", "/api/setup/oidc/test"},
	} {
		pr := httptest.NewRequest(probe.method, probe.path, bytes.NewReader([]byte(`{}`)))
		pw := httptest.NewRecorder()
		h.ServeHTTP(pw, pr)
		if pw.Code != http.StatusNotFound {
			t.Fatalf("OOBE 完成後 %s %s 應回 404，得 %d", probe.method, probe.path, pw.Code)
		}
	}
}

// OOBE 的 SSO 連線測試失敗時不得完成初始化（避免寫入不可用設定後鎖死）。
func TestSetupOIDCTestFailureAborts(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	req := oidcReqForIdP(idp, true)
	req.ClientSecret = "wrong-secret"
	rec := postSetupWithOIDC(t, h, "ops-admin", "first-setup-password-1", &req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("SSO 測試失敗應回 400，得 %d（%s）", rec.Code, rec.Body.String())
	}
	if adminauth.Initialized(context.Background(), db) {
		t.Fatal("SSO 測試失敗不得初始化本地憑證")
	}
	// OOBE 仍開放
	stReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	stW := httptest.NewRecorder()
	h.ServeHTTP(stW, stReq)
	if stW.Code != http.StatusOK {
		t.Fatalf("失敗後 OOBE 應仍開放，得 %d", stW.Code)
	}
}

// OOBE 期間的測試端點：未初始化時可用，完成後 404。
func TestSetupOIDCTestEndpoint(t *testing.T) {
	resetSetupLimiter()
	srv, _ := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	reqBody, _ := json.Marshal(oidcReqForIdP(idp, false))
	req := httptest.NewRequest("POST", "/api/setup/oidc/test", bytes.NewReader(reqBody))
	req.RemoteAddr = "203.0.113.31:5555"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("未初始化時測試端點應可用，得 %d（%s）", w.Code, w.Body.String())
	}
	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["ok"] != true {
		t.Fatalf("應回報 ok=true：%s", w.Body.String())
	}

	// 完成初始化（不帶 OIDC）後端點廢棄
	rec := postSetupWithOIDC(t, h, "admin", "first-setup-password-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	req2 := httptest.NewRequest("POST", "/api/setup/oidc/test", bytes.NewReader(reqBody))
	req2.RemoteAddr = "203.0.113.32:5555"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("初始化後測試端點應回 404，得 %d", w2.Code)
	}
}

// OOBE 完成旗標保證端點永久廢棄：即使本地憑證雜湊被移除也不重新開放。
func TestSetupPermanentlyClosedAfterCompletion(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	h := srv.Handler()

	rec := postSetupWithOIDC(t, h, "admin", "first-setup-password-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, adminauth.SettingHash); err != nil {
		t.Fatal(err)
	}
	stReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	stW := httptest.NewRecorder()
	h.ServeHTTP(stW, stReq)
	if stW.Code != http.StatusNotFound {
		t.Fatalf("完成旗標存在時 setup/status 應永遠 404，得 %d", stW.Code)
	}
	rec2 := postSetupWithOIDC(t, h, "attacker", "takeover-password-1", nil)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("完成旗標存在時 setup 應永遠 404，得 %d", rec2.Code)
	}
}

// 救援密碼（config / env）於啟動時同步：未初始化時直接初始化，
// 已初始化但密碼不同時覆寫（宣告式救援入口）。
func TestRescuePasswordAppliedOnStartup(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Auth.Username = "admin"
	cfg.Auth.RescuePassword = "rescue-password-1"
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
	if _, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, [crypt.KeySize]byte{}); err != nil {
		t.Fatal(err)
	}
	if !adminauth.Initialized(context.Background(), db) {
		t.Fatal("設定救援密碼後應自動初始化本地憑證")
	}
	if !adminauth.Verify(context.Background(), db, "rescue-password-1") {
		t.Fatal("本地密碼應等於救援密碼")
	}

	// 使用者從 Web 改密碼後，重啟（再次 New）應還原為救援密碼
	if err := adminauth.SetPassword(context.Background(), db, "web-changed-password-1"); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, [crypt.KeySize]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if !adminauth.Verify(context.Background(), db, "rescue-password-1") {
		t.Fatal("重啟後本地密碼應回到救援密碼")
	}
	// 已初始化（且 OOBE 從未開放）→ setup/status 404
	stReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	stW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(stW, stReq)
	if stW.Code != http.StatusNotFound {
		t.Fatalf("已初始化時 setup/status 應回 404，得 %d", stW.Code)
	}
}
