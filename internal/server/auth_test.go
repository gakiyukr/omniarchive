package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gakiyukr/tg-archive/internal/config"
	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/database"
)

// 直連（TLS=false）時 X-Forwarded-For 不可信：若照樣採信，攻擊者只要每次
// 換一個 IP 就能繞過登入失敗鎖定，無限暴力破解管理員密碼。
func TestClientIPIgnoresForwardedHeaderWithoutTLS(t *testing.T) {
	s := &Server{cfg: config.Default()}
	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.RemoteAddr = "192.168.1.10:54321"
	r.Header.Set("X-Forwarded-For", "10.0.0.99")

	if got := s.clientIP(r); got != "192.168.1.10" {
		t.Errorf("直連時應使用 RemoteAddr，得 %q（XFF 偽造成功 = 鎖定可繞過）", got)
	}
}

func TestClientIPTrustsForwardedHeaderBehindTLS(t *testing.T) {
	cfg := config.Default()
	cfg.Server.TLS = true
	s := &Server{cfg: cfg}

	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("X-Forwarded-For", "10.0.0.99, 203.0.113.1")

	if got := s.clientIP(r); got != "203.0.113.1" {
		t.Errorf("TLS 反代部署時應取 XFF 末段（反代附加的直連 IP），得 %q", got)
	}

	// 沒有 XFF 時仍退回 RemoteAddr
	r2 := httptest.NewRequest("POST", "/api/auth/login", nil)
	r2.RemoteAddr = "127.0.0.1:12345"
	if got := s.clientIP(r2); got != "127.0.0.1" {
		t.Errorf("無 XFF 時應使用 RemoteAddr，得 %q", got)
	}
}

func newTestServerForAuth(t *testing.T) (*Server, *database.DB) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Auth.AdminPassword = "secret-password"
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
	srv, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), db, key)
	if err != nil {
		t.Fatal(err)
	}
	return srv, db
}

func TestLoginLockoutDoesNotExtendAndCleanupPrunesAttempts(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	h := srv.Handler()

	// 連續失敗 5 次觸發鎖定，再多送 2 次鎖定期間請求，紀錄數不應繼續增長
	for i := 0; i < 7; i++ {
		req := httptest.NewRequest("POST", "/api/auth/login",
			bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
		req.RemoteAddr = "198.51.100.10:12345"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次錯誤登入應回 401，得 %d", i+1, w.Code)
		}
	}

	var attempts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_attempts WHERE ip = '198.51.100.10'`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 5 {
		t.Errorf("鎖定後不應再寫入失敗紀錄，應為 5 筆，得 %d", attempts)
	}

	// 插入一筆 48 小時前的舊紀錄，CleanupSessions 應一併清理
	oldTS := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err := db.Exec(`INSERT INTO auth_attempts (ip, username, ok, attempted_at) VALUES ('198.51.100.99', 'admin', 0, ?)`, oldTS); err != nil {
		t.Fatal(err)
	}
	srv.CleanupSessions(context.Background())

	var oldCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_attempts WHERE ip = '198.51.100.99'`).Scan(&oldCount); err != nil {
		t.Fatal(err)
	}
	if oldCount != 0 {
		t.Errorf("CleanupSessions 應清理超過 24 小時的 auth_attempts，仍剩 %d 筆", oldCount)
	}
}

func TestEnsureAdminPasswordTrimsNewline(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "admin_password.txt")
	if err := os.WriteFile(pwFile, []byte("my-admin-pass\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	cfg.Auth.AdminPassword = ""
	s := &Server{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := s.ensureAdminPassword(); err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.AdminPassword != "my-admin-pass" {
		t.Errorf("應去除尾端換行，得 %q", cfg.Auth.AdminPassword)
	}
}

func TestSettingsPutWhitelistAndValidation(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	token, csrf, err := srv.createSession("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	sendPut := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/settings", bytes.NewBufferString(body))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		req.Header.Set(csrfHeader, csrf)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 拒絕未在白名單內的敏感鍵
	if w := sendPut(`{"telegram.api_hash_enc":"hacked"}`); w.Code != http.StatusBadRequest {
		t.Errorf("未授權設定鍵應回 400，得 %d (%s)", w.Code, w.Body.String())
	}
	// 拒絕越界值
	if w := sendPut(`{"upload.transfers":99}`); w.Code != http.StatusBadRequest {
		t.Errorf("超出範圍的 upload.transfers 應回 400，得 %d", w.Code)
	}
	// 拒絕無效 config_mode
	if w := sendPut(`{"upload.config_mode":"arbitrary"}`); w.Code != http.StatusBadRequest {
		t.Errorf("無效 upload.config_mode 應回 400，得 %d", w.Code)
	}
	// 合法鍵值應成功寫入
	if w := sendPut(`{"upload.transfers":6,"upload.bwlimit":"10M"}`); w.Code != http.StatusOK {
		t.Errorf("合法設定應回 200，得 %d (%s)", w.Code, w.Body.String())
	}
}
