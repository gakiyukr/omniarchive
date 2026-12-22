package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/oidc"
)

// settings 表鍵名：OIDC 與本地登入開關。這些鍵只由專用端點寫入
// （需先通過連線測試），不在通用 PUT /api/settings 的白名單內。
const (
	settingOIDCEnabled       = "auth.oidc.enabled"
	settingOIDCIssuer        = "auth.oidc.issuer"
	settingOIDCClientID      = "auth.oidc.client_id"
	settingOIDCClientSecret  = "auth.oidc.client_secret_enc"
	settingOIDCRedirectURL   = "auth.oidc.redirect_url"
	settingOIDCScopes        = "auth.oidc.scopes"
	settingOIDCUsernameClaim = "auth.oidc.username_claim"
	settingOIDCAllowedEmails = "auth.oidc.allowed_emails"
	settingLocalLogin        = "auth.local_login_enabled"
)

// oidcClient 為存取 IdP 的 HTTP 客戶端。discovery 與 token 端點皆為短請求，
// 逾時過長只會讓登入卡住。
var oidcClient = &http.Client{Timeout: 15 * time.Second}

// oidcConfig 合併 settings（Web，優先）與 config.yaml/env 得出執行期 OIDC 設定。
// 優先順序與 Telegram 憑證一致：Web 保存的值覆蓋配置檔。
func (s *Server) oidcConfig(ctx context.Context) oidc.Config {
	base := s.cfg.Auth.OIDC
	cfg := oidc.Config{
		Enabled:       base.Enabled,
		Issuer:        base.Issuer,
		ClientID:      base.ClientID,
		ClientSecret:  base.ClientSecret,
		RedirectURL:   base.RedirectURL,
		Scopes:        base.Scopes,
		UsernameClaim: base.UsernameClaim,
		AllowedEmails: base.AllowedEmails,
	}
	if v := s.settingString(ctx, settingOIDCEnabled); v != "" {
		cfg.Enabled = strings.EqualFold(v, "true")
	}
	if v := s.settingString(ctx, settingOIDCIssuer); v != "" {
		cfg.Issuer = v
	}
	if v := s.settingString(ctx, settingOIDCClientID); v != "" {
		cfg.ClientID = v
	}
	if v := s.settingString(ctx, settingOIDCRedirectURL); v != "" {
		cfg.RedirectURL = v
	}
	if v := s.settingString(ctx, settingOIDCUsernameClaim); v != "" {
		cfg.UsernameClaim = v
	}
	if list := s.settingStringList(ctx, settingOIDCScopes); len(list) > 0 {
		cfg.Scopes = list
	}
	if list := s.settingStringList(ctx, settingOIDCAllowedEmails); list != nil {
		cfg.AllowedEmails = list
	}
	if enc := s.settingString(ctx, settingOIDCClientSecret); enc != "" {
		if plain, err := crypt.DecryptBase64(s.key, enc); err == nil {
			cfg.ClientSecret = string(plain)
		} else {
			s.log.Warn("OIDC client secret 解密失敗，沿用配置檔值", "error", err)
		}
	}
	_ = oidc.Normalize(&cfg)
	return cfg
}

// settingStringList 讀取以 JSON 字串陣列保存的設定項；未設定時回 nil。
func (s *Server) settingStringList(ctx context.Context, key string) []string {
	raw := strings.TrimSpace(s.settingString(ctx, key))
	if raw == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err == nil {
		return list
	}
	// 容忍逗號分隔的舊格式
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// localLoginEnabled 回報本地管理員密碼登入是否可用。
// OIDC 未啟用時一律為 true——否則使用者完全無法登入。
func (s *Server) localLoginEnabled(ctx context.Context) bool {
	return s.localLoginEnabledFor(ctx, s.oidcConfig(ctx))
}

// localLoginEnabledFor 以已讀取的 OIDC 設定判斷本地登入，避免重複查詢 settings。
func (s *Server) localLoginEnabledFor(ctx context.Context, cfg oidc.Config) bool {
	if !cfg.Enabled {
		return true
	}
	if v := s.settingString(ctx, settingLocalLogin); v != "" {
		return strings.EqualFold(v, "true")
	}
	return s.cfg.Auth.LocalLoginEnabled
}

// oidcProviderFingerprint 產生設定指紋；指紋變更（Web 改設定）時重建 Provider。
// client secret 只取雜湊，避免明文暫存於字串。
func oidcProviderFingerprint(cfg oidc.Config) string {
	return fmt.Sprintf("%t|%s|%s|%s|%s|%v|%s|%v",
		cfg.Enabled, cfg.Issuer, cfg.ClientID, cfg.RedirectURL,
		cfg.UsernameClaim, cfg.Scopes, hashToken(cfg.ClientSecret), cfg.AllowedEmails)
}

// oidcProvider 回傳（必要時建立並快取）目前設定對應的 Provider。
// discovery 需要網路請求，因此只在設定變更或首次登入時執行。
func (s *Server) oidcProvider(ctx context.Context, cfg oidc.Config) (*oidc.Provider, error) {
	fingerprint := oidcProviderFingerprint(cfg)
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidcCached != nil && s.oidcCachedKey == fingerprint {
		return s.oidcCached, nil
	}
	provider, err := oidc.NewProvider(ctx, cfg, oidcClient)
	if err != nil {
		return nil, err
	}
	s.oidcCached = provider
	s.oidcCachedKey = fingerprint
	return provider, nil
}

// handleOIDCStatus 公開端點：登入頁據此決定顯示 SSO 按鈕或本地表單。
// 只暴露顯示所需資訊，不洩露任何憑證。
func (s *Server) handleOIDCStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.oidcConfig(r.Context())
	writeJSON(w, map[string]any{
		"enabled":             cfg.Enabled,
		"issuer":              cfg.Issuer,
		"local_login_enabled": s.localLoginEnabledFor(r.Context(), cfg),
	})
}

