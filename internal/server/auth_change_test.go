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

	"github.com/gakiyukr/tg-archive/internal/config"
	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/database"
)

// loginAs 以指定密碼登入，回傳回應與 session/CSRF Cookie。
func loginAs(t *testing.T, h http.Handler, pw string) (*httptest.ResponseRecorder, []*http.Cookie) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": pw})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.10:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w, w.Result().Cookies()
}

// changePassword 以既有會話與 CSRF token 呼叫改密碼端點。
func changePassword(t *testing.T, h http.Handler, cookies []*http.Cookie, current, next string) (*httptest.ResponseRecorder, []*http.Cookie) {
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
	return w, cookies
}

// 改密碼前必須驗證當前密碼；錯誤時不得寫入任何設定。
func TestChangePasswordRequiresCurrentPassword(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "secret-password")

	w, _ := changePassword(t, h, cookies, "wrong-current", "a-new-secret-1")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("當前密碼錯誤應回 401，得 %d（%s）", w.Code, w.Body.String())
	}
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingAdminPasswordEnc).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("驗證失敗不應寫入新密碼，得 %d 筆", cnt)
	}
	// 原本的密碼仍可登入
	if w2, _ := loginAs(t, h, "secret-password"); w2.Code != http.StatusOK {
		t.Fatalf("原密碼應仍有效，得 %d", w2.Code)
	}
}

// 新密碼政策：長度與「不得與舊相同」。
func TestChangePasswordPolicy(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "secret-password")

	cases := []struct {
		name string
		pw   string
	}{
		{"too short", "short"},
		{"same as current", "secret-password"},
	}
	for _, tc := range cases {
		w, _ := changePassword(t, h, cookies, "secret-password", tc.pw)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: 應回 400，得 %d（%s）", tc.name, w.Code, w.Body.String())
		}
	}
}

// 成功改密碼：舊密碼失效、新密碼可登入、密文落庫且不含明文。
func TestChangePasswordUpdatesLogin(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	h := srv.Handler()
	_, cookies := loginAs(t, h, "secret-password")

	newPw := "brand-new-secret-42"
	w, _ := changePassword(t, h, cookies, "secret-password", newPw)
	if w.Code != http.StatusOK {
		t.Fatalf("改密碼應成功，得 %d（%s）", w.Code, w.Body.String())
	}

	// 舊密碼失效
	if w2, _ := loginAs(t, h, "secret-password"); w2.Code != http.StatusUnauthorized {
		t.Errorf("舊密碼應失效，得 %d", w2.Code)
	}
	// 新密碼可登入
	if w3, _ := loginAs(t, h, newPw); w3.Code != http.StatusOK {
		t.Errorf("新密碼應可登入，得 %d（%s）", w3.Code, w3.Body.String())
	}
	// 落庫為密文，不含明文
	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingAdminPasswordEnc).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, newPw) {
		t.Fatal("settings 不應包含明文密碼")
	}
	var enc string
	if err := json.Unmarshal([]byte(raw), &enc); err != nil {
		t.Fatalf("settings 值應為 JSON 字串，得 %q", raw)
	}
	plain, err := crypt.DecryptBase64(srv.key, enc)
	if err != nil {
		t.Fatalf("密文應可解密，得 %v", err)
	}
	if string(plain) != newPw {
		t.Fatalf("解密結果不符：得 %q", string(plain))
	}
}

// 改密碼後撤銷其他會話，但保留當前會話。
func TestChangePasswordRevokesOtherSessions(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()

	// 當前會話
	_, current := loginAs(t, h, "secret-password")

	// 另一個來源的會話
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": "secret-password"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "203.0.113.9:4444"
	wOther := httptest.NewRecorder()
	h.ServeHTTP(wOther, req)
	other := wOther.Result().Cookies()

	// 兩者皆可用
	for name, cks := range map[string][]*http.Cookie{"current": current, "other": other} {
		r := httptest.NewRequest("GET", "/api/auth/session", nil)
		r.RemoteAddr = "198.51.100.10:12345"
		for _, c := range cks {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 會話應有效，得 %d", name, rec.Code)
		}
	}

	if w, _ := changePassword(t, h, current, "secret-password", "another-secret-99"); w.Code != http.StatusOK {
		t.Fatalf("改密碼失敗: %d %s", w.Code, w.Body.String())
	}

	check := func(name string, cks []*http.Cookie) int {
		r := httptest.NewRequest("GET", "/api/auth/session", nil)
		for _, c := range cks {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if code := check("current", current); code != http.StatusOK {
		t.Errorf("當前會話應保留，得 %d", code)
	}
	if code := check("other", other); code != http.StatusUnauthorized {
		t.Errorf("其他會話應被撤銷，得 %d", code)
	}
}

// 重啟語意：Web 改的密碼存在 settings，新的 Server 實例仍以它為準。
func TestChangedPasswordSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Auth.AdminPassword = "startup-password"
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
	var key [crypt.KeySize]byte
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv1, err := New(cfg, log, db, key)
	if err != nil {
		t.Fatal(err)
	}
	h1 := srv1.Handler()
	_, cookies := loginAs(t, h1, "startup-password")
	if w, _ := changePassword(t, h1, cookies, "startup-password", "restarted-secret-7"); w.Code != http.StatusOK {
		t.Fatalf("改密碼失敗: %d %s", w.Code, w.Body.String())
	}

	// 模擬重啟：以同一個 DB 與 cfg（其中仍是舊的啟動密碼）建立新 Server
	srv2, err := New(cfg, log, db, key)
	if err != nil {
		t.Fatal(err)
	}
	h2 := srv2.Handler()
	if w, _ := loginAs(t, h2, "restarted-secret-7"); w.Code != http.StatusOK {
		t.Errorf("重啟後新密碼應仍有效，得 %d", w.Code)
	}
	if w, _ := loginAs(t, h2, "startup-password"); w.Code != http.StatusUnauthorized {
		t.Errorf("重啟後舊密碼應失效，得 %d", w.Code)
	}
}

// settings 已有自訂密碼時，不應再生成明文密碼檔。
func TestEnsureAdminPasswordSkipsWhenCustomized(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Auth.AdminPassword = ""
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
	var key [crypt.KeySize]byte
	enc, err := crypt.EncryptBase64(key, []byte("custom-from-web"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(enc)
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)`,
		settingAdminPasswordEnc, string(raw), 1); err != nil {
		t.Fatal(err)
	}

	srv, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, adminPasswordFile)); !os.IsNotExist(statErr) {
		t.Errorf("已有自訂密碼時不應生成 %s，得 %v", adminPasswordFile, statErr)
	}
	if w, _ := loginAs(t, srv.Handler(), "custom-from-web"); w.Code != http.StatusOK {
		t.Errorf("自訂密碼應可登入，得 %d", w.Code)
	}
}
