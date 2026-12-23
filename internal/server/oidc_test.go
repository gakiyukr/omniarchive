package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// testIdP 為 server 測試用的最小 OIDC Provider：
// discovery、JWKS、token（RS256 簽 ID Token）與 userinfo 端點。
type testIdP struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	kid    string
	issuer string

	mu             sync.Mutex
	clientID       string
	clientSecret   string
	nextNonce      string
	claims         map[string]any // 覆蓋 ID Token 預設 claims
	deleteClaims   []string       // 從 ID Token 刪除的 claim 鍵（模擬缺鍵）
	userinfo       map[string]any // nil = 預設 sub/email/email_verified
	userinfoStatus int
	userinfoCalls  int
}

func newTestIdP(t *testing.T) *testIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &testIdP{t: t, key: key, kid: "srv-test-key", clientID: "omniarchive", clientSecret: "test-secret"}
	p.srv = httptest.NewServer(http.HandlerFunc(p.handle))
	t.Cleanup(p.srv.Close)
	p.issuer = p.srv.URL
	return p
}

// setClaims 設定下一次 token/userinfo 回應的覆蓋內容。
func (p *testIdP) setClaims(claims map[string]any, deletes []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claims = claims
	p.deleteClaims = deletes
}

// setUserinfo 設定 UserInfo 回應；status 非 0 時以該 HTTP 狀態回應。
func (p *testIdP) setUserinfo(ui map[string]any, status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.userinfo = ui
	p.userinfoStatus = status
}

func (p *testIdP) userinfoCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.userinfoCalls
}

func (p *testIdP) setNonce(nonce string) {
	p.mu.Lock()
	p.nextNonce = nonce
	p.mu.Unlock()
}

func (p *testIdP) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.issuer,
			"authorization_endpoint":                p.issuer + "/authorize",
			"token_endpoint":                        p.issuer + "/token",
			"jwks_uri":                              p.issuer + "/jwks",
			"userinfo_endpoint":                     p.issuer + "/userinfo",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/jwks":
		pub := jose.JSONWebKey{Key: &p.key.PublicKey, KeyID: p.kid, Algorithm: "RS256", Use: "sig"}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jose.JSONWebKey{pub}})
	case "/userinfo":
		p.mu.Lock()
		p.userinfoCalls++
		ui := p.userinfo
		status := p.userinfoStatus
		p.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if r.Header.Get("Authorization") != "Bearer access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if ui == nil {
			ui = map[string]any{"sub": "user-1", "email": "owner@example.com", "email_verified": true}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ui)
	case "/token":
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		p.mu.Lock()
		wantID, wantSecret := p.clientID, p.clientSecret
		nonce := p.nextNonce
		extra := p.claims
		deletes := append([]string(nil), p.deleteClaims...)
		p.mu.Unlock()
		gotID, gotSecret := r.Form.Get("client_id"), r.Form.Get("client_secret")
		if basicID, basicSecret, ok := r.BasicAuth(); ok {
			gotID, gotSecret = basicID, basicSecret
		}
		if gotID != wantID || gotSecret != wantSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		if r.Form.Get("code") == "" || strings.HasPrefix(r.Form.Get("code"), "omniarchive-connection-test") {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		claims := map[string]any{
			"iss": p.issuer, "aud": wantID, "sub": "user-1",
			"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
			"nonce": nonce, "email": "owner@example.com", "email_verified": true,
			"preferred_username": "owner",
		}
		for k, v := range extra {
			claims[k] = v
		}
		for _, k := range deletes {
			delete(claims, k)
		}
		raw, err := p.sign(claims)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-token", "token_type": "Bearer", "id_token": raw,
		})
	default:
		http.NotFound(w, r)
	}
}

func (p *testIdP) sign(claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: p.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", p.kid),
	)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return jws.CompactSerialize()
}

// configureOIDC 直接設定測試 Server 的啟動配置（未寫入 settings）。
func configureOIDC(srv *Server, idp *testIdP, ownerEmail string) {
	srv.cfg.Auth.OIDC.Enabled = true
	srv.cfg.Auth.OIDC.Issuer = idp.issuer
	srv.cfg.Auth.OIDC.ClientID = idp.clientID
	srv.cfg.Auth.OIDC.ClientSecret = idp.clientSecret
	srv.cfg.Auth.OIDC.RedirectURL = "https://tg.example.com/api/auth/oidc/callback"
	srv.cfg.Auth.OIDC.Scopes = []string{"openid", "profile", "email"}
	srv.cfg.Auth.OwnerEmail = ownerEmail
	srv.cfg.Auth.RequireEmailVerified = true
}

