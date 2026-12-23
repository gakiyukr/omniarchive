package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// sessionRecord 為會話的資料庫表示（token 只存 SHA-256 雜湊）。
type sessionRecord struct {
	ID         int64
	TokenHash  string
	CSRFToken  string
	ExpiresAt  int64
	RevokedAt  sql.NullInt64
	AuthMethod string
	Subject    sql.NullString
	Email      sql.NullString
}

// hashToken 計算會話 token 的 SHA-256 hex（明文 token 永不入庫）。
func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// randomToken 生成 256-bit 隨機 token（hex 編碼）。
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// createSession 建立會話：生成 token 與 CSRF token，DB 存雜湊。
// authMethod 記錄身份來源（oidc/emergency）；會話一併保存 IdP 的 sub 與 email。
// 回傳 (明文 token, csrf token)。
func (s *Server) createSession(ip, authMethod, subject, email string) (string, string, error) {
	return s.createSessionTTL(ip, authMethod, subject, email,
		time.Duration(s.cfg.Auth.SessionMaxHours)*time.Hour)
}

// createSessionTTL 與 createSession 相同，但可指定會話效期（應急登入為短效期）。
func (s *Server) createSessionTTL(ip, authMethod, subject, email string, ttl time.Duration) (string, string, error) {
	token, err := randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(authMethod) == "" {
		authMethod = "oidc"
	}
	if ttl <= 0 {
		ttl = time.Duration(s.cfg.Auth.SessionMaxHours) * time.Hour
	}
	now := time.Now()
	_, err = s.db.Exec(`INSERT INTO sessions
		(token_hash, csrf_token, created_ip, created_at, last_seen_at, expires_at, auth_method, subject, email)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))`,
		hashToken(token), csrf, ip, now.UnixMilli(), now.UnixMilli(),
		now.Add(ttl).UnixMilli(),
		authMethod, strings.TrimSpace(subject), oidc.NormalizeEmail(email))
	if err != nil {
		return "", "", err
	}
	return token, csrf, nil
}

// lookupSession 依 Cookie 中的明文 token 查會話（校驗撤銷/過期/滑動過期）。
func (s *Server) lookupSession(r *http.Request) (*sessionRecord, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, err
	}
	var rec sessionRecord
	var lastSeen sql.NullInt64
	err = s.db.QueryRow(`SELECT token_hash, csrf_token, expires_at, revoked_at, last_seen_at,
		auth_method, subject, email
		FROM sessions WHERE token_hash = ?`, hashToken(c.Value)).
		Scan(&rec.TokenHash, &rec.CSRFToken, &rec.ExpiresAt, &rec.RevokedAt, &lastSeen,
			&rec.AuthMethod, &rec.Subject, &rec.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("session not found")
	}
	if err != nil {
		return nil, err
	}
	if rec.RevokedAt.Valid {
		return nil, errors.New("session revoked")
	}
	now := time.Now().UnixMilli()
	if now > rec.ExpiresAt {
		return nil, errors.New("session expired")
	}
	// 滑動過期：閒置超過 idle_max_minutes 即失效
	if lastSeen.Valid && lastSeen.Int64 > 0 &&
		now-lastSeen.Int64 > int64(s.cfg.Auth.IdleMaxMinutes)*60*1000 {
		return nil, errors.New("session idle expired")
	}
	// 更新活躍時間（滑動過期依據）
	_, _ = s.db.Exec("UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?", now, rec.TokenHash)
	return &rec, nil
}

// revokeSession 登出撤銷（伺服器端；Cookie 即使被複製也立即失效）。
func (s *Server) revokeSession(r *http.Request) error {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	_, err = s.db.Exec("UPDATE sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL",
		time.Now().UnixMilli(), hashToken(c.Value))
	return err
}

// revokeAllSessions 撤銷全部未過期會話（logout_all）。
func (s *Server) revokeAllSessions() error {
	_, err := s.db.Exec("UPDATE sessions SET revoked_at = ? WHERE revoked_at IS NULL",
		time.Now().UnixMilli())
	return err
}