// oidcLoginErrorRedirect 把 OIDC 失敗原因帶回登入頁。
// 訊息經 URL 編碼；前端以純文字顯示，不解析 HTML。
func oidcLoginErrorRedirect(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/?login_error="+url.QueryEscape(msg), http.StatusFound)
}

// oidcPublicLimiter 限制公開登入端點（start/callback）的單 IP 請求頻率：
// 兩者都是無需認證的瀏覽器入口，需防止被用來灌爆 state store 或反覆觸發 discovery。
var oidcPublicLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}

// handleOIDCStart 發起授權：產生 state/nonce/PKCE 後重定向至 IdP。
func (s *Server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.oidcConfig(ctx)
	if !cfg.Enabled {
		writeError(w, http.StatusNotFound, "OIDC_DISABLED", "SSO 未啟用")
		return
	}
	if !oidcPublicLimiter.allow(s.clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "請求過於頻繁，請稍後再試")
		return
	}
	provider, err := s.oidcProvider(ctx, cfg)
	if err != nil {
		s.log.Warn("OIDC 發起失敗（IdP 不可達或設定錯誤）", "error", err)
		oidcLoginErrorRedirect(w, r, "SSO 暫時無法使用："+err.Error())
		return
	}
	state, st, err := s.stateStore().Issue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "無法建立登入狀態")
		return
	}
	http.Redirect(w, r, provider.AuthorizeURL(state, st), http.StatusFound)
}

