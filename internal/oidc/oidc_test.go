package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// fakeIdP 以 httptest 模擬最小可用的 OIDC Provider。
type fakeIdP struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	kid    string
	issuer string

	mu             sync.Mutex
	clientID       string
	clientSecret   string
	lastNonce      string
	nextClaims     map[string]any
	deleteClaims   []string
	userinfoClaims map[string]any
	userinfoCalls  int
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{t: t, key: key, kid: "test-key-1", clientID: "omniarchive", clientSecret: "secret-1"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	f.issuer = f.srv.URL
	return f
}

func (f *fakeIdP) handle(w http.ResponseWriter, r *http.Request) {
	base := strings.TrimSuffix(f.issuer, "/")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                f.issuer,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"jwks_uri":                              base + "/jwks",
			"userinfo_endpoint":                     base + "/userinfo",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/userinfo":
		f.mu.Lock()
		f.userinfoCalls++
		ui := f.userinfoClaims
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if ui == nil {
			ui = map[string]any{"sub": "user-1", "email": "owner@example.com", "email_verified": true}
		}
		_ = json.NewEncoder(w).Encode(ui)
	case "/jwks":
		pub := jose.JSONWebKey{Key: &f.key.PublicKey, KeyID: f.kid, Algorithm: "RS256", Use: "sig"}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jose.JSONWebKey{pub}})
	case "/token":
		// oauth2 的 AuthStyle 探測會先用 HTTP Basic Auth 送出 client 憑證，
		// 回應必須是 JSON，否則客戶端解析不到 access_token。
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		f.mu.Lock()
		wantID, wantSecret := f.clientID, f.clientSecret
		nonce := f.lastNonce
		extra := f.nextClaims
		f.nextClaims = nil
		deletes := append([]string(nil), f.deleteClaims...)
		f.mu.Unlock()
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
			"iss":                f.issuer,
			"aud":                wantID,
			"sub":                "user-1",
			"iat":                time.Now().Unix(),
			"exp":                time.Now().Add(5 * time.Minute).Unix(),
			"nonce":              nonce,
			"email":              "owner@example.com",
			"email_verified":     true,
			"preferred_username": "owner",
		}
		for k, v := range extra {
			claims[k] = v
		}
		for _, k := range deletes {
			delete(claims, k)
		}
		raw, err := f.sign(claims)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-token",
			"token_type":   "Bearer",
			"id_token":     raw,
		})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIdP) sign(claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: f.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", f.kid),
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

func (f *fakeIdP) config() Config {
	return Config{
		Enabled:              true,
		Issuer:               f.issuer,
		ClientID:             f.clientID,
		ClientSecret:         f.clientSecret,
		RedirectURL:          "https://tg.example.com/api/auth/oidc/callback",
		Scopes:               []string{"openid", "profile", "email"},
		UsernameClaim:        "preferred_username",
		OwnerEmail:           "owner@example.com",
		RequireEmailVerified: true,
	}
}

// 連線測試：discovery、JWKS、client 憑證全部通過。
func TestConnectionSuccess(t *testing.T) {
	idp := newFakeIdP(t)
	res, err := TestConnection(context.Background(), idp.config(), idp.srv.Client())
	if err != nil {
		t.Fatalf("連線測試應成功: %v", err)
	}
	if !res.ClientCredentials || res.JWKSKeys < 1 {
		t.Fatalf("測試結果不完整: %+v", res)
	}
	if res.TokenEndpoint != idp.issuer+"/token" {
		t.Fatalf("token 端點不符: %q", res.TokenEndpoint)
	}
}

// client secret 錯誤時必須在保存前被攔下。
func TestConnectionRejectsBadClientSecret(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := idp.config()
	cfg.ClientSecret = "wrong-secret"
	_, err := TestConnection(context.Background(), cfg, idp.srv.Client())
	if err == nil {
		t.Fatal("錯誤的 client secret 應被拒絕")
	}
	if !strings.Contains(err.Error(), "client 認證失敗") {
		t.Fatalf("錯誤訊息應指出 client 認證問題，得 %v", err)
	}
}

// issuer 與 discovery 文件不符（或不可達）時應拒絕。
func TestConnectionRejectsMismatchedIssuer(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := idp.config()
	cfg.Issuer = idp.issuer + "/wrong/"
	_, err := TestConnection(context.Background(), cfg, idp.srv.Client())
	if err == nil {
		t.Fatal("issuer 不符應被拒絕")
	}
}

// 完整授權碼流程：發起 → 交換 → 驗證 ID Token。
func TestFullAuthorizationCodeFlow(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := idp.config()
	provider, err := NewProvider(context.Background(), cfg, idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	store := NewStateStore()
	state, st, err := store.Issue()
	if err != nil {
		t.Fatal(err)
	}
	authURL := provider.AuthorizeURL(state, st)
	for _, want := range []string{"code_challenge=", "code_challenge_method=S256", "nonce=" + st.Nonce, "state=" + state} {
		if !strings.Contains(authURL, want) {
			t.Fatalf("授權網址缺少 %q：%s", want, authURL)
		}
	}

	// 模擬 IdP 回呼前的 nonce 綁定
	idp.mu.Lock()
	idp.lastNonce = st.Nonce
	idp.mu.Unlock()

	token, err := provider.Exchange(context.Background(), "valid-code", st.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	rawIDToken, _ := token.Extra("id_token").(string)
	claims, err := provider.VerifyIDToken(context.Background(), rawIDToken, st.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Email != "owner@example.com" || !claims.EmailVerified {
		t.Fatalf("claims 不符: %+v", claims)
	}
	if claims.Username != "owner" || claims.Subject != "user-1" {
		t.Fatalf("身份欄位不符: %+v", claims)
	}
}

// nonce 不符（重放）時必須拒絕。
func TestVerifyRejectsNonceMismatch(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := idp.config()
	provider, err := NewProvider(context.Background(), cfg, idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	idp.mu.Lock()
	idp.lastNonce = "nonce-A"
	idp.mu.Unlock()
	token, err := provider.Exchange(context.Background(), "valid-code", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	rawIDToken, _ := token.Extra("id_token").(string)
	if _, err := provider.VerifyIDToken(context.Background(), rawIDToken, "nonce-B"); err == nil {
		t.Fatal("nonce 不符應被拒絕")
	}
}

// 簽章金鑰不符（token 由其他金鑰簽發）時必須拒絕。
func TestVerifyRejectsForeignSignature(t *testing.T) {
	idp := newFakeIdP(t)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{
		"iss": idp.issuer, "aud": idp.clientID, "sub": "attacker",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		"nonce": "n",
	}
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: otherKey},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", idp.kid))
	payload, _ := json.Marshal(claims)
	jws, _ := signer.Sign(payload)
	token, _ := jws.CompactSerialize()

	provider, err := NewProvider(context.Background(), idp.config(), idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.VerifyIDToken(context.Background(), token, "n"); err == nil {
		t.Fatal("外部金鑰簽發的 token 應被拒絕")
	}
}

// aud 不符（token 發給其他 client）時必須拒絕。
func TestVerifyRejectsWrongAudience(t *testing.T) {
	idp := newFakeIdP(t)
	provider, err := NewProvider(context.Background(), idp.config(), idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{
		"iss": idp.issuer, "aud": "other-client", "sub": "user-1",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "nonce": "n",
	}
	raw, err := idp.sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.VerifyIDToken(context.Background(), raw, "n"); err == nil {
		t.Fatal("aud 不符應被拒絕")
	}
}

// state 單次使用且會過期。
func TestStateStoreSingleUseAndExpiry(t *testing.T) {
	store := NewStateStore()
	state, st, err := store.Issue()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := store.Take(state)
	if !ok || got.Nonce != st.Nonce {
		t.Fatal("首次取用應成功")
	}
	if _, ok := store.Take(state); ok {
		t.Fatal("state 不應可重用")
	}

	// 直接注入已過期的 state
	store.mu.Lock()
	store.states["expired"] = State{Nonce: "n", Verifier: "v", Expires: time.Now().Add(-time.Second)}
	store.mu.Unlock()
	if _, ok := store.Take("expired"); ok {
		t.Fatal("過期 state 應被拒絕")
	}
}

// email 白名單：空清單不限制；有名單時僅允許列出的地址（大小寫不敏感）。
func TestEmailAllowList(t *testing.T) {
	open := Config{}
	if !open.EmailAllowed("anyone@example.com") {
		t.Fatal("空白名單應允許所有登入")
	}
	cfg := Config{AllowedEmails: []string{"Owner@Example.com", " second@example.com "}}
	if !cfg.EmailAllowed("owner@example.com") {
		t.Fatal("白名單應大小寫不敏感")
	}
	if !cfg.EmailAllowed("second@example.com") {
		t.Fatal("白名單應忽略空白")
	}
	if cfg.EmailAllowed("intruder@example.com") {
		t.Fatal("不在白名單的 email 應被拒絕")
	}
}

// 未啟用時不得建立 Provider。
func TestDisabledRejected(t *testing.T) {
	if _, err := NewProvider(context.Background(), Config{}, http.DefaultClient); err == nil {
		t.Fatal("未啟用 OIDC 時不應建立 Provider")
	}
}

// 缺少必要端點的 discovery 應被拒絕。
func TestProviderRejectsIncompleteDiscovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": srvURL(r),
			// 刻意缺少 authorization_endpoint / jwks_uri
			"token_endpoint": "https://example.com/token",
		})
	}))
	defer srv.Close()
	cfg := Config{Enabled: true, Issuer: srv.URL, ClientID: "c", RedirectURL: "https://x/cb"}
	if _, err := NewProvider(context.Background(), cfg, srv.Client()); err == nil {
		t.Fatal("缺少端點的 discovery 應被拒絕")
	}
}

func srvURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}

