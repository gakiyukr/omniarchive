package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// resetSetupLimiter 清空 OOBE 限流狀態，避免測試之間互相影響額度。
func resetSetupLimiter() {
	setupLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}
}

// oidcReqForIdP 產生指向測試 IdP 的 OOBE OIDC 設定請求。
func oidcReqForIdP(idp *testIdP, ownerEmail string) oidcSettingsRequest {
	require := true
	return oidcSettingsRequest{
		Enabled:              true,
		Issuer:               idp.issuer,
		ClientID:             idp.clientID,
		ClientSecret:         idp.clientSecret,
		RedirectURL:          "https://tg.example.com/api/auth/oidc/callback",
		Scopes:               []string{"openid", "profile", "email"},
		UsernameClaim:        "preferred_username",
		OwnerEmail:           ownerEmail,
		RequireEmailVerified: &require,
	}
}

// postSetupWithOIDC 送出 OOBE 初始化請求（純 SSO：owner_email + require + OIDC 設定）。
func postSetupWithOIDC(t *testing.T, h http.Handler, ownerEmail string, oidcReq *oidcSettingsRequest) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{
		"owner_email":            ownerEmail,
		"require_email_verified": true,
	}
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

// OOBE 完成純 SSO 設定：寫入 owner_email、OIDC 與完成旗標，不發放任何本地會話；
// 完成後 OOBE 端點全部永久 404，SSO 立即生效。
func TestSetupWithOIDCSettings(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	req := oidcReqForIdP(idp, " Owner@Example.COM ")
	rec := postSetupWithOIDC(t, h, " Owner@Example.COM ", &req)
	if rec.Code != http.StatusOK {
		t.Fatalf("OOBE 設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("純 SSO OOBE 不應發放任何本地會話 Cookie，得 %d 個", len(rec.Result().Cookies()))
	}
	cfg := srv.oidcConfig(context.Background())
	if !cfg.Enabled || cfg.Issuer != idp.issuer || cfg.ClientSecret != idp.clientSecret {
		t.Fatalf("OIDC 設定應已寫入，得 %+v", cfg)
	}
	if cfg.OwnerEmail != "owner@example.com" || !cfg.RequireEmailVerified {
		t.Fatalf("owner_email/require_email_verified 應已寫入，得 %+v", cfg)
	}
	var done string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, setupCompletedSetting).Scan(&done); err != nil {
		t.Fatalf("應寫入 OOBE 完成旗標: %v", err)
	}
	if decodeSettingValue(t, &done) != "true" {
		t.Fatalf("完成旗標應為 true，得 %q", done)
	}

	// SSO 立即生效：start 應 302 至 IdP
	resetOIDCPublicLimiter()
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

// OOBE 的 SSO 連線測試失敗時不得寫入任何設定或完成旗標（避免半套鎖死）。
func TestSetupOIDCTestFailureAborts(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	req := oidcReqForIdP(idp, "owner@example.com")
	req.ClientSecret = "wrong-secret"
	rec := postSetupWithOIDC(t, h, "owner@example.com", &req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("SSO 測試失敗應回 400，得 %d（%s）", rec.Code, rec.Body.String())
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key IN (?, ?, ?)`,
		setupCompletedSetting, settingOIDCEnabled, settingOwnerEmail).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("測試失敗不得寫入任何設定，實際 %d 筆", n)
	}
	// OOBE 仍開放
	stReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	stW := httptest.NewRecorder()
	h.ServeHTTP(stW, stReq)
	if stW.Code != http.StatusOK {
		t.Fatalf("失敗後 OOBE 應仍開放，得 %d", stW.Code)
	}
}

// OOBE 期間的測試端點：開放時可用（含 owner_email 驗證），完成後 404。
func TestSetupOIDCTestEndpoint(t *testing.T) {
	resetSetupLimiter()
	srv, _ := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	reqBody, _ := json.Marshal(oidcReqForIdP(idp, "owner@example.com"))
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

	// 完成 OOBE 後端點廢棄
	valid := oidcReqForIdP(idp, "owner@example.com")
	if rec := postSetupWithOIDC(t, h, "owner@example.com", &valid); rec.Code != http.StatusOK {
		t.Fatalf("設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	req2 := httptest.NewRequest("POST", "/api/setup/oidc/test", bytes.NewReader(reqBody))
	req2.RemoteAddr = "203.0.113.32:5555"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("完成後測試端點應回 404，得 %d", w2.Code)
	}
}

// OOBE 完成旗標保證端點永久廢棄：即使 OIDC 設定鍵被移除也不重新開放。
func TestSetupPermanentlyClosedAfterCompletion(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()

	valid := oidcReqForIdP(idp, "owner@example.com")
	if rec := postSetupWithOIDC(t, h, "owner@example.com", &valid); rec.Code != http.StatusOK {
		t.Fatalf("設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	if _, err := db.Exec(`DELETE FROM settings WHERE key IN (?, ?, ?)`,
		settingOIDCEnabled, settingOwnerEmail, settingOwnerSub); err != nil {
		t.Fatal(err)
	}
	stReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	stW := httptest.NewRecorder()
	h.ServeHTTP(stW, stReq)
	if stW.Code != http.StatusNotFound {
		t.Fatalf("完成旗標存在時 setup/status 應永遠 404，得 %d", stW.Code)
	}
	other := oidcReqForIdP(idp, "attacker@example.com")
	rec2 := postSetupWithOIDC(t, h, "attacker@example.com", &other)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("完成旗標存在時 setup 應永遠 404，得 %d", rec2.Code)
	}
}

// OOBE 寫入的所有設定鍵必須同時存在（避免半套設定）。
func TestSetupWritesAllKeysTogether(t *testing.T) {
	resetSetupLimiter()
	srv, db := newUninitializedServer(t)
	idp := newTestIdP(t)
	h := srv.Handler()
	valid := oidcReqForIdP(idp, "owner@example.com")
	if rec := postSetupWithOIDC(t, h, "owner@example.com", &valid); rec.Code != http.StatusOK {
		t.Fatalf("設定應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	for _, key := range []string{
		setupCompletedSetting, settingOIDCEnabled, settingOIDCIssuer, settingOIDCClientID,
		settingOIDCClientSecret, settingOIDCRedirectURL, settingOwnerEmail, settingOIDCRequireEmailVerified,
	} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, key).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 {
			t.Errorf("設定鍵 %s 應存在且唯一，得 %d", key, cnt)
		}
	}
	if cfg := srv.oidcConfig(context.Background()); !cfg.Enabled || cfg.OwnerEmail != "owner@example.com" {
		t.Fatalf("OIDC 設定讀回不符: %+v", cfg)
	}
}