// resetOIDCPublicLimiter 清空公開登入端點限流，避免測試間互相影響額度。
func resetOIDCPublicLimiter() {
	oidcPublicLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}
}

// beginOIDCFlow 發起授權並回傳 state（同時把 nonce 綁到 IdP）。
func beginOIDCFlow(t *testing.T, h http.Handler, idp *testIdP) (state string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/auth/oidc/start", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("start 應 302，得 %d：%s", w.Code, w.Body.String())
	}
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(loc.String(), idp.issuer+"/authorize") {
		t.Fatalf("應重定向到 IdP 授權端點，得 %s", loc)
	}
	q := loc.Query()
	state, nonce := q.Get("state"), q.Get("nonce")
	if state == "" || nonce == "" || q.Get("code_challenge") == "" ||
		q.Get("code_challenge_method") != "S256" {
		t.Fatalf("授權網址缺少 state/nonce/PKCE：%s", loc)
	}
	idp.setNonce(nonce)
	return state
}

// finishOIDCFlow 以 state 完成 callback 並回傳回應。
func finishOIDCFlow(h http.Handler, state string) *httptest.ResponseRecorder {
	cbReq := httptest.NewRequest("GET",
		"/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=valid-code", nil)
	cbReq.RemoteAddr = "127.0.0.1:12345"
	cbW := httptest.NewRecorder()
	h.ServeHTTP(cbW, cbReq)
	return cbW
}

func callbackErrorCode(w *httptest.ResponseRecorder) string {
	loc := w.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		return ""
	}
	return u.Query().Get("login_error")
}

func sessionCookies(w *httptest.ResponseRecorder) []*http.Cookie {
	return w.Result().Cookies()
}

func sessionCookieFrom(cookies []*http.Cookie) string {
	for _, c := range cookies {
		if c.Name == sessionCookie {
			return c.Value
		}
	}
	return ""
}

func csrfFrom(cookies []*http.Cookie) string {
	for _, c := range cookies {
		if c.Name == csrfCookie {
			return c.Value
		}
	}
	return ""
}

func countSessionsDB(t *testing.T, srv *Server) int {
	t.Helper()
	var n int
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func validOIDCPayload(idp *testIdP, ownerEmail string) map[string]any {
	return map[string]any{
		"enabled":                true,
		"issuer":                 idp.issuer,
		"client_id":              idp.clientID,
		"client_secret":          idp.clientSecret,
		"redirect_url":           "https://tg.example.com/api/auth/oidc/callback",
		"scopes":                 []string{"openid", "profile", "email"},
		"username_claim":         "preferred_username",
		"allowed_emails":         []string{},
		"owner_email":            ownerEmail,
		"require_email_verified": true,
	}
}

func putOIDCSettings(t *testing.T, srv *Server, token, csrf string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest("PUT", "/api/settings/oidc", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.Header.Set(csrfHeader, csrf)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// 未啟用 OIDC 時，start 端點回 404。
func TestOIDCStartDisabled404(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	req := httptest.NewRequest("GET", "/api/auth/oidc/start", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("未啟用 OIDC 時應回 404，得 %d", w.Code)
	}
}

// 完整 SSO 登入：start → 302 至 IdP → callback 建立 oidc 會話、正規化 email、
// 首次成功登入以 TOFU 鎖定 owner_sub。
func TestOIDCLoginFlowCreatesOIDCSession(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, " Owner@Example.COM ")
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/" {
		t.Fatalf("callback 應 302 回首頁，得 %d Location=%q body=%s",
			cbW.Code, cbW.Header().Get("Location"), cbW.Body.String())
	}
	cookies := sessionCookies(cbW)
	sessionVal := sessionCookieFrom(cookies)
	if sessionVal == "" {
		t.Fatal("callback 應設定會話 Cookie")
	}

	infoReq := httptest.NewRequest("GET", "/api/auth/session", nil)
	infoReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionVal})
	infoW := httptest.NewRecorder()
	h.ServeHTTP(infoW, infoReq)
	if infoW.Code != http.StatusOK {
		t.Fatalf("會話應有效，得 %d", infoW.Code)
	}
	var info map[string]any
	if err := json.Unmarshal(infoW.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info["auth_method"] != "oidc" || info["email"] != "owner@example.com" {
		t.Fatalf("會話身份不符: %+v", info)
	}

	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerSub).Scan(&raw); err != nil {
		t.Fatalf("首次登入應鎖定 owner_sub: %v", err)
	}
	if decodeSettingValue(t, &raw) != "user-1" {
		t.Fatalf("owner_sub 應為 IdP sub，得 %q", raw)
	}
}

