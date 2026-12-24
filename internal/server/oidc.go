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

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// settings 表鍵名：OIDC 設定、所有者身分與應急登入。這些鍵只由專用端點寫入
// （需先通過連線測試），不在通用 PUT /api/settings 的白名單內。
// 實際鍵值定義在 internal/oidc（Web 與 CLI 共用），此處以別名保留可讀性。
const (
	settingOIDCEnabled              = oidc.SettingEnabled
	settingOIDCIssuer               = oidc.SettingIssuer
	settingOIDCClientID             = oidc.SettingClientID
	settingOIDCClientSecret         = oidc.SettingClientSecret
	settingOIDCRedirectURL          = oidc.SettingRedirectURL
	settingOIDCScopes               = oidc.SettingScopes
	settingOIDCUsernameClaim        = oidc.SettingUsernameClaim
	settingOIDCAllowedEmails        = oidc.SettingAllowedEmails
	settingOIDCRequireEmailVerified = oidc.SettingRequireEmailVerified
	settingOwnerEmail               = oidc.SettingOwnerEmail
	settingOwnerSub                 = oidc.SettingOwnerSub
	settingEmergencyToken           = oidc.SettingEmergencyToken
)

// oidcClient 為存取 IdP 的 HTTP 客戶端。discovery 與 token 端點皆為短請求，
// 逾時過長只會讓登入卡住。
var oidcClient = &http.Client{Timeout: 15 * time.Second}

// 回呼失敗時固定錯誤碼：只把代碼放進 URL，不洩露任何內部錯誤原文。
const (
	oidcErrOwnerMismatch   = "owner_mismatch"
	oidcErrEmailUnverified = "email_unverified"
	oidcErrSubMismatch     = "sub_mismatch"
	oidcErrFailed          = "oidc_failed"
)

// 授權碼交換後的身份解析與 owner_sub 比對錯誤（僅內部使用）。
var errOwnerSubMismatch = errors.New("owner_sub 與登入者 sub 不符")

// oidcConfig 合併 settings（Web，優先）與 config.yaml/env 得出執行期 OIDC 設定。
// 優先順序與 Telegram 憑證一致：Web 保存的值覆蓋配置檔。
func (s *Server) oidcConfig(ctx context.Context) oidc.Config {
	base := s.cfg.Auth.OIDC
	return oidc.LoadSettingsConfig(ctx, s.db, s.key, oidc.Config{
		Enabled:              base.Enabled,
		Issuer:               base.Issuer,
		ClientID:             base.ClientID,
		ClientSecret:         base.ClientSecret,
		RedirectURL:          base.RedirectURL,
		Scopes:               base.Scopes,
		UsernameClaim:        base.UsernameClaim,
		AllowedEmails:        base.AllowedEmails,
		OwnerEmail:           s.cfg.Auth.OwnerEmail,
		RequireEmailVerified: s.cfg.Auth.RequireEmailVerified,
	})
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

// handleOIDCStatus 公開端點：登入頁據此顯示 SSO 按鈕或未啟用提示。
// 只暴露顯示所需資訊，不洩露任何憑證。
func (s *Server) handleOIDCStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.oidcConfig(r.Context())
	writeJSON(w, map[string]any{
		"enabled": cfg.Enabled,
		"issuer":  cfg.Issuer,
	})
}

// oidcLoginErrorRedirect 把固定錯誤碼帶回登入頁（不洩露內部錯誤原文）。
func oidcLoginErrorRedirect(w http.ResponseWriter, r *http.Request, code string) {
	http.Redirect(w, r, "/?login_error="+code, http.StatusFound)
}

// oidcPublicLimiter 限制公開登入端點（start/callback/emergency）的單 IP 請求頻率：
// 皆為無需認證的瀏覽器入口，需防止被用來灌爆 state store 或暴力嘗試 token。
var oidcPublicLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}

// oidcStartPath 與 oidcCallbackPath 為不得作為 next 導回目標的登入路由，
// 避免把登入流程導回自身造成迴圈。
const (
	oidcStartPath    = "/api/auth/oidc/start"
	oidcCallbackPath = "/api/auth/oidc/callback"
)

