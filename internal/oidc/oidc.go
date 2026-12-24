// Package oidc 封裝 SSO（OpenID Connect）授權碼流程：discovery、授權碼交換、
// ID Token 驗證與連線測試。設計給單人自託管使用：登入成功即為管理員，
// email 白名單為可選限制（空清單代表不限制）。
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var (
	// ErrDisabled 表示 OIDC 未啟用。
	ErrDisabled = errors.New("oidc: SSO 未啟用")
	// ErrInvalidState 表示 state 不存在、已使用或已過期。
	ErrInvalidState = errors.New("oidc: 授權狀態無效或已過期，請重新登入")
	// ErrNonceMismatch 表示 ID Token 的 nonce 與發起時不一致（可能為重放）。
	ErrNonceMismatch = errors.New("oidc: ID Token nonce 不符，已拒絕登入")
	// ErrEmailNotAllowed 表示登入者的 email 不在允許清單內。
	ErrEmailNotAllowed = errors.New("oidc: 此帳號未被允許登入")
)

// Config 為執行期的 OIDC 設定（已由呼叫端合併 settings/env 並正規化）。
// OwnerEmail 為唯一允許登入的所有者信箱（比對前一律轉小寫去空白）；
// RequireEmailVerified 為 true 時要求 ID Token 或 UserInfo 明確回傳布林 true。
type Config struct {
	Enabled              bool
	Issuer               string
	ClientID             string
	ClientSecret         string
	RedirectURL          string
	Scopes               []string
	UsernameClaim        string
	AllowedEmails        []string
	OwnerEmail           string
	RequireEmailVerified bool
}

// NormalizeEmail 將信箱正規化為比對用的形式（去空白、轉小寫）。
// 所有儲存與比對 owner_email / sessions.email 的路徑都必須使用此函式。
func NormalizeEmail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// ValidateEmail 檢查是否為最基本的信箱格式（單一 @、兩側非空且無空白）。
// OIDC 的最終信任來源仍是 IdP 宣告，此處僅攔截明顯輸入錯誤。
func ValidateEmail(raw string) error {
	v := NormalizeEmail(raw)
	at := strings.Index(v, "@")
	if at <= 0 || at != strings.LastIndex(v, "@") || at == len(v)-1 || strings.ContainsAny(v, " \t\r\n") {
		return errors.New("oidc: owner_email 格式無效")
	}
	return nil
}

// normalizeIssuer 接受兩種寫法：issuer URL 本身，或完整的 discovery 網址
// （結尾為 /.well-known/openid-configuration，例如 Authentik 控制台顯示的設定網址）。
// 後者去掉後綴還原成 issuer base，讓使用者可直接貼上 discovery 網址。
func normalizeIssuer(raw string) string {
	v := strings.TrimSpace(raw)
	const suffix = "/.well-known/openid-configuration"
	if base, ok := strings.CutSuffix(v, suffix); ok && base != "" {
		return base
	}
	return v
}

// issuerCandidates 回傳 discovery 時可嘗試的 issuer 寫法：原樣優先，再試尾斜線變體。
// 不同 IdP 對 issuer 尾斜線慣例不同（Authentik 帶 /、Google 不帶），而 go-oidc 要求
// discovery 文件的 issuer 與傳入字串完全一致，因此兩種寫法都嘗試。
func issuerCandidates(raw string) []string {
	v := normalizeIssuer(raw)
	if v == "" {
		return nil
	}
	if strings.HasSuffix(v, "/") {
		return []string{v, strings.TrimSuffix(v, "/")}
	}
	return []string{v, v + "/"}
}