// decodeSettingValue 解碼 JSON 字串 settings 值（測試輔助）。
func decodeSettingValue(t *testing.T, rawJSON *string) string {
	t.Helper()
	var v string
	if err := json.Unmarshal([]byte(*rawJSON), &v); err == nil {
		return v
	}
	return strings.Trim(*rawJSON, `"`)
}

// state 無效（不存在、已使用或偽造）時，callback 不得建立會話，
// 且只帶固定錯誤碼 oidc_failed（不洩露內部細節）。
func TestOIDCCallbackRejectsInvalidState(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")

	req := httptest.NewRequest("GET", "/api/auth/oidc/callback?state=bogus&code=x", nil)
	req.RemoteAddr = "203.0.113.5:12345"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("callback 失敗應 302 回登入頁，得 %d", w.Code)
	}
	if code := callbackErrorCode(w); code != "oidc_failed" {
		t.Fatalf("應只帶固定錯誤碼 oidc_failed，得 %q（Location=%q）", code, w.Header().Get("Location"))
	}
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("無效 state 不應建立會話，得 %d 筆", sessions)
	}
}

// 保存 OIDC 設定前必須先測試；測試失敗不寫入任何值。
func TestOIDCSettingsPutRequiresPassingTest(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	token, csrf, err := srv.createSession("127.0.0.1", "oidc", "sub-1", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}

	payload := validOIDCPayload(idp, "owner@example.com")
	payload["client_secret"] = "wrong-secret"
	w := putOIDCSettings(t, srv, token, csrf, payload)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("測試失敗時保存應回 400，得 %d：%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "OIDC_TEST_FAILED") {
		t.Fatalf("應回 OIDC_TEST_FAILED，得 %s", w.Body.String())
	}
	var n int
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = '` + settingOIDCEnabled + `'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("測試失敗時不得寫入任何 OIDC 設定")
	}

	payload = validOIDCPayload(idp, "Owner@Example.COM")
	payload["scopes"] = []string{"openid", "email"}
	w = putOIDCSettings(t, srv, token, csrf, payload)
	if w.Code != http.StatusOK {
		t.Fatalf("保存應成功，得 %d：%s", w.Code, w.Body.String())
	}
	cfg := srv.oidcConfig(context.Background())
	if !cfg.Enabled || cfg.Issuer != idp.issuer || cfg.ClientSecret != idp.clientSecret ||
		cfg.OwnerEmail != "owner@example.com" || !cfg.RequireEmailVerified {
		t.Fatalf("保存後設定不符: %+v", cfg)
	}
	if cfg.UsernameClaim != "preferred_username" || len(cfg.Scopes) != 2 {
		t.Fatalf("保存後正規化結果不符: %+v", cfg)
	}
	// secret 以加密形式落庫
	var enc string
	if err := srv.db.QueryRow(`SELECT value FROM settings WHERE key = '` + settingOIDCClientSecret + `'`).Scan(&enc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, idp.clientSecret) {
		t.Fatal("client secret 不得明文落庫")
	}
}

// status 端點公開回報登入方式（不再有 local_login_enabled）；
// OIDC 已啟用時 OOBE 視為已廢棄（404）。
func TestOIDCStatusEndpoints(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")

	req := httptest.NewRequest("GET", "/api/auth/oidc/status", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/auth/oidc/status 應回 200，得 %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["enabled"] != true || body["issuer"] != idp.issuer {
		t.Fatalf("status 回應不符：%s", w.Body.String())
	}
	if _, exists := body["local_login_enabled"]; exists {
		t.Fatalf("不應再暴露 local_login_enabled：%s", w.Body.String())
	}

	unsrv, _ := newUninitializedServer(t)
	configureOIDC(unsrv, idp, "owner@example.com")
	req2 := httptest.NewRequest("GET", "/api/setup/status", nil)
	w2 := httptest.NewRecorder()
	unsrv.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("OIDC 已啟用時 setup/status 應回 404，得 %d", w2.Code)
	}
}

