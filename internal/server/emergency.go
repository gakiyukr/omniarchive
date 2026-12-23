package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// emergencySessionTTL 為 CLI 應急登入會話的效期：短於一般會話，
// 讓修復 SSO 的窗口不會留下長期有效的旁路。
const emergencySessionTTL = 2 * time.Hour

// emergencyTokenRecord 為 settings 表 auth.emergency_token 的 JSON 內容。
// 只保存 token 的 SHA-256 雜湊，明文永不入庫。
type emergencyTokenRecord struct {
	SHA256    string `json:"sha256"`
	ExpiresAt int64  `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
}

// emergencyTokenHash 計算應急 token 的 SHA-256 hex。
func emergencyTokenHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// consumeEmergencyToken 在單一事務內讀取、以恆定時間比對雜湊、檢查過期，
// 驗證通過立即刪除該鍵（確保只能成功消費一次）。
func (s *Server) consumeEmergencyToken(ctx context.Context, raw string) (bool, error) {
	now := time.Now().UnixMilli()
	var consumed bool
	err := s.db.WithTx(func(tx *sql.Tx) error {
		var value string
		err := tx.QueryRowContext(ctx,
			"SELECT value FROM settings WHERE key = ?", settingEmergencyToken).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var rec emergencyTokenRecord
		if err := json.Unmarshal([]byte(value), &rec); err != nil {
			return nil
		}
		want := emergencyTokenHash(raw)
		if subtle.ConstantTimeCompare([]byte(rec.SHA256), []byte(want)) != 1 {
			return nil
		}
		// 驗證通過（含已過期的有效 token）一律立即刪除，避免殘留。
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM settings WHERE key = ?", settingEmergencyToken); err != nil {
			return err
		}
		if rec.ExpiresAt <= now {
			return nil
		}
		consumed = true
		return nil
	})
	return consumed, err
}

// handleEmergencyLogin 以 CLI 產生的一次性 token 換取短效期本地會話。
// 公開端點，套用登入端點限流；回應禁止快取與 Referer 洩漏。
// 不修改 owner_sub，auth_method 固定為 "emergency"。
func (s *Server) handleEmergencyLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")

	ip := s.clientIP(r)
	if !oidcPublicLimiter.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "請求過於頻繁，請稍後再試")
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	raw := strings.TrimSpace(req.Token)
	if raw == "" {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "應急登入連結無效或已過期")
		return
	}
	ctx := r.Context()
	consumed, err := s.consumeEmergencyToken(ctx, raw)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "內部錯誤")
		return
	}
	if !consumed {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "應急登入連結無效或已過期")
		return
	}

	email := oidc.NormalizeEmail(s.oidcConfig(ctx).OwnerEmail)
	token, csrf, err := s.createSessionTTL(ip, "emergency", "cli-emergency", email, emergencySessionTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "建立會話失敗")
		return
	}
	maxAge := int(emergencySessionTTL / time.Second)
	http.SetCookie(w, ptrCookie(s.sessionCookieValueTTL(token, maxAge)))
	http.SetCookie(w, ptrCookie(s.csrfCookieValueTTL(csrf, maxAge)))

	payload, _ := json.Marshal(map[string]any{"ip": ip})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'warn', NULL, 'auth_emergency_login', ?)`,
		time.Now().UnixMilli(), string(payload))
	s.log.Warn("CLI 應急登入成功（建議修復 SSO 後登出）", "ip", ip)
	writeJSON(w, map[string]any{
		"ok":          true,
		"csrf_token":  csrf,
		"expires_in":  maxAge,
		"csrf_cookie": csrfCookie,
	})
}
