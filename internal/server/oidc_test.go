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

	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// testIdP 為 server 測試用的最小 OIDC Provider：
// discovery、JWKS 與 token 端點（RS256 簽 ID Token，支援 Basic/form client 認證）。
type testIdP struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	kid    string
	issuer string

	mu           sync.Mutex
	clientID     string
	clientSecret string
	nonce        string
	nextNonce    string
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

func (p *testIdP) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 p.issuer,
			"authorization_endpoint": p.issuer + "/authorize",
			"token_endpoint":         p.issuer + "/token",
			"jwks_uri":               p.issuer + "/jwks",
			"response_types_supported":               []string{"code"},
			"subject_types_supported":                []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/jwks":
		pub := jose.JSONWebKey{Key: &p.key.PublicKey, KeyID: p.kid, Algorithm: "RS256", Use: "sig"}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jose.JSONWebKey{pub}})
	case "/token":
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		p.mu.Lock()
		wantID, wantSecret := p.clientID, p.clientSecret
		nonce := p.nextNonce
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

// config 產生指向 fake IdP 的 OIDC 設定。
func (p *testIdP) config() oidc.Config {
	return oidc.Config{
		Enabled:       true,
		Issuer:        p.issuer,
		ClientID:      p.clientID,
		ClientSecret:  p.clientSecret,
		RedirectURL:   "https://tg.example.com/api/auth/oidc/callback",
		Scopes:        []string{"openid", "profile", "email"},
		UsernameClaim: "preferred_username",
	}
}

// enableOIDC 直接把 OIDC 設定寫入測試 Server 的執行期配置。
func enableOIDC(t *testing.T, srv *Server, idp *testIdP) {
	t.Helper()
	srv.cfg.Auth.OIDC.Enabled = true
	srv.cfg.Auth.OIDC.Issuer = idp.issuer
	srv.cfg.Auth.OIDC.ClientID = idp.clientID
	srv.cfg.Auth.OIDC.ClientSecret = idp.clientSecret
	srv.cfg.Auth.OIDC.RedirectURL = "https://tg.example.com/api/auth/oidc/callback"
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

// 完整 SSO 登入：start → 302 至 IdP（含 PKCE/nonce）→ callback 建立 oidc 會話，
// 會話資訊回報 auth_method=oidc 與 email。
func TestOIDCLoginFlowCreatesOIDCSession(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	enableOIDC(t, srv, idp)
	h := srv.Handler()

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

	// IdP 端在簽發 ID Token 時帶回同一個 nonce
	idp.mu.Lock()
	idp.nextNonce = nonce
	idp.mu.Unlock()

	cbReq := httptest.NewRequest("GET",
		"/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=valid-code", nil)
	cbReq.RemoteAddr = "127.0.0.1:12345"
	cbW := httptest.NewRecorder()
	h.ServeHTTP(cbW, cbReq)
	if cbW.Code != http.StatusFound || cbW.Header().Get("Location") != "/" {
		t.Fatalf("callback 應 302 回首頁，得 %d Location=%q body=%s",
			cbW.Code, cbW.Header().Get("Location"), cbW.Body.String())
	}
	var sessionVal string
	for _, c := range cbW.Result().Cookies() {
		if c.Name == sessionCookie {
			sessionVal = c.Value
		}
	}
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
}

// state 無效（不存在、已使用或偽造）時，callback 不得建立會話。
func TestOIDCCallbackRejectsInvalidState(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	enableOIDC(t, srv, idp)

	req := httptest.NewRequest("GET", "/api/auth/oidc/callback?state=bogus&code=x", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("callback 失敗應 302 回登入頁，得 %d", w.Code)
	}
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "login_error=") {
		t.Fatalf("應帶 login_error，得 %q", loc)
	}
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("無效 state 不應建立會話，得 %d 筆", sessions)
	}
}

// OIDC 啟用且未開啟本地登入時，密碼登入一律 403。
func TestLocalLoginDisabledWhenOIDCEnabled(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	enableOIDC(t, srv, idp)

	req := httptest.NewRequest("POST", "/api/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"secret-password"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("本地登入應被停用（403），得 %d：%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "LOCAL_LOGIN_DISABLED") {
		t.Fatalf("應回 LOCAL_LOGIN_DISABLED，得 %s", w.Body.String())
	}
}

// OIDC 未啟用時，即使 local_login_enabled=false 也必須放行本地登入（否則鎖死）。
func TestLocalLoginForcedOnWithoutOIDC(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	srv.cfg.Auth.LocalLoginEnabled = false

	req := httptest.NewRequest("POST", "/api/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"secret-password"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("未配置 OIDC 時本地登入必須可用，得 %d：%s", w.Code, w.Body.String())
	}
}

