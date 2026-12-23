package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/adminauth"
	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// loginAs 以指定使用者名稱與密碼登入，回傳回應與 Cookie。
func loginAs(t *testing.T, h http.Handler, username, pw string) (*httptest.ResponseRecorder, []*http.Cookie) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": pw})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.10:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w, w.Result().Cookies()
}

// changePassword 以既有會話與 CSRF token 呼叫改密碼端點。
func changePassword(t *testing.T, h http.Handler, cookies []*http.Cookie, current, next string) *httptest.ResponseRecorder {
	t.Helper()
	var csrf string
	for _, c := range cookies {
		if c.Name == csrfCookie {
			csrf = c.Value
		}
	}
	body, _ := json.Marshal(map[string]string{
		"current_password": current,
		"new_password":     next,
	})
	req := httptest.NewRequest("PUT", "/api/auth/password", bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.10:12345"
	req.Header.Set(csrfHeader, csrf)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// 改密碼前必須驗證當前密碼；錯誤時不得改動已存的雜湊。
func TestChangePasswordRequiresCurrentPassword(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "admin", "secret-password")

	var before string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, adminauth.SettingHash).Scan(&before); err != nil {
		t.Fatal(err)
	}

	w := changePassword(t, h, cookies, "wrong-current", "a-new-secret-1")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("當前密碼錯誤應回 401，得 %d（%s）", w.Code, w.Body.String())
	}
	var after string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, adminauth.SettingHash).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("驗證失敗不應改動密碼雜湊")
	}
	if w2, _ := loginAs(t, h, "admin", "secret-password"); w2.Code != http.StatusOK {
		t.Fatalf("原密碼應仍有效，得 %d", w2.Code)
	}
}

// 新密碼政策：長度與「不得與舊相同」。
func TestChangePasswordPolicy(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "admin", "secret-password")

	for _, tc := range []struct {
		name string
		pw   string
	}{
		{"too short", "short"},
		{"same as current", "secret-password"},
	} {
		if w := changePassword(t, h, cookies, "secret-password", tc.pw); w.Code != http.StatusBadRequest {
			t.Errorf("%s: 應回 400，得 %d（%s）", tc.name, w.Code, w.Body.String())
		}
	}
}

// 成功改密碼：舊密碼失效、新密碼可登入、落庫為 PBKDF2 雜湊且不含明文。
func TestChangePasswordUpdatesLogin(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "admin", "secret-password")

	newPw := "brand-new-secret-42"
	if w := changePassword(t, h, cookies, "secret-password", newPw); w.Code != http.StatusOK {
		t.Fatalf("改密碼應成功，得 %d（%s）", w.Code, w.Body.String())
	}

	if w, _ := loginAs(t, h, "admin", "secret-password"); w.Code != http.StatusUnauthorized {
		t.Errorf("舊密碼應失效，得 %d", w.Code)
	}
	if w, _ := loginAs(t, h, "admin", newPw); w.Code != http.StatusOK {
		t.Errorf("新密碼應可登入，得 %d（%s）", w.Code, w.Body.String())
	}

	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, adminauth.SettingHash).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, newPw) {
		t.Fatal("settings 不應包含明文密碼")
	}
	var hash string
	if err := json.Unmarshal([]byte(raw), &hash); err != nil {
		t.Fatalf("settings 值應為 JSON 字串，得 %q", raw)
	}
	if !strings.HasPrefix(hash, "pbkdf2-sha256$") {
		t.Fatalf("應存 PBKDF2 雜湊，得 %q", hash)
	}
	if !adminauth.Verify(context.Background(), db, newPw) {
		t.Fatal("新密碼應能通過雜湊驗證")
	}
}

// 改密碼後撤銷其他會話，但保留當前會話。
func TestChangePasswordRevokesOtherSessions(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()

	_, current := loginAs(t, h, "admin", "secret-password")

	body, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret-password"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "203.0.113.9:4444"
	wOther := httptest.NewRecorder()
	h.ServeHTTP(wOther, req)
	other := wOther.Result().Cookies()

	check := func(cks []*http.Cookie) int {
		r := httptest.NewRequest("GET", "/api/auth/session", nil)
		for _, c := range cks {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if code := check(current); code != http.StatusOK {
		t.Fatalf("當前會話應有效，得 %d", code)
	}
	if code := check(other); code != http.StatusOK {
		t.Fatalf("另一會話應有效，得 %d", code)
	}

	if w := changePassword(t, h, current, "secret-password", "another-secret-99"); w.Code != http.StatusOK {
		t.Fatalf("改密碼失敗: %d %s", w.Code, w.Body.String())
	}
	if code := check(current); code != http.StatusOK {
		t.Errorf("當前會話應保留，得 %d", code)
	}
	if code := check(other); code != http.StatusUnauthorized {
		t.Errorf("其他會話應被撤銷，得 %d", code)
	}
}

// 重啟語意：憑證存於 settings，新的 Server 實例仍以它為準。
func TestChangedPasswordSurvivesRestart(t *testing.T) {
	srv1, db, cfg := newTestServerWithAdmin(t, "admin", "startup-password")
	h1 := srv1.Handler()
	_, cookies := loginAs(t, h1, "admin", "startup-password")
	if w := changePassword(t, h1, cookies, "startup-password", "restarted-secret-7"); w.Code != http.StatusOK {
		t.Fatalf("改密碼失敗: %d %s", w.Code, w.Body.String())
	}

	srv2, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, [crypt.KeySize]byte{})
	if err != nil {
		t.Fatal(err)
	}
	h2 := srv2.Handler()
	if w, _ := loginAs(t, h2, "admin", "restarted-secret-7"); w.Code != http.StatusOK {
		t.Errorf("重啟後新密碼應仍有效，得 %d", w.Code)
	}
	if w, _ := loginAs(t, h2, "admin", "startup-password"); w.Code != http.StatusUnauthorized {
		t.Errorf("重啟後舊密碼應失效，得 %d", w.Code)
	}
}

// 未完成初始化時登入一律失敗；預置的舊版明文密碼檔完全不讀取。
func TestLoginRejectedBeforeInitialization(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "admin_password.txt"), []byte("legacy-pass\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	h := srv.Handler()

	if w, _ := loginAs(t, h, "admin", "legacy-pass"); w.Code != http.StatusUnauthorized {
		t.Fatalf("未初始化時舊檔密碼不應可用，得 %d", w.Code)
	}

	req := httptest.NewRequest("GET", "/api/setup/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var st struct {
		Initialized bool `json:"initialized"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status 回應格式錯誤: %v（%s）", err, rec.Body.String())
	}
	if st.Initialized {
		t.Fatal("預置舊檔後仍應視為未初始化")
	}
}