// Normalize 補齊預設值並在啟用時驗證必填欄位。
// 未啟用時不驗證，讓既有部署不受影響；client_secret 允許為空（public client）。
// config 檔載入與 Web 保存共用同一套規則，避免兩邊行為漂移。
func Normalize(c *Config) error {
	c.Issuer = normalizeIssuer(c.Issuer)
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.ClientSecret = strings.TrimSpace(c.ClientSecret)
	c.RedirectURL = strings.TrimSpace(c.RedirectURL)
	c.UsernameClaim = strings.TrimSpace(c.UsernameClaim)
	c.OwnerEmail = NormalizeEmail(c.OwnerEmail)
	if len(c.Scopes) == 0 {
		c.Scopes = []string{"openid", "profile", "email"}
	} else {
		// openid 為 OIDC 的必要 scope，缺失時補在最前
		hasOpenID := false
		for _, sc := range c.Scopes {
			if strings.EqualFold(strings.TrimSpace(sc), "openid") {
				hasOpenID = true
				break
			}
		}
		if !hasOpenID {
			c.Scopes = append([]string{"openid"}, c.Scopes...)
		}
	}
	if c.UsernameClaim == "" {
		c.UsernameClaim = "preferred_username"
	}
	// email 白名單正規化為小寫去空白；空清單代表不限制。
	if len(c.AllowedEmails) > 0 {
		cleaned := make([]string, 0, len(c.AllowedEmails))
		for _, e := range c.AllowedEmails {
			if v := strings.ToLower(strings.TrimSpace(e)); v != "" {
				cleaned = append(cleaned, v)
			}
		}
		c.AllowedEmails = cleaned
	}
	if !c.Enabled {
		return nil
	}
	if c.Issuer == "" {
		return errors.New("oidc: issuer 為必填（啟用 OIDC 時）")
	}
	if !strings.HasPrefix(c.Issuer, "https://") && !strings.HasPrefix(c.Issuer, "http://") {
		return errors.New("oidc: issuer 必須是 http(s) URL")
	}
	if c.ClientID == "" {
		return errors.New("oidc: client_id 為必填（啟用 OIDC 時）")
	}
	if c.RedirectURL == "" {
		return errors.New("oidc: redirect_url 為必填（啟用 OIDC 時）")
	}
	if !strings.HasPrefix(c.RedirectURL, "https://") && !strings.HasPrefix(c.RedirectURL, "http://") {
		return errors.New("oidc: redirect_url 必須是 http(s) URL")
	}
	if err := ValidateEmail(c.OwnerEmail); err != nil {
		return errors.New("oidc: owner_email 為必填且須為合法信箱（啟用 OIDC 時）")
	}
	return nil
}

// Provider 為已 discovery 的 IdP 連線與驗證器。
type Provider struct {
	cfg      Config
	provider *gooidc.Provider
	verifier *gooidc.IDTokenVerifier
	oauth2   *oauth2.Config
	// issuer 為實際與 discovery 文件相符的 issuer（可能補上或去除尾斜線）。
	issuer string
	// jwksURI / tokenEndpoint / userinfoEndpoint 供連線測試回報、
	// client 認證探測與 UserInfo 補抓使用。
	jwksURI          string
	tokenEndpoint    string
	userinfoEndpoint string
	httpClient       *http.Client
}

// State 為一次授權請求的伺服器端狀態（單次使用、帶過期）。
// Next 保存登入成功後要導向的同源相對路徑，隨 state 單次取出後立即清除。
type State struct {
	Nonce    string
	Verifier string
	Expires  time.Time
	Next     string
}

// StateStore 保存進行中的授權請求。單實例部署下記憶體即可；重啟會丟失
// 進行中的登入（使用者重新點一次即可），但不會影響任何已建立的會話。
type StateStore struct {
	mu     sync.Mutex
	states map[string]State
}

// NewStateStore 建立授權狀態儲存。
func NewStateStore() *StateStore {
	return &StateStore{states: make(map[string]State)}
}

// Issue 產生新的 state、nonce 與 PKCE verifier；next 由呼叫端驗證過的同源路徑傳入（可為空）。
func (s *StateStore) Issue(next ...string) (string, State, error) {
	state, err := randomURLToken(32)
	if err != nil {
		return "", State{}, err
	}
	nonce, err := randomURLToken(32)
	if err != nil {
		return "", State{}, err
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		return "", State{}, err
	}
	st := State{Nonce: nonce, Verifier: verifier, Expires: time.Now().Add(10 * time.Minute)}
	if len(next) > 0 {
		st.Next = next[0]
	}
	s.mu.Lock()
	s.cleanupLocked(time.Now())
	s.states[state] = st
	s.mu.Unlock()
	return state, st, nil
}

