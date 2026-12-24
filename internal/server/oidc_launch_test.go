package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// sanitizeNext：只允許單一 '/' 開頭的同源路徑，拒絕外部 URL、//、反斜線、
// 控制字元、編碼繞過與 OIDC 自身路由。
func TestSanitizeNext(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "/"},
		{"/", "/"},
		{"/tasks", "/tasks"},
		{"/tasks?page=2", "/tasks?page=2"},
		{"/settings/security", "/settings/security"},
		{"https://evil.com", "/"},
		{"http://evil.com/tasks", "/"},
		{"//evil.com", "/"},
		{"///evil.com", "/"},
		{`/\evil.com`, "/"},
		{`/foo\bar`, "/"},
		{`/%5cevil.com`, "/"},
		{`/%2f%2fevil.com`, "/"},
		{"/tasks\r\nSet-Cookie:x=1", "/"},
		{"/tasks\x00abc", "/"},
		{"/tasks%0d%0aLocation:https://evil.com", "/"},
		{"/tasks\tfoo", "/"},
		{"javascript:alert(1)", "/"},
		{"/api/auth/oidc/start", "/"},
		{"/api/auth/oidc/start?next=/tasks", "/"},
		{"/api/auth/oidc/start/", "/"},
		{"/api/auth/oidc/callback", "/"},
		{"/api/auth/oidc/callback?code=x&state=y", "/"},
		{"/%61pi/auth/oidc/start", "/"},
		{"/%61pi/auth/oidc/callback", "/"},
	}
	for _, tc := range cases {
		if got := sanitizeNext(tc.in); got != tc.want {
			t.Errorf("sanitizeNext(%q) = %q，預期 %q", tc.in, got, tc.want)
		}
	}
}

// 方案 B：已有有效本地 session 時打 /api/auth/oidc/start?next=...，
// 仍 302 導向 authentik（不含 prompt=none），並將安全 next 寫入 State.Next。
func TestOIDCStartWithExistingSessionStillRedirectsToIdP(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	token, _, err := srv.createSession("127.0.0.1", "oidc", "user-1", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", oidcStartPath+"?next="+url.QueryEscape("/tasks?tab=active"), nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.RemoteAddr = "127.0.0.1:23456"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("已有 session 時仍應 302 至 IdP，得 %d（%s）", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	if !strings.HasPrefix(loc, idp.issuer+"/authorize") {
		t.Fatalf("應導向 IdP 授權端點，得 %q", loc)
	}
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Has("prompt") {
		t.Fatalf("不得加入 prompt 參數（含 prompt=none），得 %q", loc)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatalf("授權網址缺少 state：%q", loc)
	}
	st, ok := srv.stateStore().Take(state)
	if !ok {
		t.Fatal("state 應存在於 StateStore")
	}
	if st.Next != "/tasks?tab=active" {
		t.Fatalf("State.Next 應為 /tasks?tab=active，得 %q", st.Next)
	}

	// 惡意 next 寫入 State.Next 時也應已被正規化為 '/'
	reqBad := httptest.NewRequest("GET", oidcStartPath+"?next=https://evil.com", nil)
	reqBad.RemoteAddr = "127.0.0.1:23457"
	wBad := httptest.NewRecorder()
	h.ServeHTTP(wBad, reqBad)
	uBad, _ := url.Parse(wBad.Header().Get("Location"))
	stBad, ok := srv.stateStore().Take(uBad.Query().Get("state"))
	if !ok || stBad.Next != "/" {
		t.Fatalf("惡意 next 應存為 '/'，得 %+v ok=%v", stBad, ok)
	}
}

