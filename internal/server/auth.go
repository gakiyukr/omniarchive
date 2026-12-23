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

	"github.com/gakiyukr/omniarchive/internal/adminauth"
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

// loginAttemptContext 為登入限流檢查結果。
type loginAttempt struct {
	locked bool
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

// loginLocked 只讀判定 (IP, username) 是否處於鎖定期；鎖定期間不寫入新記錄。
func (s *Server) loginLocked(ctx context.Context, ip, username string) (bool, error) {
	now := time.Now().UnixMilli()
	windowStart := now - int64(s.cfg.Auth.LockoutMinutes)*int64(time.Minute/time.Millisecond)
	var failures int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_attempts
		WHERE ip = ? AND username = ? AND ok = 0 AND attempted_at > ?`,
		ip, username, windowStart).Scan(&failures)
	if err != nil {
		return false, err
	}
	return failures >= s.cfg.Auth.MaxLoginFailures, nil
}

// discountLoginAttempt 以「先記帳、再判定」的順序登記一次登入嘗試，並回報該組合是否已鎖定。
// 檢查與記錄若分離（先 COUNT、比對密碼後才 INSERT），並發請求會全部通過鎖定檢查，
// 使「N 次失敗即鎖」形同虛設；此處在單一事務內先 INSERT 再 COUNT，
// 序列化後第 N+1 個請求必然看到自己的失敗記錄。attempt 為本次嘗試的 ok 值。
func (s *Server) discountLoginAttempt(ctx context.Context, ip, username string, ok bool) (bool, error) {
	now := time.Now().UnixMilli()
	windowStart := now - int64(s.cfg.Auth.LockoutMinutes)*int64(time.Minute/time.Millisecond)
	var locked bool
	err := s.db.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_attempts (ip, username, ok, attempted_at)
			VALUES (?, ?, ?, ?)`, ip, username, boolToInt(ok), now); err != nil {
			return err
		}
		if ok {
			// 成功登入清零該組合失敗計數（防誤鎖）
			_, err := tx.ExecContext(ctx,
				"DELETE FROM auth_attempts WHERE ip = ? AND username = ? AND ok = 0", ip, username)
			return err
		}
		var failures int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_attempts
			WHERE ip = ? AND username = ? AND ok = 0 AND attempted_at > ?`,
			ip, username, windowStart).Scan(&failures); err != nil {
			return err
		}
		locked = failures >= s.cfg.Auth.MaxLoginFailures
		return nil
	})
	return locked, err
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// createSession 建立會話：生成 token 與 CSRF token，DB 存雜湊。
// authMethod 記錄身份來源（local/oidc）；OIDC 會話一併保存 IdP 的 sub 與 email。
// 回傳 (明文 token, csrf token)。
func (s *Server) createSession(ip, authMethod, subject, email string) (string, string, error) {
	token, err := randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(authMethod) == "" {
		authMethod = "local"
	}
	now := time.Now()
	_, err = s.db.Exec(`INSERT INTO sessions
		(token_hash, csrf_token, created_ip, created_at, last_seen_at, expires_at, auth_method, subject, email)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))`,
		hashToken(token), csrf, ip, now.UnixMilli(), now.UnixMilli(),
		now.Add(time.Duration(s.cfg.Auth.SessionMaxHours)*time.Hour).UnixMilli(),
		authMethod, strings.TrimSpace(subject), strings.TrimSpace(email))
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
	return http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.cfg.Server.TLS,
		MaxAge:   s.cfg.Auth.SessionMaxHours * 3600,
	}
}

// csrfCookieValue 為前端可讀的 CSRF cookie（雙重驗證提交用）。
func (s *Server) csrfCookieValue(csrf string) http.Cookie {
	return http.Cookie{
		Name:     csrfCookie,
		Value:    csrf,
		Path:     "/",
		HttpOnly: false, // 前端 JS 需讀取以放入 X-CSRF-Token
		SameSite: http.SameSiteStrictMode,
		Secure:   s.cfg.Server.TLS,
		MaxAge:   s.cfg.Auth.SessionMaxHours * 3600,
	}
}

// handleLogin 登入：限流檢查 → 恆定時間密碼比對 → 發放會話。
// 鎖定與密碼錯誤回應一致（401），不透露帳號是否存在。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = s.cfg.Auth.Username
	}

	// 本地登入開關：OIDC 啟用且未開啟本地登入時，密碼登入一律拒絕。
	// OIDC 未啟用時此檢查自動放行（否則完全無法登入）。
	if !s.localLoginEnabled(r.Context()) {
		writeError(w, http.StatusForbidden, "LOCAL_LOGIN_DISABLED",
			"本地密碼登入已停用，請使用 SSO 登入")
		return
	}

	ip := s.clientIP(r)
	start := time.Now()

	// 先確認是否已鎖定（不記帳，避免鎖定期間被持續請求延長視窗或撐爆表）
	locked, err := s.loginLocked(r.Context(), ip, username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
		return
	}
	if locked {
		time.Sleep(time.Until(start.Add(200 * time.Millisecond)))
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "認證失敗")
		return
	}
	// 帳號與密碼皆來自 adminauth（settings 表的雜湊）；未初始化時一律失敗，
	// 使用者需先完成 OOBE 或於伺服器執行 `omniarchive admin init`。
	if !adminauth.Initialized(r.Context(), s.db) ||
		username != adminauth.Username(r.Context(), s.db) ||
		!adminauth.Verify(r.Context(), s.db, req.Password) {
		// 失敗先記帳（同一事務內 INSERT 後再 COUNT）：並發請求不會全部通過鎖定檢查
		if _, err := s.discountLoginAttempt(r.Context(), ip, username, false); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
			return
		}
		// 恆定時間回應：無論鎖定/帳號錯/密碼錯，耗時與回應一致
		time.Sleep(time.Until(start.Add(200 * time.Millisecond)))
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "認證失敗")
		return
	}

	// 密碼正確：記成功並清零該組合失敗計數（同一事務，避免與並發失敗計數競態）
	if _, err := s.discountLoginAttempt(r.Context(), ip, username, true); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
		return
	}
	token, csrf, err := s.createSession(ip, "local", username, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "建立會話失敗")
		return
	}

	// 撤銷該來源舊會話？不——多裝置並存允許；logout_all 供主動全撤
	http.SetCookie(w, ptrCookie(s.sessionCookieValue(token)))
	http.SetCookie(w, ptrCookie(s.csrfCookieValue(csrf)))
	writeJSON(w, map[string]any{
		"csrf_token":  csrf,
		"expires_in":  s.cfg.Auth.SessionMaxHours * 3600,
		"csrf_cookie": csrfCookie,
	})
}

// handleChangePassword 修改管理員密碼：驗證當前密碼 → 加密寫入 settings →
// 撤銷其他會話（保留當前）→ 清除舊明文密碼檔 → 寫審計事件。
// 路由掛 requireAuthCSRF，因此呼叫端必須已登入且帶有效 CSRF token。
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	ctx := r.Context()
	ip := s.clientIP(r)
	username := adminauth.Username(ctx, s.db)
	start := time.Now()

	// 當前密碼錯誤與登入失敗同樣記入限流：此端點需要已登入，但若攻擊者拿到
	// 一個有效會話，仍不應能在這裡無限次猜測當前密碼。
	if !adminauth.Verify(ctx, s.db, req.CurrentPassword) {
		if _, err := s.discountLoginAttempt(ctx, ip, username, false); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
			return
		}
		time.Sleep(time.Until(start.Add(200 * time.Millisecond)))
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "當前密碼不正確")
		return
	}

	newPw := req.NewPassword
	if err := adminauth.ValidatePassword(newPw); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", strings.TrimPrefix(err.Error(), "adminauth: "))
		return
	}
	// 控制字元的檢查已含在 ValidatePassword 內
	if constantTimeEqual(newPw, req.CurrentPassword) {
		writeError(w, http.StatusBadRequest, "INVALID", "新密碼不可與當前密碼相同")
		return
	}

	// 只更新密碼雜湊（PBKDF2，每次重新加鹽）並清除舊的 AES 密文鍵。
	if err := adminauth.SetPassword(ctx, s.db, newPw); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "寫入新密碼失敗")
		return
	}

	// 撤銷其他會話（保留當前）：requireAuthCSRF 已確認 Cookie 有效。
	var keepHash string
	if c, cerr := r.Cookie(sessionCookie); cerr == nil {
		keepHash = hashToken(c.Value)
	}
	now := time.Now().UnixMilli()
	revoked := int64(0)
	if res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ? WHERE revoked_at IS NULL AND token_hash <> ?`,
		now, keepHash); err == nil {
		revoked, _ = res.RowsAffected()
	}
	payload, _ := json.Marshal(map[string]any{"revoked_sessions": revoked, "ip": ip})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_password_changed', ?)`,
		now, string(payload))

	s.log.Warn("管理員密碼已變更", "ip", ip, "revoked_sessions", revoked)
	writeJSON(w, map[string]any{"ok": true, "revoked_sessions": revoked})
}

