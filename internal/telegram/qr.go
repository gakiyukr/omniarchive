package telegram

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"os"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"rsc.io/qr"
)

// QRTokenHandler 為 QR token 回調：url 為 tg://login?token=...（前端渲染 QR），
// expires 為 token 過期時間（Telegram 會定期刷新 token，回調會被多次觸發）。
type QRTokenHandler func(ctx context.Context, url string, expires time.Time) error

// QRPasswordProvider 提供 2FA 密碼（帳號啟用兩步驟驗證時由 gotd 回調）。
// 回傳錯誤即中止流程；密碼錯誤由 gotd 內部再次回調重試。
type QRPasswordProvider func(ctx context.Context) (string, error)

// RunUpdates 以啟用更新流的方式執行 fn（QR 登入需接收 UpdateLoginToken 事件）。
// handler 為更新路由（呼叫端構建 dispatcher 並從中產生 loggedIn channel）。
func (m *Manager) RunUpdates(ctx context.Context, handler telegram.UpdateHandler, fn func(ctx context.Context, client *telegram.Client, api *tg.Client) error) error {
	waiter := floodwait.NewWaiter()
	client := newClient(m.cfg, m.Storage(), waiter, false, handler)
	return waiter.Run(ctx, func(ctx context.Context) error {
		return client.Run(ctx, func(ctx context.Context) error {
			return fn(ctx, client, client.API())
		})
	})
}

// RunQRLogin 執行 QR 授權流程（阻塞直到掃碼完成、2FA 提交或 ctx 取消）。
//
// 流程（依 gotd 官方 qrauth 示例）：
//  1. 已授權 → 直接回傳帳號；
//  2. 產生 QR token 經 show 回調展示（token 會定期刷新，回調多次觸發）；
//  3. 用戶於既有設備掃碼授權 → 帳號有 2FA 時 gotd 以 password 回調完成 checkPassword；
//  4. 完成後回傳帳號資訊；session 經加密存儲自動持久化。
func (m *Manager) RunQRLogin(ctx context.Context, password QRPasswordProvider, show QRTokenHandler) (*tg.User, error) {
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(&dispatcher)

	var user *tg.User
	err := m.RunUpdates(ctx, &dispatcher, func(ctx context.Context, client *telegram.Client, api *tg.Client) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("telegram: 查詢授權狀態失敗: %w", err)
		}
		if status.Authorized {
			user = status.User
			return nil
		}

		opts := qrlogin.Options{Migrate: client.MigrateTo}
		if password != nil {
			opts.Password = password
		}
		q := qrlogin.NewQR(api, m.cfg.APIID, m.cfg.APIHash, opts)
		m.log.Info("QR 流程開始", "session_mtime", sessionMtime(m.Storage().Path))
		authz, err := q.Auth(ctx, loggedIn, func(ctx context.Context, token qrlogin.Token) error {
			m.log.Info("QR token 已刷新", "expires", token.Expires().Format(time.RFC3339))
			return show(ctx, token.URL(), token.Expires())
		})
		if err != nil {
			// 帳號有 2FA 但未提供密碼回調時的明確提示
			if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
				return fmt.Errorf("telegram: 帳號啟用兩步驟驗證，請改用「手機號登入」提供 2FA 密碼")
			}
			m.log.Error("QR 授權失敗", "error", err)
			return err
		}
		m.log.Info("QR 授權響應", "type", fmt.Sprintf("%T", authz),
			"user_type", fmt.Sprintf("%T", authz.GetUser()),
			"session_mtime", sessionMtime(m.Storage().Path))

		// 授權響應本身攜帶 user——直接提取（優先）。
		// 不在此連線呼叫 UsersGetUsers：帳號 DC 與連線 DC 不同時，
		// 授權經 token 導出/導入完成，舊連線的後續請求可能失效。
		if authz != nil {
			if u, ok := authz.User.(*tg.User); ok && u != nil {
				user = u
				m.log.Info("QR 授權完成（響應含 user）", "user_id", user.ID)
				return nil
			}
		}
		// 後備：session 保存為異步事件（mtproto onSession），重連可能搶在
		// 落盤之前——帶重試輪詢（每次重連皆為全新連線，載入最新 session.enc）。
		m.log.Warn("QR 授權響應未含 user，啟動後備重連", "session_mtime", sessionMtime(m.Storage().Path))
		var innerErr error
		for attempt := 1; attempt <= 3 && user == nil; attempt++ {
			if attempt > 1 {
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			innerErr = m.Run(ctx, func(ctx context.Context, c2 *telegram.Client, api2 *tg.Client) error {
				u, uerr := c2.Self(ctx)
				if uerr != nil {
					m.log.Warn("後備重連 Self 錯誤", "attempt", attempt, "error", uerr)
					return uerr
				}
				user = u
				return nil
			})
			if innerErr != nil {
				continue
			}
		}
		if innerErr != nil {
			return fmt.Errorf("telegram: 授權後取得帳號資訊失敗: %w", innerErr)
		}
		if user == nil {
			return fmt.Errorf("telegram: 授權後未能取得帳號資訊（詳見日誌）")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// sessionMtime 回傳 session 檔案的修改時間（診斷保存時機用）。
func sessionMtime(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "not-exists"
	}
	return st.ModTime().Format(time.RFC3339)
}

// QRTokenImage 將 tg://login URL 渲染為 PNG 位元組（gotd 內建 QR 編碼）。
func QRTokenImage(url string) ([]byte, error) {
	token, err := qrlogin.ParseTokenURL(url)
	if err != nil {
		return nil, fmt.Errorf("telegram: QR token 解析失敗: %w", err)
	}
	img, err := token.Image(qr.M)
	if err != nil {
		return nil, fmt.Errorf("telegram: QR 圖像生成失敗: %w", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("telegram: QR 圖像編碼失敗: %w", err)
	}
	return buf.Bytes(), nil
}