// handleOIDCCallback 處理 IdP 回呼：驗證 state → 交換授權碼 → 驗證 ID Token
// → email 白名單 → 建立會話（auth_method='oidc'）→ 回到首頁。
// 任何失敗都以 302 帶 login_error 回登入頁（瀏覽器流程沒有 JSON 消費者）。
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	if e := strings.TrimSpace(q.Get("error")); e != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := "SSO 登入失敗：" + e
		if desc != "" {
			msg += "（" + desc + "）"
		}
		s.log.Warn("OIDC 回呼帶回錯誤", "error", e, "description", desc)
		oidcLoginErrorRedirect(w, r, msg)
		return
	}
	if !oidcPublicLimiter.allow(s.clientIP(r)) {
		oidcLoginErrorRedirect(w, r, "請求過於頻繁，請稍後再試")
		return
	}
	st, ok := s.stateStore().Take(q.Get("state"))
	if !ok {
		oidcLoginErrorRedirect(w, r, "登入狀態已失效或已使用，請重新登入")
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		oidcLoginErrorRedirect(w, r, "IdP 未回傳授權碼")
		return
	}
	cfg := s.oidcConfig(ctx)
	if !cfg.Enabled {
		oidcLoginErrorRedirect(w, r, "SSO 未啟用")
		return
	}
	provider, err := s.oidcProvider(ctx, cfg)
	if err != nil {
		s.log.Warn("OIDC 回呼失敗（IdP 設定不可用）", "error", err)
		oidcLoginErrorRedirect(w, r, "SSO 設定不可用："+err.Error())
		return
	}
	tok, err := provider.Exchange(ctx, code, st.Verifier)
	if err != nil {
		s.log.Warn("OIDC 授權碼交換失敗", "error", err)
		oidcLoginErrorRedirect(w, r, "授權碼交換失敗："+err.Error())
		return
	}
	rawIDToken, _ := tok.Extra("id_token").(string)
	claims, err := provider.VerifyIDToken(ctx, rawIDToken, st.Nonce)
	if err != nil {
		s.log.Warn("OIDC ID Token 驗證失敗", "error", err)
		msg := "身份驗證失敗"
		if errors.Is(err, oidc.ErrNonceMismatch) {
			msg = "ID Token nonce 不符，登入已拒絕"
		}
		oidcLoginErrorRedirect(w, r, msg)
		return
	}
	if !cfg.EmailAllowed(claims.Email) {
		s.log.Warn("OIDC 登入被 email 白名單拒絕", "email", claims.Email, "subject", claims.Subject)
		oidcLoginErrorRedirect(w, r, "此帳號未被允許登入（email 不在白名單）")
		return
	}

	ip := s.clientIP(r)
	token, csrf, err := s.createSession(ip, "oidc", claims.Subject, claims.Email)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "建立會話失敗")
		return
	}
	http.SetCookie(w, ptrCookie(s.sessionCookieValue(token)))
	http.SetCookie(w, ptrCookie(s.csrfCookieValue(csrf)))

	payload, _ := json.Marshal(map[string]any{
		"email": claims.Email, "subject": claims.Subject, "username": claims.Username, "ip": ip,
	})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'info', NULL, 'auth_oidc_login', ?)`,
		time.Now().UnixMilli(), string(payload))
	s.log.Info("SSO 登入成功", "email", claims.Email, "username", claims.Username, "ip", ip)
	http.Redirect(w, r, "/", http.StatusFound)
}

// oidcSettingsRequest 為測試與保存端點共用的請求格式。
// ClientSecret 留空代表沿用目前生效的 secret（前端不回顯）。
type oidcSettingsRequest struct {
	Enabled           bool     `json:"enabled"`
	Issuer            string   `json:"issuer"`
	ClientID          string   `json:"client_id"`
	ClientSecret      string   `json:"client_secret"`
	RedirectURL       string   `json:"redirect_url"`
	Scopes            []string `json:"scopes"`
	UsernameClaim     string   `json:"username_claim"`
	AllowedEmails     []string `json:"allowed_emails"`
	LocalLoginEnabled bool     `json:"local_login_enabled"`
}

// toConfig 把請求合併到目前生效的設定並正規化。
// 空 secret 沿用既有值；未啟用 SSO 時不做必填驗證（允許先存參數、稍後啟用）。
func (s *Server) oidcRequestConfig(ctx context.Context, req oidcSettingsRequest) (oidc.Config, error) {
	cfg := s.oidcConfig(ctx)
	cfg.Enabled = req.Enabled
	cfg.Issuer = strings.TrimSpace(req.Issuer)
	cfg.ClientID = strings.TrimSpace(req.ClientID)
	cfg.RedirectURL = strings.TrimSpace(req.RedirectURL)
	cfg.UsernameClaim = strings.TrimSpace(req.UsernameClaim)
	cfg.Scopes = req.Scopes
	cfg.AllowedEmails = req.AllowedEmails
	if secret := strings.TrimSpace(req.ClientSecret); secret != "" {
		cfg.ClientSecret = secret
	}
	if err := oidc.Normalize(&cfg); err != nil {
		return oidc.Config{}, errors.New(strings.TrimPrefix(err.Error(), "oidc: "))
	}
	return cfg, nil
}

// handleOIDCSettingsTest 以表單值（未保存）做連線測試，讓使用者先看到結果。
func (s *Server) handleOIDCSettingsTest(w http.ResponseWriter, r *http.Request) {
	var req oidcSettingsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	cfg, err := s.oidcRequestConfig(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if !cfg.Enabled {
		writeError(w, http.StatusBadRequest, "INVALID", "請先勾選啟用 SSO 再測試連線")
		return
	}
	res, err := oidc.TestConnection(r.Context(), cfg, oidcClient)
	if err != nil {
		writeError(w, http.StatusBadRequest, "OIDC_TEST_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "result": res})
}

// handleOIDCSettingsPut 保存 OIDC 設定：啟用時必須先通過連線測試，
// 測試失敗不寫入任何值，避免把可用環境鎖死。
func (s *Server) handleOIDCSettingsPut(w http.ResponseWriter, r *http.Request) {
	var req oidcSettingsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	ctx := r.Context()
	cfg, err := s.oidcRequestConfig(ctx, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	var testResult *oidc.TestResult
	if cfg.Enabled {
		res, terr := oidc.TestConnection(ctx, cfg, oidcClient)
		if terr != nil {
			writeError(w, http.StatusBadRequest, "OIDC_TEST_FAILED",
				"設定未保存：連線測試失敗 — "+terr.Error())
			return
		}
		testResult = res
	}

	now := time.Now().UnixMilli()
	if err := s.db.WithTx(func(tx *sql.Tx) error {
		put := func(key, value string) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				key, value, now)
			return err
		}
		boolJSON := func(b bool) string {
			if b {
				return "true"
			}
			return "false"
		}
		values := map[string]string{
			settingOIDCEnabled:       boolJSON(cfg.Enabled),
			settingOIDCIssuer:        cfg.Issuer,
			settingOIDCClientID:      cfg.ClientID,
			settingOIDCRedirectURL:   cfg.RedirectURL,
			settingOIDCUsernameClaim: cfg.UsernameClaim,
			settingLocalLogin:        boolJSON(req.LocalLoginEnabled),
		}
		scopesJSON, _ := json.Marshal(cfg.Scopes)
		values[settingOIDCScopes] = string(scopesJSON)
		emailsJSON, _ := json.Marshal(cfg.AllowedEmails)
		values[settingOIDCAllowedEmails] = string(emailsJSON)
		for k, v := range values {
			if err := put(k, mustJSONString(v)); err != nil {
				return err
			}
		}
		// secret 只在提供了新值時寫入；留空代表沿用
		if secret := strings.TrimSpace(req.ClientSecret); secret != "" {
			enc, err := crypt.EncryptBase64(s.key, []byte(secret))
			if err != nil {
				return err
			}
			if err := put(settingOIDCClientSecret, mustJSONString(enc)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "保存 OIDC 設定失敗")
		return
	}

	// 設定變更後舊 Provider（含 discovery 快取）失效
	s.oidcMu.Lock()
	s.oidcCached = nil
	s.oidcCachedKey = ""
	s.oidcMu.Unlock()

	payload, _ := json.Marshal(map[string]any{
		"enabled": cfg.Enabled, "issuer": cfg.Issuer, "client_id": cfg.ClientID,
		"local_login_enabled": req.LocalLoginEnabled, "ip": s.clientIP(r),
	})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_oidc_config_changed', ?)`,
		time.Now().UnixMilli(), string(payload))
	s.log.Warn("OIDC 設定已更新", "enabled", cfg.Enabled, "issuer", cfg.Issuer,
		"local_login_enabled", req.LocalLoginEnabled)
	writeJSON(w, map[string]any{"ok": true, "test": testResult})
}

