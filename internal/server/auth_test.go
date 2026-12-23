package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

// 直連（TLS=false）時 X-Forwarded-For 不可信：若照樣採信，攻擊者只要每次
// 換一個 IP 就能繞過限流，反覆嘗試登入端點。
func TestClientIPIgnoresForwardedHeaderWithoutTLS(t *testing.T) {
	s := &Server{cfg: config.Default()}
	r := httptest.NewRequest("POST", "/api/auth/emergency", nil)
	r.RemoteAddr = "192.168.1.10:54321"
	r.Header.Set("X-Forwarded-For", "10.0.0.99")

	if got := s.clientIP(r); got != "192.168.1.10" {
		t.Errorf("直連時應使用 RemoteAddr，得 %q（XFF 偽造成功 = 限流可繞過）", got)
	}
}

func TestClientIPTrustsForwardedHeaderBehindTLS(t *testing.T) {
	cfg := config.Default()
	cfg.Server.TLS = true
	s := &Server{cfg: cfg}

	r := httptest.NewRequest("POST", "/api/auth/emergency", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("X-Forwarded-For", "10.0.0.99, 203.0.113.1")

	if got := s.clientIP(r); got != "203.0.113.1" {
		t.Errorf("TLS 反代部署時應取 XFF 末段（反代附加的直連 IP），得 %q", got)
	}

	// 沒有 XFF 時仍退回 RemoteAddr
	r2 := httptest.NewRequest("POST", "/api/auth/emergency", nil)
	r2.RemoteAddr = "127.0.0.1:12345"
	if got := s.clientIP(r2); got != "127.0.0.1" {
		t.Errorf("無 XFF 時應使用 RemoteAddr，得 %q", got)
	}
}

// newTestServerForAuth 建立已遷移的測試 Server（未啟用 OIDC、資料庫乾淨）。
func newTestServerForAuth(t *testing.T) (*Server, *database.DB) {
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

// 本地密碼登入端點已移除：POST /api/auth/login 必須明確 404，
// PUT 改密碼端點亦同（不再提供任何網頁密碼入口）。
func TestLocalLoginEndpointsRemoved(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()

	req := httptest.NewRequest("POST", "/api/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"secret-password"}`))
	req.RemoteAddr = "198.51.100.10:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("POST /api/auth/login 應回 404，得 %d（%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "LOCAL_LOGIN_DISABLED") {
		t.Fatalf("回應應標示本地登入已停用，得 %s", w.Body.String())
	}

	req2 := httptest.NewRequest("PUT", "/api/auth/password",
		bytes.NewBufferString(`{"current_password":"x","new_password":"y"}`))
	req2.RemoteAddr = "198.51.100.10:12345"
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("PUT /api/auth/password 應回 404，得 %d（%s）", w2.Code, w2.Body.String())
	}
}

func TestSettingsPutWhitelistAndValidation(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	token, csrf, err := srv.createSession("127.0.0.1", "oidc", "sub-1", "owner@example.com")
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

// 清理工作階段會一併清掉過期的 auth_attempts 與撤銷/過期會話。
func TestCleanupExpiredSessionsPrunesAttempts(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	oldTS := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err := db.Exec(`INSERT INTO auth_attempts (ip, username, ok, attempted_at) VALUES ('198.51.100.99', 'admin', 0, ?)`, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions
		(token_hash, csrf_token, created_ip, created_at, last_seen_at, expires_at, auth_method)
		VALUES ('expired-hash', 'csrf', '127.0.0.1', ?, ?, ?, 'oidc')`,
		oldTS, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	srv.CleanupSessions(context.Background())

	var oldAttempts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_attempts WHERE ip = '198.51.100.99'`).Scan(&oldAttempts); err != nil {
		t.Fatal(err)
	}
	if oldAttempts != 0 {
		t.Errorf("CleanupSessions 應清理超過 24 小時的 auth_attempts，仍剩 %d 筆", oldAttempts)
	}
	var expired int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = 'expired-hash'`).Scan(&expired); err != nil {
		t.Fatal(err)
	}
	if expired != 0 {
		t.Errorf("CleanupSessions 應清理過期會話，仍剩 %d 筆", expired)
	}
}