// Normalize 接受完整 discovery 網址（.well-known/openid-configuration），
// 去掉後綴還原成 issuer base。
func TestNormalizeAcceptsDiscoveryURL(t *testing.T) {
	c := Config{
		Enabled:     true,
		Issuer:      "https://auth.nekomusume.uk/application/o/omniarchive/.well-known/openid-configuration",
		ClientID:    "omniarchive",
		RedirectURL: "https://tg.example.com/api/auth/oidc/callback",
		OwnerEmail:  "owner@example.com",
	}
	if err := Normalize(&c); err != nil {
		t.Fatalf("Normalize 失敗: %v", err)
	}
	if want := "https://auth.nekomusume.uk/application/o/omniarchive"; c.Issuer != want {
		t.Fatalf("discovery 網址應還原成 issuer base %q，得 %q", want, c.Issuer)
	}
	// 已是 issuer 的寫法不變
	c2 := Config{Enabled: true, Issuer: "https://idp.example.com/", ClientID: "c", RedirectURL: "https://x/cb", OwnerEmail: "owner@example.com"}
	if err := Normalize(&c2); err != nil {
		t.Fatal(err)
	}
	if c2.Issuer != "https://idp.example.com/" {
		t.Fatalf("issuer 不應被改寫，得 %q", c2.Issuer)
	}
}