// setupLimiter 限制未初始化期間 OOBE 端點的單 IP 請求頻率。
var setupLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}

// setupCompletedSetting 為 OOBE 完成旗標：一旦寫入 true，OOBE 端點永久廢棄，
// 即使本地憑證雜湊日後被移除也不重新開放（避免 OOBE 成為永久攻擊面）。
const setupCompletedSetting = "auth.setup_completed"

// setupOpen 回報 OOBE 端點是否仍開放：僅在尚未初始化、OIDC 未啟用
// 且未完成過 OOBE 時開放。OIDC 已啟用時 SSO 登入即為管理員，OOBE 視為已廢棄。
func (s *Server) setupOpen(ctx context.Context) bool {
	if adminauth.Initialized(ctx, s.db) {
		return false
	}
	if s.oidcConfig(ctx).Enabled {
		return false
	}
	return !strings.EqualFold(s.settingString(ctx, setupCompletedSetting), "true")
}

// handleSetupStatus 回報是否已完成管理員初始化（公開端點；前端據此顯示 OOBE）。
// OIDC 已啟用時前端跳過 OOBE（本地憑證可在需要救援時再由 CLI 設定）。
// OOBE 完成後端點永久廢棄（404）；前端將 404 視為已初始化。
// 只暴露布林與建議使用者名稱，不洩露任何憑證狀態細節。
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.setupOpen(ctx) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "OOBE 端點已停用")
		return
	}
	suggested := strings.TrimSpace(s.cfg.Auth.Username)
	if suggested == "" {
		suggested = "admin"
	}
	oidcCfg := s.oidcConfig(ctx)
	writeJSON(w, map[string]any{
		"initialized":         false,
		"suggested_username":  suggested,
		"oidc_enabled":        oidcCfg.Enabled,
		"local_login_enabled": s.localLoginEnabledFor(ctx, oidcCfg),
	})
}