// callback 成功後：舊 session 立即失效、簽發全新的 session ID，
// 新 session 對應本次 id_token 的帳號（模擬切換帳號後綁定新 sub），並導向 next。
func TestOIDCCallbackRevokesOldSessionAndBindsNewIdentity(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	// 先用 user-1 建立一個既有本地 session
	oldToken, _, err := srv.createSession("127.0.0.1", "oidc", "user-1", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// 本次以新的 sub / 信箱登入（先清除 owner_sub 模擬切換所有者帳號）
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, settingOwnerSub); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Auth.OwnerEmail = "newowner@example.com"
	idp.setClaims(map[string]any{
		"sub": "user-2", "email": "newowner@example.com", "email_verified": true,
	}, nil)

	// 從 start 帶 next=/tasks 開始（模擬帶著舊 session cookie 點擊 IdP 卡片）
	startReq := httptest.NewRequest("GET", oidcStartPath+"?next="+url.QueryEscape("/tasks"), nil)
	startReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: oldToken})
	startReq.RemoteAddr = "127.0.0.1:12345"
	startW := httptest.NewRecorder()
	h.ServeHTTP(startW, startReq)
	loc, err := url.Parse(startW.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	idp.setNonce(loc.Query().Get("nonce"))

	cbReq := httptest.NewRequest("GET",
		"/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=valid-code", nil)
	cbReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: oldToken})
	cbReq.RemoteAddr = "127.0.0.1:12345"
	cbW := httptest.NewRecorder()
	h.ServeHTTP(cbW, cbReq)

	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/tasks" {
		t.Fatalf("callback 應 302 至 next=/tasks，得 %d Location=%q body=%s",
			cbW.Code, cbW.Header().Get("Location"), cbW.Body.String())
	}
	newToken := sessionCookieFrom(sessionCookies(cbW))
	if newToken == "" || newToken == oldToken {
		t.Fatalf("應簽發全新的 session token（舊值不得重用）")
	}

	// 舊 session 已撤銷
	infoOld := httptest.NewRequest("GET", "/api/auth/session", nil)
	infoOld.AddCookie(&http.Cookie{Name: sessionCookie, Value: oldToken})
	infoOldW := httptest.NewRecorder()
	h.ServeHTTP(infoOldW, infoOld)
	if infoOldW.Code != http.StatusUnauthorized {
		t.Fatalf("舊 session 應已撤銷（401），得 %d", infoOldW.Code)
	}

	// 新 session 綁定新帳號（user-2 / newowner@example.com）
	var authMethod, subject, email string
	if err := db.QueryRow(`SELECT auth_method, subject, email FROM sessions WHERE token_hash = ?`,
		hashToken(newToken)).Scan(&authMethod, &subject, &email); err != nil {
		t.Fatal(err)
	}
	if authMethod != "oidc" || subject != "user-2" || email != "newowner@example.com" {
		t.Fatalf("新 session 應對應新帳號，得 method=%s subject=%s email=%s", authMethod, subject, email)
	}

	// State 單次消費後立即清除（不殘留 Next）
	if _, ok := srv.stateStore().Take(state); ok {
		t.Fatal("state 應為單次使用，不可再次取出")
	}
}

// callback 帶 ?error=access_denied 或無效 state：停在 /?login_error=...，不導回 /start。
func TestOIDCCallbackErrorAndInvalidStateDoNotLoop(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	cases := []struct{ name, path, wantErr string }{
		{"access_denied", "/api/auth/oidc/callback?error=access_denied&error_description=cancelled", "oidc_failed"},
		{"login_required", "/api/auth/oidc/callback?error=login_required", "oidc_failed"},
		{"invalid_state", "/api/auth/oidc/callback?state=bogus-state&code=abc", "oidc_failed"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.RemoteAddr = "198.51.100.88:12345"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusFound {
			t.Errorf("%s: 應回 302，得 %d", tc.name, w.Code)
			continue
		}
		loc := w.Header().Get("Location")
		if loc != "/?login_error="+tc.wantErr {
			t.Errorf("%s: 應停在登入頁，得 Location=%q", tc.name, loc)
		}
		if strings.Contains(loc, oidcStartPath) {
			t.Errorf("%s: 不得導回 /start 造成迴圈，得 %q", tc.name, loc)
		}
	}
}