// owner_email 不符（大小寫正規化後仍不同）時拒絕並回 owner_mismatch。
func TestOIDCCallbackRejectsOwnerEmailMismatch(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	idp.setClaims(map[string]any{"email": "someone-else@example.com"}, nil)
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if cbW.Code != http.StatusFound {
		t.Fatalf("應 302 回登入頁，得 %d", cbW.Code)
	}
	if code := callbackErrorCode(cbW); code != "owner_mismatch" {
		t.Fatalf("應回 owner_mismatch，得 %q（Location=%q）", code, cbW.Header().Get("Location"))
	}
	if n := countSessionsDB(t, srv); n != 0 {
		t.Fatalf("owner_email 不符不應建立會話，得 %d 筆", n)
	}
	_ = db
}

// email 大小寫／空白不同但正規化後相同時允許登入，sessions.email 存正規化值。
func TestOIDCLoginAcceptCaseInsensitiveEmail(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "OWNER@Example.COM")
	idp.setClaims(map[string]any{"email": "  Owner@Example.COM  "}, nil)
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/" {
		t.Fatalf("大小寫不同但正規化相同應成功，得 %d Location=%q", cbW.Code, cbW.Header().Get("Location"))
	}
	var email string
	if err := db.QueryRow(`SELECT email FROM sessions`).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if email != "owner@example.com" {
		t.Fatalf("sessions.email 應正規化為小寫，得 %q", email)
	}
}

// email_verified 為 false、字串 "true"、或補抓 UserInfo 後為 false/字串/missing 一律拒絕。
func TestEmailUnverifiedRejected(t *testing.T) {
	cases := []struct {
		name     string
		claims   map[string]any
		deletes  []string
		userinfo map[string]any
		uiStatus int
	}{
		{"id_token false", map[string]any{"email_verified": false}, nil, nil, 0},
		{"id_token string true", map[string]any{"email_verified": "true"}, nil, nil, 0},
		{"userinfo false", nil, []string{"email_verified"}, map[string]any{"sub": "user-1", "email": "owner@example.com", "email_verified": false}, 0},
		{"userinfo string true", nil, []string{"email_verified"}, map[string]any{"sub": "user-1", "email": "owner@example.com", "email_verified": "true"}, 0},
		{"userinfo missing key", nil, []string{"email_verified"}, map[string]any{"sub": "user-1", "email": "owner@example.com"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetOIDCPublicLimiter()
			srv, _ := newTestServerForAuth(t)
			idp := newTestIdP(t)
			configureOIDC(srv, idp, "owner@example.com")
			if tc.userinfo != nil || tc.uiStatus != 0 {
				idp.setUserinfo(tc.userinfo, tc.uiStatus)
			}
			idp.setClaims(tc.claims, tc.deletes)
			h := srv.Handler()

			state := beginOIDCFlow(t, h, idp)
			cbW := finishOIDCFlow(h, state)
			if code := callbackErrorCode(cbW); code != "email_unverified" {
				t.Fatalf("應回 email_unverified，得 %q（Location=%q body=%s）", code, cbW.Header().Get("Location"), cbW.Body.String())
			}
			if n := countSessionsDB(t, srv); n != 0 {
				t.Fatalf("未驗證信箱不應建立會話，得 %d 筆", n)
			}
		})
	}
}

// ID Token 缺 email/email_verified 時以 UserInfo 補抓並成功登入。
func TestUserinfoFetchSuppliesEmailAndVerification(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	idp.setClaims(nil, []string{"email", "email_verified"})
	idp.setUserinfo(map[string]any{
		"sub": "user-1", "email": " Owner@Example.COM ", "email_verified": true,
	}, 0)
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/" {
		t.Fatalf("UserInfo 補抓應成功登入，得 %d Location=%q body=%s",
			cbW.Code, cbW.Header().Get("Location"), cbW.Body.String())
	}
	if idp.userinfoCallCount() != 1 {
		t.Fatalf("應呼叫 UserInfo 一次，得 %d", idp.userinfoCallCount())
	}
}

// UserInfo 回傳的 sub 與 ID Token 不符時拒絕（sub_mismatch）。
func TestUserinfoSubMismatchRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	idp.setClaims(nil, []string{"email", "email_verified"})
	idp.setUserinfo(map[string]any{
		"sub": "different-user", "email": "owner@example.com", "email_verified": true,
	}, 0)
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if code := callbackErrorCode(cbW); code != "sub_mismatch" {
		t.Fatalf("應回 sub_mismatch，得 %q", code)
	}
	if n := countSessionsDB(t, srv); n != 0 {
		t.Fatalf("sub 不符不應建立會話，得 %d 筆", n)
	}
}