// 設定直接貼 discovery 網址也能連線（issuer 無尾斜線的 IdP）。
func TestProviderAcceptsDiscoveryURL(t *testing.T) {
	idp := newFakeIdP(t)
	cfg := idp.config()
	cfg.Issuer = idp.issuer + "/.well-known/openid-configuration"
	res, err := TestConnection(context.Background(), cfg, idp.srv.Client())
	if err != nil {
		t.Fatalf("discovery 網址應可測試成功: %v", err)
	}
	if res.Issuer != idp.issuer {
		t.Fatalf("應回報實際 issuer %q，得 %q", idp.issuer, res.Issuer)
	}
}

// issuer 帶尾斜線的 IdP（如 Authentik）：discovery 網址與 issuer 寫法都能連線。
func TestProviderAcceptsTrailingSlashIssuer(t *testing.T) {
	idp := newFakeIdP(t)
	idp.issuer = idp.srv.URL + "/"

	cfg := idp.config()
	cfg.Issuer = idp.issuer + ".well-known/openid-configuration"
	if _, err := TestConnection(context.Background(), cfg, idp.srv.Client()); err != nil {
		t.Fatalf("帶尾斜線 issuer 的 discovery 網址應成功: %v", err)
	}

	cfg2 := idp.config()
	res, err := TestConnection(context.Background(), cfg2, idp.srv.Client())
	if err != nil {
		t.Fatalf("帶尾斜線 issuer 應成功: %v", err)
	}
	if res.Issuer != idp.issuer {
		t.Fatalf("應回報實際 issuer %q，得 %q", idp.issuer, res.Issuer)
	}
}