// requireAuth 認證中間件：無效/過期/撤銷會話一律 401（相同回應，不洩露細節）。
func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.lookupSession(r); err != nil {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未認證或會話已失效")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAuthCSRF 認證 + CSRF 雙重驗證中間件（狀態變更請求）：
// 1. SameSite=Strict Cookie（瀏覽器層隔離）；
// 2. X-CSRF-Token 與會話綁定值比對（伺服器層同步器 token）。
func (s *Server) requireAuthCSRF(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec, err := s.lookupSession(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未認證或會話已失效")
			return
		}
		token := r.Header.Get(csrfHeader)
		if token == "" || !constantTimeEqual(token, rec.CSRFToken) {
			writeError(w, http.StatusForbidden, "CSRF", "CSRF 驗證失敗")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP 提取來源 IP（登入限流的鍵）。
//
// 只有明確設定 Server.TLS（部署在 TLS 反向代理之後）時才信任 X-Forwarded-For：
// 直連 HTTP 時該標頭任何人都能偽造，攻擊者每次換一個 IP 即可繞過登入鎖定、
// 無限暴力破解管理員密碼。反代部署時取最右端（最後一段）非空 IP，即反代
// 自身附加的直連來源位址，避免客戶端在標頭最左側注入偽造 IP 繞過限流。
//
// RemoteAddr 需剝離埠號，否則每次連線埠不同會使限流鍵失效。
func (s *Server) clientIP(r *http.Request) string {
	if s != nil && s.cfg != nil && s.cfg.Server.TLS {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			parts := strings.Split(fwd, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := strings.TrimSpace(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// sessionCookieValue 構建登入成功回應的 Set-Cookie。
// Secure 標記：僅在 TLS 反代部署（cfg.Server.TLS）時加入；
// 預設本機 HTTP（127.0.0.1）不設（設了瀏覽器不回傳，本機無法登入）。
func (s *Server) sessionCookieValue(token string) http.Cookie {
	return s.sessionCookieValueTTL(token, s.cfg.Auth.SessionMaxHours*3600)
}

// sessionCookieValueTTL 以指定 MaxAge（秒）構建會話 Cookie，供短效期應急會話使用。
func (s *Server) sessionCookieValueTTL(token string, maxAge int) http.Cookie {
	return http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.cfg.Server.TLS,
		MaxAge:   maxAge,
	}
}

// csrfCookieValue 為前端可讀的 CSRF cookie（雙重驗證提交用）。
func (s *Server) csrfCookieValue(csrf string) http.Cookie {
	return s.csrfCookieValueTTL(csrf, s.cfg.Auth.SessionMaxHours*3600)
}

// csrfCookieValueTTL 以指定 MaxAge（秒）構建 CSRF Cookie。
func (s *Server) csrfCookieValueTTL(csrf string, maxAge int) http.Cookie {
	return http.Cookie{
		Name:     csrfCookie,
		Value:    csrf,
		Path:     "/",
		HttpOnly: false, // 前端 JS 需讀取以放入 X-CSRF-Token
		SameSite: http.SameSiteStrictMode,
		Secure:   s.cfg.Server.TLS,
		MaxAge:   maxAge,
	}
}

// handleLocalLoginRemoved 對已移除的本地密碼端點回固定 404，避免前景誤落到 SPA。
// 網頁僅接受 OIDC SSO；應急入口為 POST /api/auth/emergency。
func (s *Server) handleLocalLoginRemoved(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "LOCAL_LOGIN_DISABLED", "本地密碼登入已移除，請使用 SSO 登入")
}

// setupLimiter 限制未初始化期間 OOBE 端點的單 IP 請求頻率。
var setupLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}

// setupCompletedSetting 為 OOBE 完成旗標：一旦寫入 true，OOBE 端點永久廢棄，
// 避免 OOBE 成為永久攻擊面。
const setupCompletedSetting = "auth.setup_completed"

// setupOpen 回報 OOBE 端點是否仍開放：僅在 OIDC 未啟用且未完成過 OOBE 時開放。
// OIDC 已啟用時 SSO 登入即為管理員，OOBE 視為已廢棄。
func (s *Server) setupOpen(ctx context.Context) bool {
	if s.oidcConfig(ctx).Enabled {
		return false
	}
	return !strings.EqualFold(s.settingString(ctx, setupCompletedSetting), "true")
}

// handleSetupStatus 回報是否仍處於 OOBE（公開端點；前端據此顯示首次設定頁）。
// OOBE 完成後端點永久廢棄（404）；前端將 404 視為已初始化。
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.setupOpen(ctx) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "OOBE 端點已停用")
		return
	}
	writeJSON(w, map[string]any{
		"initialized":  false,
		"oidc_enabled": s.oidcConfig(ctx).Enabled,
	})
}

// handleSetup 完成首次設定（純 SSO）：必須提供合法 owner_email 與通過連線測試的
// OIDC 設定，全部寫入成功後才在同一事務標記 OOBE 完成旗標，避免半套設定鎖死。
// 不建立任何本地密碼或會話；完成後導回登入頁以 SSO 登入。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !setupLimiter.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "請求過於頻繁，請稍後再試")
		return
	}
	ctx := r.Context()
	if !s.setupOpen(ctx) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "OOBE 端點已停用")
		return
	}
	var req struct {
		OwnerEmail           string               `json:"owner_email"`
		RequireEmailVerified *bool                `json:"require_email_verified"`
		OIDC                 *oidcSettingsRequest `json:"oidc"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	ownerEmail := oidc.NormalizeEmail(req.OwnerEmail)
	if err := oidc.ValidateEmail(ownerEmail); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請填寫合法的 owner_email")
		return
	}
	if req.OIDC == nil || !req.OIDC.Enabled {
		writeError(w, http.StatusBadRequest, "INVALID", "首次設定必須啟用 OIDC SSO")
		return
	}
	requireVerified := true
	if req.RequireEmailVerified != nil {
		requireVerified = *req.RequireEmailVerified
	}
	oidcReq := *req.OIDC
	oidcReq.OwnerEmail = ownerEmail
	oidcReq.RequireEmailVerified = &requireVerified
	cfg, err := s.oidcRequestConfig(ctx, oidcReq)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if _, terr := oidc.TestConnection(ctx, cfg, oidcClient); terr != nil {
		writeError(w, http.StatusBadRequest, "OIDC_TEST_FAILED",
			"未完成初始化：SSO 連線測試失敗 — "+terr.Error())
		return
	}
	if err := s.db.WithTx(func(tx *sql.Tx) error {
		if err := s.persistOIDCSettingsTx(ctx, tx, cfg, oidcReq.ClientSecret); err != nil {
			return err
		}
		return putSettingTx(ctx, tx, setupCompletedSetting, mustJSONString("true"), time.Now().UnixMilli())
	}); err != nil {
		s.log.Warn("OOBE 寫入設定失敗", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "寫入 SSO 設定失敗")
		return
	}
	s.invalidateOIDCProvider()

	payload, _ := json.Marshal(map[string]any{
		"enabled": cfg.Enabled, "issuer": cfg.Issuer, "client_id": cfg.ClientID,
		"owner_email": cfg.OwnerEmail, "ip": ip, "source": "oobe",
	})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_oidc_config_changed', ?)`,
		time.Now().UnixMilli(), string(payload))
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_setup_completed', ?)`,
		time.Now().UnixMilli(), string(payload))
	s.log.Warn("OOBE 完成 SSO 初始化", "issuer", cfg.Issuer, "owner_email", cfg.OwnerEmail, "ip", ip)
	writeJSON(w, map[string]any{"ok": true})
}

