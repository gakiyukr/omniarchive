package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// presetEmergencyToken 依 CLI 的 JSON 格式寫入一次性應急 token。
func presetEmergencyToken(t *testing.T, srv *Server, raw string, expires time.Time) {
	t.Helper()
	rec := emergencyTokenRecord{
		SHA256:    emergencyTokenHash(raw),
		ExpiresAt: expires.UnixMilli(),
		CreatedAt: time.Now().UnixMilli(),
	}
	b, _ := json.Marshal(rec)
	if _, err := srv.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, settingEmergencyToken, string(b)); err != nil {
		t.Fatal(err)
	}
}

func postEmergency(h http.Handler, ip string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/auth/emergency", bytes.NewBufferString(body))
	req.RemoteAddr = ip + ":12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// 有效 token：建立短效期（2 小時）emergency 會話、不修改 owner_sub、
// 立即消費 token、回應禁止快取與 Referer 洩漏並寫入 warn 稽核事件。
func TestEmergencyLoginSuccess(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	srv.cfg.Auth.OwnerEmail = " Owner@Example.COM "
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)`,
		settingOwnerSub, mustJSONString("locked-sub-123456")); err != nil {
		t.Fatal(err)
	}
	raw := "valid-emergency-token-abc123"
	presetEmergencyToken(t, srv, raw, time.Now().Add(10*time.Minute))
	h := srv.Handler()

	before := time.Now().UnixMilli()
	w := postEmergency(h, "203.0.113.50", `{"token":"`+raw+`"}`)
	after := time.Now().UnixMilli()
	if w.Code != http.StatusOK {
		t.Fatalf("有效 token 應成功，得 %d（%s）", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control 應為 no-store，得 %q", cc)
	}
	if rp := w.Header().Get("Referrer-Policy"); rp != "no-referrer" {
		t.Fatalf("Referrer-Policy 應為 no-referrer，得 %q", rp)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ok"] != true || resp["csrf_cookie"] != csrfCookie {
		t.Fatalf("回應不符：%s", w.Body.String())
	}
	cookies := w.Result().Cookies()
	if sessionCookieFrom(cookies) == "" || csrfFrom(cookies) == "" {
		t.Fatal("應簽發會話與 CSRF Cookie")
	}

	var method, subject, email string
	var expiresAt int64
	if err := db.QueryRow(`SELECT auth_method, subject, email, expires_at FROM sessions`).
		Scan(&method, &subject, &email, &expiresAt); err != nil {
		t.Fatal(err)
	}
	if method != "emergency" || subject != "cli-emergency" || email != "owner@example.com" {
		t.Fatalf("應急會話欄位不符：method=%q subject=%q email=%q", method, subject, email)
	}
	wantMin := before + (2 * time.Hour).Milliseconds() - 5000
	wantMax := after + (2 * time.Hour).Milliseconds() + 5000
	if expiresAt < wantMin || expiresAt > wantMax {
		t.Fatalf("應急會話效期應約 2 小時，得 %d（預期 %d..%d）", expiresAt, wantMin, wantMax)
	}

	// owner_sub 不得被修改
	var subRaw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerSub).Scan(&subRaw); err != nil {
		t.Fatal(err)
	}
	if decodeSettingValue(t, &subRaw) != "locked-sub-123456" {
		t.Fatalf("owner_sub 不得被應急登入修改，得 %q", subRaw)
	}
	// token 已消費
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingEmergencyToken).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("驗證通過後應立即刪除 auth.emergency_token")
	}
	// warn 等級稽核事件
	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'auth_emergency_login' AND level = 'warn'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events == 0 {
		t.Fatal("應寫入 auth_emergency_login warn 事件")
	}

	// 會話資訊應回報 emergency
	infoReq := httptest.NewRequest("GET", "/api/auth/session", nil)
	infoReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionCookieFrom(cookies)})
	infoW := httptest.NewRecorder()
	h.ServeHTTP(infoW, infoReq)
	if infoW.Code != http.StatusOK {
		t.Fatalf("應急會話應有效，得 %d", infoW.Code)
	}
	var info map[string]any
	_ = json.Unmarshal(infoW.Body.Bytes(), &info)
	if info["auth_method"] != "emergency" {
		t.Fatalf("會話應回報 auth_method=emergency，得 %v", info["auth_method"])
	}
}

// 重複使用同一 token：第二次拒絕且不得建立新會話。
func TestEmergencyLoginReuseRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	raw := "reuse-token-xyz"
	presetEmergencyToken(t, srv, raw, time.Now().Add(time.Minute))
	h := srv.Handler()

	if w := postEmergency(h, "203.0.113.51", `{"token":"`+raw+`"}`); w.Code != http.StatusOK {
		t.Fatalf("首次使用應成功，得 %d", w.Code)
	}
	w := postEmergency(h, "203.0.113.51", `{"token":"`+raw+`"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("重複使用應回 401，得 %d", w.Code)
	}
	if n := countSessionsDB(t, srv); n != 1 {
		t.Fatalf("只應有一個會話，得 %d", n)
	}
}

// 錯誤 token：拒絕且不得消耗／刪除仍有效的 token。
func TestEmergencyLoginWrongTokenRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	raw := "right-token-123"
	presetEmergencyToken(t, srv, raw, time.Now().Add(time.Minute))
	h := srv.Handler()

	w := postEmergency(h, "203.0.113.52", `{"token":"wrong-token-xyz"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("錯誤 token 應回 401，得 %d", w.Code)
	}
	if n := countSessionsDB(t, srv); n != 0 {
		t.Fatalf("錯誤 token 不應建立會話，得 %d", n)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingEmergencyToken).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("錯誤嘗試不得消耗有效 token")
	}
}

// 過期 token：拒絕、清除鍵且不建立會話。
func TestEmergencyLoginExpiredRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	raw := "expired-token-789"
	presetEmergencyToken(t, srv, raw, time.Now().Add(-time.Second))
	h := srv.Handler()

	w := postEmergency(h, "203.0.113.53", `{"token":"`+raw+`"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("過期 token 應回 401，得 %d", w.Code)
	}
	if n := countSessionsDB(t, srv); n != 0 {
		t.Fatalf("過期 token 不應建立會話，得 %d", n)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingEmergencyToken).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("過期的 token 應一併刪除")
	}
}

// 缺少 token（空字串或無欄位）一律 401。
func TestEmergencyLoginMissingTokenRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	h := srv.Handler()
	if w := postEmergency(h, "203.0.113.54", `{"token":""}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("空 token 應回 401，得 %d", w.Code)
	}
	if w := postEmergency(h, "203.0.113.54", `{}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 token 應回 401，得 %d", w.Code)
	}
}

// 併發消費同一 token：只有一次成功。
func TestEmergencyLoginConcurrentConsumeOnce(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	raw := "concurrent-token-abc"
	presetEmergencyToken(t, srv, raw, time.Now().Add(time.Minute))
	h := srv.Handler()

	const workers = 8
	codes := make([]int, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			w := postEmergency(h, "203.0.113.60", `{"token":"`+raw+`"}`)
			codes[idx] = w.Code
		}(i)
	}
	wg.Wait()

	success, unauthorized := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusOK:
			success++
		case http.StatusUnauthorized:
			unauthorized++
		}
	}
	if success != 1 || unauthorized != workers-1 {
		t.Fatalf("併發消費應只有一次成功，得成功 %d 失敗 %d（%v）", success, unauthorized, codes)
	}
	if n := countSessionsDB(t, srv); n != 1 {
		t.Fatalf("只應建立一個會話，得 %d", n)
	}
}