// handleSetup 完成首次初始化：設定管理員使用者名稱與密碼（可選一併設定 SSO），
// 並直接建立會話，讓使用者完成 OOBE 後無需再登入一次。
// 僅在未初始化時可用；完成後 OOBE 端點永久廢棄（404），重設需在伺服器上執行
// `omniarchive admin reset-password`。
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
		Username string               `json:"username"`
		Password string               `json:"password"`
		OIDC     *oidcSettingsRequest `json:"oidc"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	// OOBE 可選一併設定 SSO：先驗證並測試連線，失敗不初始化任何憑證
	var oidcCfg oidc.Config
	if req.OIDC != nil {
		cfg, err := s.oidcRequestConfig(ctx, *req.OIDC)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", err.Error())
			return
		}
		if cfg.Enabled {
			if _, terr := oidc.TestConnection(ctx, cfg, oidcClient); terr != nil {
				writeError(w, http.StatusBadRequest, "OIDC_TEST_FAILED",
					"未完成初始化：SSO 連線測試失敗 — "+terr.Error())
				return
			}
		}
		oidcCfg = cfg
	}

	if err := adminauth.Initialize(ctx, s.db, req.Username, req.Password); err != nil {
		switch {
		case errors.Is(err, adminauth.ErrAlreadyInitialized):
			writeError(w, http.StatusNotFound, "NOT_FOUND", "OOBE 端點已停用")
		case errors.Is(err, adminauth.ErrInvalidCredentials):
			writeError(w, http.StatusBadRequest, "INVALID", strings.TrimPrefix(err.Error(), "adminauth: "))
		default:
			writeError(w, http.StatusInternalServerError, "INTERNAL", "初始化失敗")
		}
		return
	}

	// 可選 SSO 設定：初始化成功後寫入（與 Web 設定頁共用同一保存函式）
	if req.OIDC != nil {
		if err := s.persistOIDCSettings(ctx, oidcCfg, req.OIDC.LocalLoginEnabled, req.OIDC.ClientSecret); err != nil {
			s.log.Warn("OOBE 寫入 OIDC 設定失敗", "error", err)
			writeError(w, http.StatusInternalServerError, "INTERNAL", "寫入 SSO 設定失敗")
			return
		}
		s.invalidateOIDCProvider()
		payload, _ := json.Marshal(map[string]any{
			"enabled": oidcCfg.Enabled, "issuer": oidcCfg.Issuer, "client_id": oidcCfg.ClientID,
			"local_login_enabled": req.OIDC.LocalLoginEnabled, "ip": ip, "source": "oobe",
		})
		_, _ = s.db.ExecContext(ctx,
			`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_oidc_config_changed', ?)`,
			time.Now().UnixMilli(), string(payload))
	}

	// 永久廢棄 OOBE：寫入完成旗標（即使日後本地憑證被移除也不重新開放）
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		setupCompletedSetting, mustJSONString("true"), time.Now().UnixMilli()); err != nil {
		s.log.Warn("寫入 OOBE 完成旗標失敗", "error", err)
	}

	token, csrf, err := s.createSession(ip, "local", strings.TrimSpace(req.Username), "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "建立會話失敗")
		return
	}
	http.SetCookie(w, ptrCookie(s.sessionCookieValue(token)))
	http.SetCookie(w, ptrCookie(s.csrfCookieValue(csrf)))
	s.log.Warn("管理員憑證已完成初始化（OOBE）", "username", strings.TrimSpace(req.Username),
		"oidc_enabled", oidcCfg.Enabled, "ip", ip)
	writeJSON(w, map[string]any{
		"ok":          true,
		"username":    strings.TrimSpace(req.Username),
		"csrf_token":  csrf,
		"expires_in":  s.cfg.Auth.SessionMaxHours * 3600,
		"csrf_cookie": csrfCookie,
	})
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
