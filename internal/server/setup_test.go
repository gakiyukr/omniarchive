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

// newUninitializedServer 建立尚未設定管理員憑證的測試 Server。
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

func setupStatus(t *testing.T, h http.Handler) (bool, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/setup/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status 應回 200，得 %d", rec.Code)
	}
	var st struct {
		Initialized       bool   `json:"initialized"`
		SuggestedUsername string `json:"suggested_username"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status 回應格式錯誤: %v（%s）", err, rec.Body.String())
	}
	return st.Initialized, st.SuggestedUsername
}

func postSetup(t *testing.T, h http.Handler, username, pw string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": pw})
	req := httptest.NewRequest("POST", "/api/setup", bytes.NewReader(body))
	req.RemoteAddr = "203.0.113.20:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// 未初始化時 status 回 false 並提供建議使用者名稱。
func TestSetupStatusBeforeInitialization(t *testing.T) {
	srv, _ := newUninitializedServer(t)
	initialized, suggested := setupStatus(t, srv.Handler())
	if initialized {
		t.Fatal("空資料庫應為未初始化")
	}
	if suggested == "" {
		t.Fatal("應提供建議使用者名稱（預填表單）")
	}
}

// OOBE 成功：寫入雜湊、回傳會話 Cookie、之後 status 為 true 且可直接登入。
func TestSetupCreatesAdminAndSession(t *testing.T) {
	srv, db := newUninitializedServer(t)
	h := srv.Handler()

	rec := postSetup(t, h, "ops-admin", "first-setup-password-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化應成功，得 %d（%s）", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var hasSession, hasCSRF bool
	for _, c := range cookies {
		switch c.Name {
		case sessionCookie:
			hasSession = true
		case csrfCookie:
			hasCSRF = true
		}
	}
	if !hasSession || !hasCSRF {
		t.Fatalf("初始化成功應發放會話 Cookie，得 %d 個 Cookie", len(cookies))
	}

	if !adminauth.Initialized(context.Background(), db) {
		t.Fatal("初始化後應視為已初始化")
	}
	if got := adminauth.Username(context.Background(), db); got != "ops-admin" {
		t.Fatalf("使用者名稱應為 ops-admin，得 %q", got)
	}

	// 直接用新憑證登入
	if w, _ := loginAs(t, h, "ops-admin", "first-setup-password-1"); w.Code != http.StatusOK {
		t.Fatalf("初始化後應可登入，得 %d（%s）", w.Code, w.Body.String())
	}
	// OOBE 完成後端點永久廢棄：status 應回 404
	req := httptest.NewRequest("GET", "/api/setup/status", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("OOBE 完成後 setup/status 應回 404，得 %d", rec.Code)
	}
}

// 已初始化後再次 POST 應回 404（端點永久廢棄），不得覆寫憑證。
func TestSetupRejectedAfterInitialization(t *testing.T) {
	srv, _ := newInitializedServerForSetup(t)
	h := srv.Handler()

	if w, _ := loginAs(t, h, "admin", "secret-password"); w.Code != http.StatusOK {
		t.Fatalf("前置登入失敗: %d", w.Code)
	}

	rec := postSetup(t, h, "attacker", "takeover-password-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("已初始化後 setup 應回 404，得 %d（%s）", rec.Code, rec.Body.String())
	}
	// 原憑證不受影響
	if w, _ := loginAs(t, h, "admin", "secret-password"); w.Code != http.StatusOK {
		t.Errorf("原憑證應仍有效，得 %d", w.Code)
	}
	if w, _ := loginAs(t, h, "attacker", "takeover-password-1"); w.Code != http.StatusUnauthorized {
		t.Errorf("攻擊者憑證不應生效，得 %d", w.Code)
	}
}

// OOBE 政策：使用者名稱格式與密碼長度。
func TestSetupValidation(t *testing.T) {
	srv, _ := newUninitializedServer(t)
	h := srv.Handler()

	if rec := postSetup(t, h, "ab", "valid-password-1"); rec.Code != http.StatusBadRequest {
		t.Errorf("過短使用者名稱應回 400，得 %d", rec.Code)
	}
	if rec := postSetup(t, h, "admin", "short"); rec.Code != http.StatusBadRequest {
		t.Errorf("過短密碼應回 400，得 %d", rec.Code)
	}
	// 失敗的嘗試不得留下部分憑證
	if adminauth.Initialized(context.Background(), srv.db) {
		t.Fatal("驗證失敗不應建立憑證")
	}
}

// 已初始化的 Server 輔助：沿用既有測試 helper。
func newInitializedServerForSetup(t *testing.T) (*Server, *database.DB) {
	t.Helper()
	return newTestServerForAuth(t)
}