// 保存 OIDC 設定前必須先測試；測試失敗不寫入任何值。
func TestOIDCSettingsPutRequiresPassingTest(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	token, csrf, err := srv.createSession("127.0.0.1", "local", "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	body, _ := json.Marshal(map[string]any{
		"enabled": true, "issuer": idp.issuer, "client_id": idp.clientID,
		"client_secret": "wrong-secret", "redirect_url": "https://tg.example.com/api/auth/oidc/callback",
		"scopes": []string{"openid"}, "username_claim": "preferred_username",
		"local_login_enabled": true,
	})
	req := httptest.NewRequest("PUT", "/api/settings/oidc", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.Header.Set(csrfHeader, csrf)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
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

	// 正確 secret：保存成功並可讀回
	body, _ = json.Marshal(map[string]any{
		"enabled": true, "issuer": idp.issuer, "client_id": idp.clientID,
		"client_secret": idp.clientSecret, "redirect_url": "https://tg.example.com/api/auth/oidc/callback",
		"scopes": []string{"openid", "email"}, "username_claim": "preferred_username",
		"local_login_enabled": false,
	})
	req = httptest.NewRequest("PUT", "/api/settings/oidc", bytes.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.Header.Set(csrfHeader, csrf)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("保存應成功，得 %d：%s", w.Code, w.Body.String())
	}
	cfg := srv.oidcConfig(context.Background())
	if !cfg.Enabled || cfg.Issuer != idp.issuer || cfg.ClientSecret != idp.clientSecret {
		t.Fatalf("保存後設定不符: %+v", cfg)
	}
	if cfg.UsernameClaim != "preferred_username" || len(cfg.Scopes) != 2 {
		t.Fatalf("保存後正規化結果不符: %+v", cfg)
	}
	if srv.localLoginEnabled(context.Background()) {
		t.Fatal("保存 local_login_enabled=false 後本地登入應停用")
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

// status 端點公開回報登入方式；未初始化時 setup/status 帶 oidc_enabled。
func TestOIDCStatusEndpoints(t *testing.T) {
	srv, _ := newTestServerForAuth(t)
	idp := newTestIdP(t)
	enableOIDC(t, srv, idp)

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
	if _, ok := body["local_login_enabled"]; !ok {
		t.Fatalf("回應缺少 local_login_enabled：%s", w.Body.String())
	}

	// setup/status 僅在 OOBE 開放時提供（未初始化）；已初始化後永久 404
	setupReq := httptest.NewRequest("GET", "/api/setup/status", nil)
	setupW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(setupW, setupReq)
	if setupW.Code != http.StatusNotFound {
		t.Fatalf("已初始化後 setup/status 應回 404，得 %d", setupW.Code)
	}

	// OIDC 已啟用（設定檔或環境變數）但本地尚未初始化時：
	// SSO 登入即為管理員，OOBE 視為已廢棄（404），前端改顯示 SSO 登入頁
	unsrv, _ := newUninitializedServer(t)
	enableOIDC(t, unsrv, idp)
	req2 := httptest.NewRequest("GET", "/api/setup/status", nil)
	w2 := httptest.NewRecorder()
	unsrv.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("OIDC 已啟用時 setup/status 應回 404，得 %d", w2.Code)
	}
}

// 白名單外的 email 不得登入。
func TestOIDCCallbackRejectsEmailOutsideAllowList(t *testing.T) {
	srv, db := newTestServerForAuth(t)
	idp := newTestIdP(t)
	enableOIDC(t, srv, idp)
	srv.cfg.Auth.OIDC.AllowedEmails = []string{"someone-else@example.com"}
	h := srv.Handler()

	req := httptest.NewRequest("GET", "/api/auth/oidc/start", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	loc, _ := url.Parse(w.Header().Get("Location"))
	state, nonce := loc.Query().Get("state"), loc.Query().Get("nonce")
	idp.mu.Lock()
	idp.nextNonce = nonce
	idp.mu.Unlock()

	cb := httptest.NewRequest("GET",
		"/api/auth/oidc/callback?state="+url.QueryEscape(state)+"&code=valid-code", nil)
	cbW := httptest.NewRecorder()
	h.ServeHTTP(cbW, cb)
	if cbW.Code != http.StatusFound {
		t.Fatalf("應 302 回登入頁，得 %d", cbW.Code)
	}
	if !strings.Contains(cbW.Header().Get("Location"), "login_error=") {
		t.Fatalf("應帶 login_error，得 %q", cbW.Header().Get("Location"))
	}
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("白名單外不應建立會話，得 %d 筆", sessions)
	}
}