// mustJSONString 將字串編碼為 settings 表使用的 JSON 字串值。
func mustJSONString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// oidcStatusView 為設定頁顯示的 OIDC 狀態（不含 secret）。
type oidcStatusView struct {
	Enabled           bool     `json:"enabled"`
	Issuer            string   `json:"issuer"`
	ClientID          string   `json:"client_id"`
	ClientSecretSet   bool     `json:"client_secret_set"`
	RedirectURL       string   `json:"redirect_url"`
	Scopes            []string `json:"scopes"`
	UsernameClaim     string   `json:"username_claim"`
	AllowedEmails     []string `json:"allowed_emails"`
	LocalLoginEnabled bool     `json:"local_login_enabled"`
	LocalLoginLocked  bool     `json:"local_login_locked"`
}

// oidcView 產生設定頁視圖。LocalLoginLocked 表示 OIDC 未啟用，
// 本地登入被強制開啟（開關無效果），前端據此顯示提示。
func (s *Server) oidcView(ctx context.Context) oidcStatusView {
	cfg := s.oidcConfig(ctx)
	return oidcStatusView{
		Enabled:           cfg.Enabled,
		Issuer:            cfg.Issuer,
		ClientID:          cfg.ClientID,
		ClientSecretSet:   strings.TrimSpace(cfg.ClientSecret) != "",
		RedirectURL:       cfg.RedirectURL,
		Scopes:            cfg.Scopes,
		UsernameClaim:     cfg.UsernameClaim,
		AllowedEmails:     cfg.AllowedEmails,
		LocalLoginEnabled: s.localLoginEnabledFor(ctx, cfg),
		LocalLoginLocked:  !cfg.Enabled,
	}
}

// stateStore 延遲初始化授權狀態儲存（Server 可能由測試直接構造）。
func (s *Server) stateStore() *oidc.StateStore {
	s.oidcStateMu.Lock()
	defer s.oidcStateMu.Unlock()
	if s.oidcStates == nil {
		s.oidcStates = oidc.NewStateStore()
	}
	return s.oidcStates
}
