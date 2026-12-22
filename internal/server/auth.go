package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gakiyukr/tg-archive/internal/crypt"
)

// settingAdminPasswordEnc 為 Web 修改後的管理員密碼（AES-256-GCM，settings 表）。
// 刻意不放進 PUT /api/settings 的鍵白名單：修改密碼必須經專用端點驗證當前密碼，
// 不能讓任何持有 CSRF 的設定寫入繞過這一步。
const settingAdminPasswordEnc = "auth.admin_password_enc"

// adminPasswordFile 為首次啟動自動生成的管理員密碼檔（相對於資料目錄）。
const adminPasswordFile = "admin_password.txt"

// effectiveAdminPassword 回傳目前有效的管理員密碼。
// 順序：settings 表的加密值 > 啟動配置（TG_ARCHIVE_ADMIN_PASSWORD 或 admin_password.txt）。
// Web 上改過的密碼必須優先，否則重啟後會被環境變數的舊值蓋回去；
// 這與 Telegram 憑證「Web 填寫優先於啟動配置」的語意一致。
func (s *Server) effectiveAdminPassword(ctx context.Context) string {
	if enc := strings.TrimSpace(s.settingString(ctx, settingAdminPasswordEnc)); enc != "" {
		if plain, err := crypt.DecryptBase64(s.key, enc); err == nil {
			if pw := strings.TrimSpace(string(plain)); pw != "" {
				return pw
			}
		}
	}
	return s.cfg.Auth.AdminPassword
}

// sessionRecord 為會話的資料庫表示（token 只存 SHA-256 雜湊）。
type sessionRecord struct {
	ID        int64
	TokenHash string
	CSRFToken string
	ExpiresAt int64
	RevokedAt sql.NullInt64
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

// randomPassword 生成指定長度的隨機密碼（大小寫 + 數字）。
func randomPassword(n int) (string, error) {
	const charset = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
	out := make([]byte, n)
	for i := range out {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			return "", err
		}
		out[i] = charset[idx.Int64()]
	}
	return string(out), nil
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
// 回傳 (明文 token, csrf token)。
func (s *Server) createSession(ip string) (string, string, error) {
	token, err := randomToken()
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	_, err = s.db.Exec(`INSERT INTO sessions
		(token_hash, csrf_token, created_ip, created_at, last_seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		hashToken(token), csrf, ip, now.UnixMilli(), now.UnixMilli(),
		now.Add(time.Duration(s.cfg.Auth.SessionMaxHours)*time.Hour).UnixMilli())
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
	err = s.db.QueryRow(`SELECT token_hash, csrf_token, expires_at, revoked_at, last_seen_at
		FROM sessions WHERE token_hash = ?`, hashToken(c.Value)).
		Scan(&rec.TokenHash, &rec.CSRFToken, &rec.ExpiresAt, &rec.RevokedAt, &lastSeen)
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
	if username != s.cfg.Auth.Username ||
		!constantTimeEqual(req.Password, s.effectiveAdminPassword(r.Context())) {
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
	token, csrf, err := s.createSession(ip)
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

	ip := s.clientIP(r)
	username := s.cfg.Auth.Username
	start := time.Now()

	// 當前密碼錯誤與登入失敗同樣記入限流：此端點需要已登入，但若攻擊者拿到
	// 一個有效會話，仍不應能在這裡無限次猜測當前密碼。
	if !constantTimeEqual(req.CurrentPassword, s.effectiveAdminPassword(r.Context())) {
		if _, err := s.discountLoginAttempt(r.Context(), ip, username, false); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
			return
		}
		time.Sleep(time.Until(start.Add(200 * time.Millisecond)))
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "當前密碼不正確")
		return
	}

	newPw := req.NewPassword
	if n := len([]rune(newPw)); n < 8 || n > 128 {
		writeError(w, http.StatusBadRequest, "INVALID", "新密碼長度必須為 8–128 個字元")
		return
	}
	// 控制字元會讓環境檔與日誌難以處理；與設定值驗證採用同一條規則。
	if strings.ContainsAny(newPw, "\r\n\x00") {
		writeError(w, http.StatusBadRequest, "INVALID", "新密碼不可包含控制字元")
		return
	}
	if constantTimeEqual(newPw, req.CurrentPassword) {
		writeError(w, http.StatusBadRequest, "INVALID", "新密碼不可與當前密碼相同")
		return
	}

	encB64, err := crypt.EncryptBase64(s.key, []byte(newPw))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "加密新密碼失敗")
		return
	}
	encJSON, err := json.Marshal(encB64)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "序列化新密碼失敗")
		return
	}

	// 保留當前會話：requireAuthCSRF 已確認 Cookie 有效，因此這裡必定能取到 token。
	var keepHash string
	if c, cerr := r.Cookie(sessionCookie); cerr == nil {
		keepHash = hashToken(c.Value)
	}

	now := time.Now().UnixMilli()
	var revoked int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			settingAdminPasswordEnc, string(encJSON), now); err != nil {
			return err
		}
		res, err := tx.ExecContext(r.Context(),
			`UPDATE sessions SET revoked_at = ? WHERE revoked_at IS NULL AND token_hash <> ?`,
			now, keepHash)
		if err != nil {
			return err
		}
		revoked, _ = res.RowsAffected()
		payload, _ := json.Marshal(map[string]any{"revoked_sessions": revoked, "ip": ip})
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_password_changed', ?)`,
			now, string(payload)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "寫入新密碼失敗")
		return
	}

	// 舊的明文密碼檔（首次啟動生成）已不再有效：刪除避免旁人誤以為它仍可用。
	// 檔案刪除失敗不影響改密碼結果（settings 已優先），僅記錄。
	if dataDir := strings.TrimSpace(s.cfg.Storage.DataDir); dataDir != "" {
		if err := os.Remove(filepath.Join(dataDir, adminPasswordFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("舊明文管理員密碼檔刪除失敗", "error", err)
		}
	}
	s.log.Warn("管理員密碼已變更", "ip", ip, "revoked_sessions", revoked)
	writeJSON(w, map[string]any{"ok": true, "revoked_sessions": revoked})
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