// Take 取出並移除 state（單次使用）；不存在或過期回 false。
func (s *StateStore) Take(state string) (State, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.cleanupLocked(now)
	st, ok := s.states[state]
	if !ok {
		return State{}, false
	}
	delete(s.states, state)
	if now.After(st.Expires) {
		return State{}, false
	}
	return st, true
}

func (s *StateStore) cleanupLocked(now time.Time) {
	for k, st := range s.states {
		if now.After(st.Expires) {
			delete(s.states, k)
		}
	}
}

// NewProvider 對 IdP 做 discovery 並建立驗證器。issuer 必須與 discovery 文件一致
// （go-oidc 會驗證），缺少必要端點時回錯。
func NewProvider(ctx context.Context, cfg Config, httpClient *http.Client) (*Provider, error) {
	if !cfg.Enabled {
		return nil, ErrDisabled
	}
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.ClientID) == "" {
		return nil, errors.New("oidc: issuer 與 client_id 為必填")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	ctx = gooidc.ClientContext(ctx, httpClient)
	// 依序嘗試 issuer 候選（含尾斜線變體）；discovery 文件的 issuer 必須與候選
	// 完全一致，因此只會有一個候選成功。
	var (
		provider *gooidc.Provider
		matched  string
		firstErr error
	)
	for _, cand := range issuerCandidates(cfg.Issuer) {
		p, err := gooidc.NewProvider(ctx, cand)
		if err == nil {
			provider = p
			matched = cand
			break
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if provider == nil {
		return nil, fmt.Errorf("oidc: 無法取得 IdP 設定（%s）: %w", cfg.Issuer, firstErr)
	}
	var discovery struct {
		AuthEndpoint     string `json:"authorization_endpoint"`
		TokenEndpoint    string `json:"token_endpoint"`
		JWKSURI          string `json:"jwks_uri"`
		UserinfoEndpoint string `json:"userinfo_endpoint"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, fmt.Errorf("oidc: 解析 IdP 設定失敗: %w", err)
	}
	if discovery.AuthEndpoint == "" || discovery.TokenEndpoint == "" || discovery.JWKSURI == "" {
		return nil, errors.New("oidc: IdP 設定缺少 authorization_endpoint / token_endpoint / jwks_uri")
	}

	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	return &Provider{
		cfg:      cfg,
		provider: provider,
		issuer:   matched,
		verifier: provider.Verifier(&gooidc.Config{ClientID: cfg.ClientID}),
		oauth2: &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     provider.Endpoint(),
			RedirectURL:  cfg.RedirectURL,
			Scopes:       scopes,
		},
		jwksURI:          discovery.JWKSURI,
		tokenEndpoint:    discovery.TokenEndpoint,
		userinfoEndpoint: discovery.UserinfoEndpoint,
		httpClient:       httpClient,
	}, nil
}

// httpClient 回傳建立 Provider 時使用的 HTTP 客戶端（UserInfo 共用）。
func (p *Provider) httpClientOrDefault() *http.Client {
	if p.httpClient != nil {
		return p.httpClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// AuthorizeURL 組出帶 nonce 與 PKCE(S256) 的授權網址。
func (p *Provider) AuthorizeURL(state string, st State) string {
	challenge := pkceChallenge(st.Verifier)
	return p.oauth2.AuthCodeURL(state,
		oauth2.AccessTypeOnline,
		oauth2.SetAuthURLParam("nonce", st.Nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
}

// Exchange 以授權碼交換 token，並帶上 PKCE verifier。
func (p *Provider) Exchange(ctx context.Context, code, verifier string) (*oauth2.Token, error) {
	token, err := p.oauth2.Exchange(ctx, code,
		oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		return nil, fmt.Errorf("oidc: 授權碼交換失敗: %w", err)
	}
	return token, nil
}

// Claims 為登入者從 ID Token 取出的身分別資訊。
// EmailVerifiedPresent 記錄 ID Token 是否實際帶有 email_verified 鍵，
// 供呼叫端決定是否需要以 UserInfo 補抓（即使值為 false 或非布林也算存在）。
type Claims struct {
	Subject              string
	Email                string
	EmailVerified        bool
	EmailVerifiedPresent bool
	Username             string
}

// UserInfo 為 OIDC UserInfo 端點回傳的補充身分資訊。
type UserInfo struct {
	Subject       string
	Email         string
	EmailVerified bool
}

// VerifyIDToken 驗證簽章、iss、aud、exp 與 nonce，並取出身份資訊。
func (p *Provider) VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (*Claims, error) {
	if strings.TrimSpace(rawIDToken) == "" {
		return nil, errors.New("oidc: 回應缺少 id_token")
	}
	idToken, err := p.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("oidc: ID Token 驗證失敗: %w", err)
	}
	// OIDC 規範要求：請求帶了 nonce，ID Token 必須帶回完全相同的值。
	// 缺少 nonce 或值不符都代表此 token 不是本次授權請求的回應。
	if idToken.Nonce != nonce {
		return nil, ErrNonceMismatch
	}
	var raw map[string]any
	if err := idToken.Claims(&raw); err != nil {
		return nil, fmt.Errorf("oidc: 解析 ID Token 失敗: %w", err)
	}
	claims := &Claims{Subject: idToken.Subject}
	if v, ok := raw["email"].(string); ok {
		claims.Email = NormalizeEmail(v)
	}
	if v, present := raw["email_verified"]; present {
		// 只有 JSON 布林 true 才算已驗證；字串 "true" 等形式一律視為未驗證。
		claims.EmailVerifiedPresent = true
		if b, ok := v.(bool); ok {
			claims.EmailVerified = b
		}
	}
	claimName := strings.TrimSpace(p.cfg.UsernameClaim)
	if claimName == "" {
		claimName = "preferred_username"
	}
	if v, ok := raw[claimName].(string); ok {
		claims.Username = strings.TrimSpace(v)
	}
	if claims.Username == "" {
		if v, ok := raw["preferred_username"].(string); ok {
			claims.Username = strings.TrimSpace(v)
		}
	}
	if claims.Username == "" && claims.Email != "" {
		claims.Username = claims.Email
	}
	if claims.Username == "" {
		claims.Username = claims.Subject
	}
	return claims, nil
}

// Userinfo 以 access token 呼叫 IdP 的 UserInfo 端點補抓身份宣告。
// email_verified 嚴格要求 JSON 布林型別：字串 "true" 或缺失均視為未驗證。
func (p *Provider) Userinfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	if p.userinfoEndpoint == "" {
		return nil, errors.New("oidc: IdP 未提供 userinfo_endpoint")
	}
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("oidc: 缺少 access_token，無法取得 UserInfo")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, p.userinfoEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc: 建立 UserInfo 請求失敗: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClientOrDefault().Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: 呼叫 UserInfo 端點失敗: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: UserInfo 端點回應 HTTP %d", resp.StatusCode)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("oidc: 解析 UserInfo 失敗: %w", err)
	}
	ui := &UserInfo{}
	if v, ok := raw["sub"].(string); ok {
		ui.Subject = strings.TrimSpace(v)
	}
	if v, ok := raw["email"].(string); ok {
		ui.Email = NormalizeEmail(v)
	}
	if v, ok := raw["email_verified"].(bool); ok {
		ui.EmailVerified = v
	}
	return ui, nil
}

// EmailAllowed 依白名單判斷是否允許登入；空清單代表不限制。
func (c Config) EmailAllowed(email string) bool {
	if len(c.AllowedEmails) == 0 {
		return true
	}
	email = NormalizeEmail(email)
	for _, allowed := range c.AllowedEmails {
		if strings.ToLower(strings.TrimSpace(allowed)) == email {
			return true
		}
	}
	return false
}

// TestResult 為連線測試的結果，供設定頁顯示驗證到哪一步。
type TestResult struct {
	Issuer            string `json:"issuer"`
	AuthEndpoint      string `json:"authorization_endpoint"`
	TokenEndpoint     string `json:"token_endpoint"`
	JWKSKeys          int    `json:"jwks_keys"`
	ClientCredentials bool   `json:"client_credentials_ok"`
	Note              string `json:"note,omitempty"`
}

// TestConnection 驗證 OIDC 設定的可用性：
//  1. discovery 可達、issuer 相符、必要端點齊全
//  2. JWKS 可取得至少一把金鑰
//  3. client 憑證可用：對 token endpoint 送假授權碼，回應不得為 invalid_client /
//     unauthorized_client（收到 invalid_grant / invalid_request 代表 client 認證通過）
//
// 完整授權碼流程（瀏覽器重定向）無法在此驗證，需實際登入一次。
func TestConnection(ctx context.Context, cfg Config, httpClient *http.Client) (*TestResult, error) {
	p, err := NewProvider(ctx, cfg, httpClient)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	res := &TestResult{
		Issuer:        p.issuer,
		AuthEndpoint:  p.oauth2.Endpoint.AuthURL,
		TokenEndpoint: p.tokenEndpoint,
	}

	// 2. JWKS 可取得金鑰
	jwksCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(jwksCtx, http.MethodGet, p.jwksURI, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc: 建立 JWKS 請求失敗: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: 取得 JWKS 失敗: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: JWKS 端點回應 HTTP %d", resp.StatusCode)
	}
	var jwks struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, fmt.Errorf("oidc: JWKS 格式錯誤: %w", err)
	}
	if len(jwks.Keys) == 0 {
		return nil, errors.New("oidc: JWKS 沒有任何金鑰")
	}
	res.JWKSKeys = len(jwks.Keys)

	// 3. client 憑證：假授權碼探測
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"omniarchive-connection-test"},
		"redirect_uri":  {cfg.RedirectURL},
		"client_id":     {cfg.ClientID},
		"code_verifier": {"omniarchive-connection-test-verifier-0123456789abcdef"},
	}
	if cfg.ClientSecret != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}
	tokenCtx, cancelToken := context.WithTimeout(ctx, 15*time.Second)
	defer cancelToken()
	reqToken, err := http.NewRequestWithContext(tokenCtx, http.MethodPost, p.tokenEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("oidc: 建立 token 請求失敗: %w", err)
	}
	reqToken.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqToken.Header.Set("Accept", "application/json")
	respToken, err := httpClient.Do(reqToken)
	if err != nil {
		return nil, fmt.Errorf("oidc: 呼叫 token 端點失敗: %w", err)
	}
	defer respToken.Body.Close()
	tokenBody, _ := io.ReadAll(io.LimitReader(respToken.Body, 1<<20))
	var errResp struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(tokenBody, &errResp)
	switch errResp.Error {
	case "invalid_client", "unauthorized_client":
		return nil, fmt.Errorf("oidc: client 認證失敗（%s）：請確認 client_id 與 client_secret", errResp.Error)
	}
	// 部分 IdP 以 401 表示 client 認證失敗且不帶 error 欄位
	if respToken.StatusCode == http.StatusUnauthorized && errResp.Error == "" {
		return nil, errors.New("oidc: client 認證失敗（HTTP 401）：請確認 client_id 與 client_secret")
	}
	// 其他錯誤（invalid_grant / invalid_request）代表 client 已被 IdP 接受
	res.ClientCredentials = true
	res.Note = "已完成 discovery、JWKS 與 client 認證檢查；完整登入流程需實際以瀏覽器登入一次。"
	return res, nil
}

// pkceChallenge 計算 PKCE S256 challenge。
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// randomURLToken 產生 n 位元組的隨機值並以 base64url（無填充）編碼。
func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("oidc: 生成隨機值失敗: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