// require_email_verified=false 時缺 email_verified 不需補抓 UserInfo 也能登入。
func TestRequireEmailVerifiedFalseAllowsMissing(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	srv.cfg.Auth.RequireEmailVerified = false
	idp.setClaims(nil, []string{"email_verified"})
	h := srv.Handler()

	state := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state)
	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/" {
		t.Fatalf("關閉要求驗證時應可登入，得 %d Location=%q", cbW.Code, cbW.Header().Get("Location"))
	}
	if idp.userinfoCallCount() != 0 {
		t.Fatalf("不應呼叫 UserInfo，得 %d", idp.userinfoCallCount())
	}
}

// owner_sub 已鎖定後，sub 改變必須拒絕（sub_mismatch）且原鎖定保持不變。
func TestOwnerSubLockedAndMismatchRejected(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	// 首次登入鎖定 user-1
	state := beginOIDCFlow(t, h, idp)
	if cbW := finishOIDCFlow(h, state); cbW.Header().Get("Location") != "/" {
		t.Fatalf("首次登入應成功，得 %q", cbW.Header().Get("Location"))
	}
	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerSub).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if decodeSettingValue(t, &raw) != "user-1" {
		t.Fatalf("owner_sub 應鎖定 user-1，得 %q", raw)
	}

	// sub 改為 user-2 → 拒絕
	idp.setClaims(map[string]any{"sub": "user-2"}, nil)
	state2 := beginOIDCFlow(t, h, idp)
	cbW := finishOIDCFlow(h, state2)
	if code := callbackErrorCode(cbW); code != "sub_mismatch" {
		t.Fatalf("應回 sub_mismatch，得 %q", code)
	}
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerSub).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if decodeSettingValue(t, &raw) != "user-1" {
		t.Fatalf("失敗後 owner_sub 應維持 user-1，得 %q", raw)
	}
	if n := countSessionsDB(t, srv); n != 1 {
		t.Fatalf("只應有第一次成功登入的會話，得 %d", n)
	}
}

// 修改 owner_email（正規化後實質變更）會自動清空 owner_sub 並記錄 warn 事件；
// 僅大小寫／空白差異則保留鎖定。
func TestOwnerEmailChangeClearsOwnerSub(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	// 先登入一次鎖定 owner_sub
	state := beginOIDCFlow(t, h, idp)
	if cbW := finishOIDCFlow(h, state); cbW.Header().Get("Location") != "/" {
		t.Fatalf("前置登入失敗")
	}

	token, csrf, err := srv.createSession("127.0.0.1", "oidc", "user-1", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// 僅大小寫空白不同：不應清除
	payload := validOIDCPayload(idp, "  OWNER@Example.COM ")
	if w := putOIDCSettings(t, srv, token, csrf, payload); w.Code != http.StatusOK {
		t.Fatalf("保存應成功，得 %d：%s", w.Code, w.Body.String())
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingOwnerSub).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("僅大小寫變更不應清除 owner_sub")
	}

	// 實質變更：清除 owner_sub 並記錄 warn 事件
	payload = validOIDCPayload(idp, "new-owner@example.com")
	if w := putOIDCSettings(t, srv, token, csrf, payload); w.Code != http.StatusOK {
		t.Fatalf("保存應成功，得 %d：%s", w.Code, w.Body.String())
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingOwnerSub).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("owner_email 實質變更應清除 owner_sub")
	}
	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'auth_owner_email_changed' AND level = 'warn'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events == 0 {
		t.Fatal("應記錄 auth_owner_email_changed warn 事件")
	}
}