// sanitizeNext 將 next 限制為同源相對路徑：
// 必須以單一 '/' 開頭，拒絕 '//'、反斜線（含編碼後解出的反斜線）、scheme/host、
// 控制字元，以及 /api/auth/oidc/start 與 /api/auth/oidc/callback（含帶查詢字串或尾斜線的變體）。
// 任何不合規一律回傳 '/'。
func sanitizeNext(raw string) string {
	if raw == "" || raw == "/" {
		return "/"
	}
	// 拒絕任何控制字元、空白與反斜線（原始或 URL 解碼後皆檢查）
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "/"
	}
	for _, candidate := range []string{raw, decoded} {
		if !strings.HasPrefix(candidate, "/") || strings.HasPrefix(candidate, "//") || strings.Contains(candidate, `\`) {
			return "/"
		}
		for _, r := range candidate {
			if r <= 0x20 || r == 0x7f || r == '\\' {
				return "/"
			}
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.Scheme != "" || u.User != nil {
		return "/"
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if trimmed == oidcStartPath || trimmed == oidcCallbackPath {
		return "/"
	}
	// 只保留 path 與 query（不帶 fragment）
	out := u.Path
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

// handleOIDCStart 發起授權（方案 B）：不論瀏覽器是否已有本地 session，
// 每次造訪都產生新的 state/nonce/PKCE 並 302 導向 authentik（不加 prompt=none），
// 讓在 IdP 切換帳號後點擊卡片能同步切換身分。next 經 sanitizeNext 驗證後存入 State.Next。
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
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	next := sanitizeNext(r.URL.Query().Get("next"))
	state, st, err := s.stateStore().Issue(next)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "無法建立登入狀態")
		return
	}
	http.Redirect(w, r, provider.AuthorizeURL(state, st), http.StatusFound)
}

// handleOIDCCallback 處理 IdP 回呼：驗證 state → 交換授權碼 → 驗證 ID Token
// → 必要時以 UserInfo 補抓 email/email_verified → owner_email / email_verified
// → owner_sub TOFU 鎖定 → 撤銷請求攜帶的舊本地 session → 建立全新會話（防 session fixation）
// → 302 導向經再次 sanitizeNext 驗證的 next（預設 '/'）。
// 任何失敗都以 302 帶固定錯誤碼回登入頁（瀏覽器流程沒有 JSON 消費者），
// 不將 err.Error() 原文放進 URL；詳細原因只寫伺服器日誌。
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	if e := strings.TrimSpace(q.Get("error")); e != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		s.log.Warn("OIDC 回呼帶回錯誤", "error", e, "description", desc)
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	if !oidcPublicLimiter.allow(s.clientIP(r)) {
		s.log.Warn("OIDC 回呼被限流")
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	st, ok := s.stateStore().Take(q.Get("state"))
	if !ok {
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	cfg := s.oidcConfig(ctx)
	if !cfg.Enabled {
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	provider, err := s.oidcProvider(ctx, cfg)
	if err != nil {
		s.log.Warn("OIDC 回呼失敗（IdP 設定不可用）", "error", err)
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	tok, err := provider.Exchange(ctx, code, st.Verifier)
	if err != nil {
		s.log.Warn("OIDC 授權碼交換失敗", "error", err)
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	rawIDToken, _ := tok.Extra("id_token").(string)
	claims, err := provider.VerifyIDToken(ctx, rawIDToken, st.Nonce)
	if err != nil {
		s.log.Warn("OIDC ID Token 驗證失敗", "error", err)
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}
	if claims.Subject == "" {
		s.log.Warn("OIDC ID Token 缺少 sub")
		oidcLoginErrorRedirect(w, r, oidcErrSubMismatch)
		return
	}

	// 補抓 UserInfo：ID Token 沒有 email，或要求已驗證但 ID Token 缺乏 email_verified 鍵時。
	if claims.Email == "" || (cfg.RequireEmailVerified && !claims.EmailVerifiedPresent) {
		ui, uerr := provider.Userinfo(ctx, tok.AccessToken)
		if uerr != nil {
			s.log.Warn("OIDC UserInfo 補抓失敗", "error", uerr)
			oidcLoginErrorRedirect(w, r, oidcErrFailed)
			return
		}
		if ui.Subject != claims.Subject {
			s.log.Warn("OIDC UserInfo sub 與 ID Token 不符",
				"id_token_sub", claims.Subject, "userinfo_sub", ui.Subject)
			oidcLoginErrorRedirect(w, r, oidcErrSubMismatch)
			return
		}
		if ui.Email != "" {
			claims.Email = oidc.NormalizeEmail(ui.Email)
		}
		// 嚴格採用 UserInfo 回傳的布林值；缺鍵或非布林皆為 false。
		claims.EmailVerified = ui.EmailVerified
		claims.EmailVerifiedPresent = true
	}

	// owner_email 比對（兩側皆已正規化為小寫去空白）。
	ownerEmail := oidc.NormalizeEmail(cfg.OwnerEmail)
	if claims.Email == "" || claims.Email != ownerEmail {
		s.log.Warn("OIDC 登入被拒絕（owner_email 不符）",
			"email", claims.Email, "subject", claims.Subject)
		oidcLoginErrorRedirect(w, r, oidcErrOwnerMismatch)
		return
	}
	if !cfg.EmailAllowed(claims.Email) {
		s.log.Warn("OIDC 登入被 email 白名單拒絕", "email", claims.Email, "subject", claims.Subject)
		oidcLoginErrorRedirect(w, r, oidcErrOwnerMismatch)
		return
	}
	if cfg.RequireEmailVerified && !claims.EmailVerified {
		s.log.Warn("OIDC 登入被拒絕（email 未驗證）", "email", claims.Email, "subject", claims.Subject)
		oidcLoginErrorRedirect(w, r, oidcErrEmailUnverified)
		return
	}

	// owner_sub TOFU：首次成功登入時在單一事務內鎖定 sub；之後必須完全一致。
	if err := s.bindOwnerSub(ctx, claims.Subject); err != nil {
		if errors.Is(err, errOwnerSubMismatch) {
			s.log.Warn("OIDC 登入被拒絕（owner_sub 不符）",
				"subject", claims.Subject, "email", claims.Email)
			oidcLoginErrorRedirect(w, r, oidcErrSubMismatch)
			return
		}
		s.log.Warn("OIDC owner_sub 寫入失敗", "error", err)
		oidcLoginErrorRedirect(w, r, oidcErrFailed)
		return
	}

	ip := s.clientIP(r)
	// 撤銷請求中既有的本地 session（切換帳號或防 session fixation），
	// 只影響這一個 Cookie 對應的 session，不影響其他裝置的 session。
	if c, cerr := r.Cookie(sessionCookie); cerr == nil && c.Value != "" {
		if _, rerr := s.db.ExecContext(ctx,
			`UPDATE sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`,
			time.Now().UnixMilli(), hashToken(c.Value)); rerr != nil {
			s.log.Warn("撤銷舊本地 session 失敗", "error", rerr)
		}
	}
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
	http.Redirect(w, r, sanitizeNext(st.Next), http.StatusFound)
}

// bindOwnerSub 在單一交易內完成 owner_sub 的 TOFU 檢查與寫入：
// 未鎖定時寫入此次 sub；已鎖定時要求完全相同，否則回 errOwnerSubMismatch。
func (s *Server) bindOwnerSub(ctx context.Context, subject string) error {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return errOwnerSubMismatch
	}
	return s.db.WithTx(func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", settingOwnerSub).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return putSettingTx(ctx, tx, settingOwnerSub, mustJSONString(subject), time.Now().UnixMilli())
		}
		if err != nil {
			return err
		}
		stored := decodeSettingString(raw)
		if stored == "" {
			// 空值視同未鎖定（避免舊資料留下無效列造成永久拒絕）
			return putSettingTx(ctx, tx, settingOwnerSub, mustJSONString(subject), time.Now().UnixMilli())
		}
		if stored != subject {
			return errOwnerSubMismatch
		}
		return nil
	})
}

// decodeSettingString 解析 settings 表中的字串值：支援 JSON 字串與舊裸值。
func decodeSettingString(raw string) string {
	var v string
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		return v
	}
	return strings.Trim(strings.TrimSpace(raw), `"`)
}

// oidcSettingsRequest 為測試與保存端點共用的請求格式。
// ClientSecret 留空代表沿用目前生效的 secret（前端不回顯）。
type oidcSettingsRequest struct {
	Enabled              bool     `json:"enabled"`
	Issuer               string   `json:"issuer"`
	ClientID             string   `json:"client_id"`
	ClientSecret         string   `json:"client_secret"`
	RedirectURL          string   `json:"redirect_url"`
	Scopes               []string `json:"scopes"`
	UsernameClaim        string   `json:"username_claim"`
	AllowedEmails        []string `json:"allowed_emails"`
	OwnerEmail           string   `json:"owner_email"`
	RequireEmailVerified *bool    `json:"require_email_verified"`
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
	if owner := oidc.NormalizeEmail(req.OwnerEmail); owner != "" {
		cfg.OwnerEmail = owner
	}
	if req.RequireEmailVerified != nil {
		cfg.RequireEmailVerified = *req.RequireEmailVerified
	}
	if secret := strings.TrimSpace(req.ClientSecret); secret != "" {
		cfg.ClientSecret = secret
	}
	if err := oidc.Normalize(&cfg); err != nil {
		return oidc.Config{}, errors.New(strings.TrimPrefix(err.Error(), "oidc: "))
	}
	// 即使尚未啟用 OIDC，也不允許保存明顯無效的 owner_email。
	if cfg.OwnerEmail != "" {
		if err := oidc.ValidateEmail(cfg.OwnerEmail); err != nil {
			return oidc.Config{}, errors.New("owner_email 格式無效")
		}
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

// putSettingTx 在既有事務內 upsert 一筆 settings（值為已編碼的 JSON 字串）。
func putSettingTx(ctx context.Context, tx *sql.Tx, key, value string, now int64) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, now)
	return err
}

// persistOIDCSettingsTx 在既有事務中寫入 OIDC、所有者信箱與驗證要求設定。
// secret 為空代表沿用既有值；提供新值時以 AES-256-GCM 加密存於 client_secret_enc。
func (s *Server) persistOIDCSettingsTx(ctx context.Context, tx *sql.Tx, cfg oidc.Config, secret string) error {
	now := time.Now().UnixMilli()
	put := func(key, value string) error { return putSettingTx(ctx, tx, key, value, now) }
	boolJSON := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	values := map[string]string{
		settingOIDCEnabled:              boolJSON(cfg.Enabled),
		settingOIDCIssuer:               mustJSONString(cfg.Issuer),
		settingOIDCClientID:             mustJSONString(cfg.ClientID),
		settingOIDCRedirectURL:          mustJSONString(cfg.RedirectURL),
		settingOIDCUsernameClaim:        mustJSONString(cfg.UsernameClaim),
		settingOIDCRequireEmailVerified: boolJSON(cfg.RequireEmailVerified),
		settingOwnerEmail:               mustJSONString(oidc.NormalizeEmail(cfg.OwnerEmail)),
	}
	scopesJSON, _ := json.Marshal(cfg.Scopes)
	values[settingOIDCScopes] = mustJSONString(string(scopesJSON))
	emailsJSON, _ := json.Marshal(cfg.AllowedEmails)
	values[settingOIDCAllowedEmails] = mustJSONString(string(emailsJSON))
	for k, v := range values {
		if err := put(k, v); err != nil {
			return err
		}
	}
	if secret = strings.TrimSpace(secret); secret != "" {
		enc, err := crypt.EncryptBase64(s.key, []byte(secret))
		if err != nil {
			return err
		}
		if err := put(settingOIDCClientSecret, mustJSONString(enc)); err != nil {
			return err
		}
	}
	return nil
}

// persistOIDCSettings 在單一事務中寫入 OIDC 設定（Web 設定頁使用）。
func (s *Server) persistOIDCSettings(ctx context.Context, cfg oidc.Config, secret string) error {
	return s.db.WithTx(func(tx *sql.Tx) error {
		return s.persistOIDCSettingsTx(ctx, tx, cfg, secret)
	})
}

// invalidateOIDCProvider 讓設定變更後舊 Provider（含 discovery 快取）失效。
func (s *Server) invalidateOIDCProvider() {
	s.oidcMu.Lock()
	s.oidcCached = nil
	s.oidcCachedKey = ""
	s.oidcMu.Unlock()
}

// clearOwnerSub 清除 owner_sub 鎖定並記錄 warn 審計事件。
func (s *Server) clearOwnerSub(ctx context.Context, tx *sql.Tx, reason, ip string) error {
	if tx != nil {
		if _, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", settingOwnerSub); err != nil {
			return err
		}
	} else if _, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", settingOwnerSub); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"reason": reason, "ip": ip})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_owner_sub_cleared', ?)`,
		time.Now().UnixMilli(), string(payload))
	return nil
}