// handleSetupOIDCTest 在 OOBE 期間以表單值（未保存）測試 OIDC 設定。
// 公開端點，僅未初始化且 OOBE 仍開放時可用；與 setup 共用 setupLimiter 限流。
func (s *Server) handleSetupOIDCTest(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !setupLimiter.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "請求過於頻繁，請稍後再試")
		return
	}
	ctx := r.Context()
	if !s.setupOpen(ctx) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "OOBE 端點已停用")
		return
	}
	var req oidcSettingsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	cfg, err := s.oidcRequestConfig(ctx, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if !cfg.Enabled {
		writeError(w, http.StatusBadRequest, "INVALID", "請先勾選啟用 SSO 再測試連線")
		return
	}
	res, err := oidc.TestConnection(ctx, cfg, oidcClient)
	if err != nil {
		writeError(w, http.StatusBadRequest, "OIDC_TEST_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "result": res})
}

// constantTimeEqual 恆定時間字串比對（防時序側信道）。
func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

// handleLogout 登出（伺服器端撤銷 + 清除 Cookie）。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.revokeSession(r); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "撤銷會話失敗")
		return
	}
	http.SetCookie(w, ptrCookie(expiredCookie(sessionCookie)))
	http.SetCookie(w, ptrCookie(expiredCookie(csrfCookie)))
	writeJSON(w, map[string]any{"ok": true})
}

// handleLogoutAll 撤銷全部會話。
func (s *Server) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	if err := s.revokeAllSessions(); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "撤銷會話失敗")
		return
	}
	http.SetCookie(w, ptrCookie(expiredCookie(sessionCookie)))
	http.SetCookie(w, ptrCookie(expiredCookie(csrfCookie)))
	writeJSON(w, map[string]any{"ok": true})
}

// handleSessionInfo 查詢當前會話（前端刷新 CSRF 與過期資訊用）。
func (s *Server) handleSessionInfo(w http.ResponseWriter, r *http.Request) {
	rec, err := s.lookupSession(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "會話無效")
		return
	}
	writeJSON(w, map[string]any{
		"csrf_token":  rec.CSRFToken,
		"expires_at":  rec.ExpiresAt,
		"csrf_cookie": csrfCookie,
		"auth_method": rec.AuthMethod,
		"email":       rec.Email.String,
	})
}

// expiredCookie 產生清除 Cookie 的 Set-Cookie。
func expiredCookie(name string) http.Cookie {
	return http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		HttpOnly: name == sessionCookie,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	}
}

// cleanupExpiredSessions 清理過期/撤銷會話與過期登入嘗試紀錄（調度週期呼叫）。
func (s *Server) cleanupExpiredSessions(ctx context.Context) {
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions
		WHERE expires_at < ? OR (revoked_at IS NOT NULL AND revoked_at < ?)`,
		time.Now().UnixMilli(), cutoff)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Warn("清理過期會話失敗", "error", err)
	}
	if _, aerr := s.db.ExecContext(ctx, `DELETE FROM auth_attempts WHERE attempted_at < ?`, cutoff); aerr != nil && !errors.Is(aerr, sql.ErrNoRows) {
		s.log.Warn("清理過期登入嘗試紀錄失敗", "error", aerr)
	}
}

// CleanupSessions 清理過期/撤銷會話（供調度週期呼叫）。
func (s *Server) CleanupSessions(ctx context.Context) {
	s.cleanupExpiredSessions(ctx)
}

// tgSessionExists 回傳本地加密 session 檔是否存在（Telegram 登入狀態）。
func (s *Server) tgSessionExists() bool {
	_, err := os.Stat(s.cfg.Paths.Session)
	return err == nil
}