// Web 清除 owner_sub 端點需要登入 + CSRF，成功後清除並記錄 warn 事件。
func TestOwnerSubResetEndpointRequiresCSRF(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)`,
		settingOwnerSub, mustJSONString("user-sub-abcdef123456")); err != nil {
		t.Fatal(err)
	}
	token, csrf, err := srv.createSession("127.0.0.1", "oidc", "user-sub-abcdef123456", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 缺 CSRF → 403
	req := httptest.NewRequest("POST", "/api/settings/owner-sub/reset", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("缺 CSRF 應回 403，得 %d", w.Code)
	}

	// 帶 CSRF → 200 並清除
	req2 := httptest.NewRequest("POST", "/api/settings/owner-sub/reset", nil)
	req2.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req2.Header.Set(csrfHeader, csrf)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("清除 owner_sub 應成功，得 %d：%s", w2.Code, w2.Body.String())
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingOwnerSub).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("應清除 owner_sub")
	}
	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE type = 'auth_owner_sub_cleared' AND level = 'warn'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events == 0 {
		t.Fatal("應記錄 auth_owner_sub_cleared warn 事件")
	}
}

// 登出只撤銷本地會話與清除 Cookie，不導向 IdP 登出端點。
func TestLogoutDoesNotRedirectToIdP(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	token, csrf, err := srv.createSession("127.0.0.1", "oidc", "user-1", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	req := httptest.NewRequest("POST", "/api/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: csrf})
	req.Header.Set(csrfHeader, csrf)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("登出應回 200，得 %d：%s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("登出不應重定向（尤其是 IdP），得 Location=%q", loc)
	}
	// 會話已撤銷
	infoReq := httptest.NewRequest("GET", "/api/auth/session", nil)
	infoReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	infoW := httptest.NewRecorder()
	h.ServeHTTP(infoW, infoReq)
	if infoW.Code != http.StatusUnauthorized {
		t.Fatalf("登出後會話應失效，得 %d", infoW.Code)
	}
}

// 設定頁視圖：owner_sub 僅暴露前 8 碼與鎖定狀態，不洩露完整值。
func TestSettingsViewOwnerIdentity(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)`,
		settingOwnerSub, mustJSONString("abcdef1234567890xyz")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)`,
		settingOwnerEmail, mustJSONString("owner@example.com")); err != nil {
		t.Fatal(err)
	}
	token, _, err := srv.createSession("127.0.0.1", "oidc", "abcdef1234567890xyz", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/settings", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("settings 應回 200，得 %d：%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "abcdef1234567890xyz") {
		t.Fatal("設定頁不得洩露完整 owner_sub")
	}
	var view struct {
		Auth struct {
			OwnerEmail     string `json:"owner_email"`
			OwnerSubLocked bool   `json:"owner_sub_locked"`
			OwnerSubPrefix string `json:"owner_sub_prefix"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Auth.OwnerEmail != "owner@example.com" || !view.Auth.OwnerSubLocked || view.Auth.OwnerSubPrefix != "abcdef12" {
		t.Fatalf("auth 視圖不符: %+v", view.Auth)
	}
}

// 回呼／發起失敗只帶固定錯誤碼，不得把 err.Error() 原文寫入 URL。
func TestOIDCErrorsDoNotLeakInternals(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	// 指向不可達／錯誤的 issuer，讓 Provider 建立失敗
	srv.cfg.Auth.OIDC.Issuer = "http://127.0.0.1:1/definitely-unreachable"
	h := srv.Handler()

	req := httptest.NewRequest("GET", "/api/auth/oidc/start", nil)
	req.RemoteAddr = "203.0.113.77:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("start 失敗應 302 回登入頁，得 %d", w.Code)
	}
	loc := w.Header().Get("Location")
	if !strings.HasSuffix(loc, "login_error=oidc_failed") {
		t.Fatalf("應只帶固定錯誤碼 oidc_failed，得 %q", loc)
	}
	for _, leak := range []string{"oidc:", "http://", "connect", "refused"} {
		if strings.Contains(loc, leak) {
			t.Fatalf("URL 不得洩露內部錯誤內容 %q：%q", leak, loc)
		}
	}
}

// reset-sub 清除鎖定後，下一次 SSO 登入會以新的 sub 重新綁定。
func TestOwnerSubRebindsAfterReset(t *testing.T) {
	resetOIDCPublicLimiter()
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	configureOIDC(srv, idp, "owner@example.com")
	h := srv.Handler()

	// 首次登入綁定 user-1
	state := beginOIDCFlow(t, h, idp)
	if cbW := finishOIDCFlow(h, state); cbW.Header().Get("Location") != "/" {
		t.Fatalf("首次登入應成功，得 %q", cbW.Header().Get("Location"))
	}
	// 模擬 admin reset-sub：刪除 owner_sub
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, settingOwnerSub); err != nil {
		t.Fatal(err)
	}
	// 新 sub 登入成功並重新綁定
	idp.setClaims(map[string]any{"sub": "user-2"}, nil)
	state2 := beginOIDCFlow(t, h, idp)
	cb2 := finishOIDCFlow(h, state2)
	if cb2.Header().Get("Location") != "/" {
		t.Fatalf("reset-sub 後應可重新綁定，得 %q", cb2.Header().Get("Location"))
	}
	var raw string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingOwnerSub).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if decodeSettingValue(t, &raw) != "user-2" {
		t.Fatalf("owner_sub 應重新綁定為 user-2，得 %q", raw)
	}
}