// VerifyIDToken 將 email 正規化為小寫去空白，並記錄 email_verified 鍵是否存在。
func TestVerifyIDTokenNormalizesEmailAndTracksPresence(t *testing.T) {
	idp := newFakeIdP(t)
	provider, err := NewProvider(context.Background(), idp.config(), idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	idp.mu.Lock()
	idp.lastNonce = "n1"
	idp.nextClaims = map[string]any{"email": "  Owner@Example.COM  "}
	idp.deleteClaims = []string{"email_verified"}
	idp.mu.Unlock()
	token, err := provider.Exchange(context.Background(), "valid-code", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := token.Extra("id_token").(string)
	claims, err := provider.VerifyIDToken(context.Background(), raw, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if claims.Email != "owner@example.com" {
		t.Fatalf("email 應正規化為小寫去空白，得 %q", claims.Email)
	}
	if claims.EmailVerified || claims.EmailVerifiedPresent {
		t.Fatalf("缺少 email_verified 鍵時應為未驗證且 present=false，得 %+v", claims)
	}

	// 字串 "true" 不算已驗證，但鍵確實存在
	idp.mu.Lock()
	idp.lastNonce = "n2"
	idp.nextClaims = map[string]any{"email_verified": "true"}
	idp.deleteClaims = nil
	idp.mu.Unlock()
	token2, err := provider.Exchange(context.Background(), "valid-code", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := token2.Extra("id_token").(string)
	claims2, err := provider.VerifyIDToken(context.Background(), raw2, "n2")
	if err != nil {
		t.Fatal(err)
	}
	if claims2.EmailVerified || !claims2.EmailVerifiedPresent {
		t.Fatalf("字串 true 應被視為未驗證但鍵存在，得 %+v", claims2)
	}
}

// Userinfo 嚴格要求 email_verified 為 JSON 布林 true，並正規化 email。
func TestUserinfoStrictEmailVerifiedAndSubject(t *testing.T) {
	idp := newFakeIdP(t)
	provider, err := NewProvider(context.Background(), idp.config(), idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	idp.mu.Lock()
	idp.userinfoClaims = map[string]any{
		"sub": "user-1", "email": " Owner@Example.COM ", "email_verified": "true",
	}
	idp.mu.Unlock()
	ui, err := provider.Userinfo(context.Background(), "access-token")
	if err != nil {
		t.Fatal(err)
	}
	if ui.Subject != "user-1" || ui.Email != "owner@example.com" {
		t.Fatalf("UserInfo 解析不符: %+v", ui)
	}
	if ui.EmailVerified {
		t.Fatal("字串 true 不得視為已驗證")
	}

	idp.mu.Lock()
	idp.userinfoClaims = map[string]any{
		"sub": "user-1", "email": "owner@example.com", "email_verified": true,
	}
	idp.mu.Unlock()
	ui2, err := provider.Userinfo(context.Background(), "access-token")
	if err != nil {
		t.Fatal(err)
	}
	if !ui2.EmailVerified {
		t.Fatal("布林 true 應視為已驗證")
	}

	if _, err := provider.Userinfo(context.Background(), ""); err == nil {
		t.Fatal("缺少 access_token 應回錯")
	}
}

// Normalize 在啟用時要求合法 owner_email，並將其正規化。
func TestNormalizeRequiresOwnerEmail(t *testing.T) {
	base := Config{
		Enabled:     true,
		Issuer:      "https://idp.example.com/",
		ClientID:    "client",
		RedirectURL: "https://tg.example.com/api/auth/oidc/callback",
	}
	if err := Normalize(&base); err == nil {
		t.Fatal("缺少 owner_email 時應拒絕")
	}
	bad := base
	bad.OwnerEmail = "not-an-email"
	if err := Normalize(&bad); err == nil {
		t.Fatal("無效 owner_email 應拒絕")
	}
	ok := base
	ok.OwnerEmail = " Owner@Example.COM "
	if err := Normalize(&ok); err != nil {
		t.Fatalf("合法 owner_email 應通過: %v", err)
	}
	if ok.OwnerEmail != "owner@example.com" {
		t.Fatalf("owner_email 應正規化，得 %q", ok.OwnerEmail)
	}
}

// State.Next 隨 state 單次取出，過期 state 連同 Next 一併清除。
func TestStateNextSingleUseAndExpiryCleanup(t *testing.T) {
	store := NewStateStore()
	state, st, err := store.Issue("/tasks?tab=active")
	if err != nil {
		t.Fatal(err)
	}
	if st.Next != "/tasks?tab=active" {
		t.Fatalf("Issue 應保存 Next，得 %q", st.Next)
	}
	got, ok := store.Take(state)
	if !ok || got.Next != "/tasks?tab=active" {
		t.Fatalf("首次取出應含 Next，得 %+v ok=%v", got, ok)
	}
	if _, ok := store.Take(state); ok {
		t.Fatal("state 不可重用")
	}

	// 過期 state 在 cleanupLocked 中被清除
	store.mu.Lock()
	store.states["expired"] = State{
		Nonce: "n", Verifier: "v", Next: "/tasks",
		Expires: time.Now().Add(-time.Minute),
	}
	store.cleanupLocked(time.Now())
	_, stillThere := store.states["expired"]
	store.mu.Unlock()
	if stillThere {
		t.Fatal("過期 state 應由 TTL 清理機制移除")
	}
	if _, ok := store.Take("expired"); ok {
		t.Fatal("過期 state 不得通過 Take")
	}
}
