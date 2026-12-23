package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// newAdminCmd 建立管理維運命令群組。
//
// 網頁僅接受 OIDC SSO，沒有本地密碼入口；SSO 損壞時的安全網是
// 一次性應急登入連結與 owner_sub 鎖定重設，皆直接操作資料庫、不經 HTTP 服務。
func newAdminCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "管理維運（應急登入連結、重設 owner_sub 鎖定）",
		Long: "在伺服器本機執行管理維運：\n" +
			"  emergency-login   產生一次性應急登入連結（SSO 無法使用時）\n" +
			"  emergency-revoke  撤銷未使用的應急連結與所有應急會話\n" +
			"  reset-sub         清除 owner_sub 鎖定（更換 IdP 帳號或 sub 變更時）",
	}
	cmd.AddCommand(newAdminEmergencyLoginCmd(f), newAdminEmergencyRevokeCmd(f), newAdminResetSubCmd(f))
	return cmd
}

// emergencyTokenPayload 為 settings 表 auth.emergency_token 的 JSON 內容；
// 只存 SHA-256 雜湊，明文 token 只輸出給操作者、永不入庫。
type emergencyTokenPayload struct {
	SHA256    string `json:"sha256"`
	ExpiresAt int64  `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
}

// newEmergencyToken 產生 32 bytes 密碼學隨機 token（base64url 無填充）與其 SHA-256 hex。
func newEmergencyToken() (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("生成應急 token 失敗: %w", err)
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

// storeEmergencyToken 以單一 JSON 鍵 auth.emergency_token 覆蓋保存 token 雜湊與時間。
// 直接覆蓋舊的未使用 token（同一時間僅允許一個有效連結）。
// database.Open 的 DSN 已設 busy_timeout(5000)，伺服器常駐運行時 CLI 寫入不會立即回 database is locked。
func storeEmergencyToken(ctx context.Context, db *database.DB, raw string, ttl time.Duration, now time.Time) (time.Time, error) {
	if ttl <= 0 {
		return time.Time{}, errors.New("ttl 必須大於 0")
	}
	sum := sha256.Sum256([]byte(raw))
	expires := now.Add(ttl)
	payload, err := json.Marshal(emergencyTokenPayload{
		SHA256:    hex.EncodeToString(sum[:]),
		ExpiresAt: expires.UnixMilli(),
		CreatedAt: now.UnixMilli(),
	})
	if err != nil {
		return time.Time{}, err
	}
	if err := db.WithTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			oidc.SettingEmergencyToken, string(payload), now.UnixMilli())
		return err
	}); err != nil {
		return time.Time{}, fmt.Errorf("寫入應急 token 失敗: %w", err)
	}
	return expires, nil
}

// deriveBaseURL 決定應急連結的站點基底：優先 --base-url，
// 否則由生效的 redirect_uri 取 scheme+host（不依賴 request Host）。
func deriveBaseURL(flagBase, redirectURL string) (string, error) {
	raw := strings.TrimSpace(flagBase)
	if raw == "" {
		u, err := url.Parse(strings.TrimSpace(redirectURL))
		if err != nil || u.Scheme == "" || u.Host == "" {
			return "", errors.New("無法從 redirect_uri 推導站點 URL，請以 --base-url 指定（例如 https://archive.example.com）")
		}
		raw = u.Scheme + "://" + u.Host
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("--base-url 必須是 http(s) URL（例如 https://archive.example.com）")
	}
	return strings.TrimRight(raw, "/"), nil
}

// newAdminEmergencyLoginCmd 產生一次性應急登入連結（預設 TTL 10 分鐘）。
func newAdminEmergencyLoginCmd(f *globalFlags) *cobra.Command {
	var ttlRaw string
	var baseURL string
	cmd := &cobra.Command{
		Use:   "emergency-login",
		Short: "產生一次性應急登入連結（SSO 無法使用時）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			ttl, err := time.ParseDuration(strings.TrimSpace(ttlRaw))
			if err != nil {
				return fmt.Errorf("無效的 --ttl %q（範例：10m、1h）: %w", ttlRaw, err)
			}
			if ttl <= 0 {
				return errors.New("--ttl 必須大於 0")
			}
			ctx := cmd.Context()
			cfg := oidc.LoadSettingsConfig(ctx, app.DB, app.Key, oidcConfigFromConfig(app.Cfg))
			base, err := deriveBaseURL(baseURL, cfg.RedirectURL)
			if err != nil {
				return err
			}
			raw, _, err := newEmergencyToken()
			if err != nil {
				return err
			}
			now := time.Now()
			expires, err := storeEmergencyToken(ctx, app.DB, raw, ttl, now)
			if err != nil {
				return err
			}
			link := base + "/emergency#" + raw
			fmt.Printf("應急登入連結（單次有效，於 %s 過期）：\n\n  %s\n\n",
				expires.Local().Format("2006-01-02 15:04:05 MST"), link)
			fmt.Println("提醒：此連結僅可使用一次、於 TTL 後過期；資料庫只保存 token 的 SHA-256 雜湊。")
			fmt.Println("使用完畢或不再需要時，可執行 omniarchive admin emergency-revoke 立即撤銷。")
			return nil
		},
	}
	cmd.Flags().StringVar(&ttlRaw, "ttl", "10m", "連結有效期限（Go duration 語法，如 10m、1h）")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "站點基底 URL（預設由 OIDC redirect_uri 的 scheme+host 推導）")
	return cmd
}

// newAdminEmergencyRevokeCmd 刪除未使用的應急 token 並撤銷所有應急會話。
func newAdminEmergencyRevokeCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "emergency-revoke",
		Short: "撤銷未使用的應急登入連結與所有應急登入會話",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			ctx := cmd.Context()
			now := time.Now().UnixMilli()
			var deleted, revoked int64
			if err := app.DB.WithTx(func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", oidc.SettingEmergencyToken)
				if err != nil {
					return err
				}
				deleted, _ = res.RowsAffected()
				res, err = tx.ExecContext(ctx,
					`UPDATE sessions SET revoked_at = ? WHERE auth_method = 'emergency' AND revoked_at IS NULL`, now)
				if err != nil {
					return err
				}
				revoked, _ = res.RowsAffected()
				return nil
			}); err != nil {
				return fmt.Errorf("撤銷應急登入失敗: %w", err)
			}
			fmt.Printf("已清除未使用的應急 token 鍵：%d\n", deleted)
			fmt.Printf("已撤銷應急登入會話：%d 個\n", revoked)
			return nil
		},
	}
}

// newAdminResetSubCmd 清除 auth.owner_sub 鎖定並輸出舊值前 8 碼。
func newAdminResetSubCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "reset-sub",
		Short: "清除 owner_sub 鎖定（下次 SSO 登入時重新綁定）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			ctx := cmd.Context()
			var raw string
			err = app.DB.QueryRowContext(ctx,
				"SELECT value FROM settings WHERE key = ?", oidc.SettingOwnerSub).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				fmt.Println("owner_sub 目前未鎖定，無需清除。")
				return nil
			}
			if err != nil {
				return fmt.Errorf("讀取 owner_sub 失敗: %w", err)
			}
			var old string
			if jerr := json.Unmarshal([]byte(raw), &old); jerr != nil {
				old = strings.Trim(strings.TrimSpace(raw), `"`)
			}
			if _, err := app.DB.ExecContext(ctx,
				"DELETE FROM settings WHERE key = ?", oidc.SettingOwnerSub); err != nil {
				return fmt.Errorf("清除 owner_sub 失敗: %w", err)
			}
			prefix := "（空）"
			if old != "" {
				prefix = old
				if r := []rune(prefix); len(r) > 8 {
					prefix = string(r[:8])
				}
			}
			fmt.Printf("已清除 owner_sub 鎖定（舊值前 8 碼：%s）。\n", prefix)
			fmt.Println("下次 SSO 登入成功時會重新以當時的 sub 鎖定。")
			return nil
		},
	}
}