// handleOwnerSubReset 允許已登入管理員手動清除 owner_sub 鎖定（需 CSRF）。
func (s *Server) handleOwnerSubReset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.clearOwnerSub(ctx, nil, "manual_reset", s.clientIP(r)); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "清除 owner_sub 失敗")
		return
	}
	s.log.Warn("owner_sub 已由管理員手動清除", "ip", s.clientIP(r))
	writeJSON(w, map[string]any{"ok": true})
}

// handleOIDCSettingsPut 保存 OIDC 設定：啟用時必須先通過連線測試，
// 測試失敗不寫入任何值，避免把可用環境鎖死。
// 若正規化後的 owner_email 發生變更，自動清空 owner_sub 鎖定並記錄 warn 事件。
func (s *Server) handleOIDCSettingsPut(w http.ResponseWriter, r *http.Request) {
	var req oidcSettingsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	ctx := r.Context()
	prev := s.oidcConfig(ctx)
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

	ownerEmailChanged := oidc.NormalizeEmail(prev.OwnerEmail) != oidc.NormalizeEmail(cfg.OwnerEmail)
	if err := s.db.WithTx(func(tx *sql.Tx) error {
		if err := s.persistOIDCSettingsTx(ctx, tx, cfg, req.ClientSecret); err != nil {
			return err
		}
		if ownerEmailChanged {
			if _, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", settingOwnerSub); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "保存 OIDC 設定失敗")
		return
	}
	s.invalidateOIDCProvider()

	now := time.Now().UnixMilli()
	if ownerEmailChanged {
		payload, _ := json.Marshal(map[string]any{
			"old_owner_email": prev.OwnerEmail, "new_owner_email": oidc.NormalizeEmail(cfg.OwnerEmail),
			"ip": s.clientIP(r),
		})
		_, _ = s.db.ExecContext(ctx,
			`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_owner_email_changed', ?)`,
			now, string(payload))
	}
	payload, _ := json.Marshal(map[string]any{
		"enabled": cfg.Enabled, "issuer": cfg.Issuer, "client_id": cfg.ClientID,
		"owner_email": cfg.OwnerEmail, "require_email_verified": cfg.RequireEmailVerified,
		"owner_sub_cleared": ownerEmailChanged, "ip": s.clientIP(r),
	})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_oidc_config_changed', ?)`,
		now, string(payload))
	s.log.Warn("OIDC 設定已更新", "enabled", cfg.Enabled, "issuer", cfg.Issuer,
		"owner_email", cfg.OwnerEmail, "owner_sub_cleared", ownerEmailChanged)
	writeJSON(w, map[string]any{"ok": true, "test": testResult})
}

// mustJSONString 將字串編碼為 settings 表使用的 JSON 字串值。
func mustJSONString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// oidcStatusView 為設定頁顯示的 OIDC 狀態（不含 secret）。
type oidcStatusView struct {
	Enabled         bool     `json:"enabled"`
	Issuer          string   `json:"issuer"`
	ClientID        string   `json:"client_id"`
	ClientSecretSet bool     `json:"client_secret_set"`
	RedirectURL     string   `json:"redirect_url"`
	Scopes          []string `json:"scopes"`
	UsernameClaim   string   `json:"username_claim"`
	AllowedEmails   []string `json:"allowed_emails"`
}

// oidcView 產生設定頁視圖。
func (s *Server) oidcView(ctx context.Context) oidcStatusView {
	return s.oidcViewFor(ctx, s.oidcConfig(ctx))
}

// oidcViewFor 以已讀取的設定產生設定頁視圖，避免重複查詢 settings。
func (s *Server) oidcViewFor(_ context.Context, cfg oidc.Config) oidcStatusView {
	return oidcStatusView{
		Enabled:         cfg.Enabled,
		Issuer:          cfg.Issuer,
		ClientID:        cfg.ClientID,
		ClientSecretSet: strings.TrimSpace(cfg.ClientSecret) != "",
		RedirectURL:     cfg.RedirectURL,
		Scopes:          cfg.Scopes,
		UsernameClaim:   cfg.UsernameClaim,
		AllowedEmails:   cfg.AllowedEmails,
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
