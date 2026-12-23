package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// ErrNotLoggedIn 表示本地無 session 或 session 已失效。
var ErrNotLoggedIn = errors.New("telegram: 未登入（請先執行 omniarchive login）")

// AuthService 處理 Telegram 帳號登入與登出。
type AuthService struct {
	mgr     *telegram.Manager
	storage *telegram.EncryptedFileStorage
	log     *slog.Logger
}

// NewAuthService 建立帳號認證服務。
func NewAuthService(mgr *telegram.Manager, storage *telegram.EncryptedFileStorage, log *slog.Logger) *AuthService {
	return &AuthService{mgr: mgr, storage: storage, log: log}
}

// Login 執行互動式登入（手機號 → 驗證碼 → 可選 2FA）。
// Session 由 gotd 經 EncryptedFileStorage 加密持久化，重啟後自動復用。
// 回傳登入的帳號資訊；phone 為空時由終端互動輸入。
func (s *AuthService) Login(ctx context.Context, phone string, in io.Reader, out io.Writer) (*tg.User, error) {
	authenticator := telegram.NewTerminalAuthenticator(phone, in, out)

	var user *tg.User
	err := s.mgr.Run(ctx, func(ctx context.Context, client *gotd.Client, api *tg.Client) error {
		// IfNecessary：本地 session 已有效時跳過登入流程（重啟復用語意）
		if err := client.Auth().IfNecessary(ctx,
			auth.NewFlow(authenticator, auth.SendCodeOptions{})); err != nil {
			return fmt.Errorf("telegram: 登入流程失敗: %w", err)
		}

		// 使用 client.Self 取得自身帳號資訊（gotd 會在內部呼叫 setSelf，
		// 將 UserID 寫入加密 session 檔，供後續多賬號建卡/遷移識別）。
		u, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("telegram: 取得帳號資訊失敗: %w", err)
		}
		if u == nil {
			return errors.New("telegram: 登入後未能取得帳號資訊")
		}
		user = u
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("Telegram 登入成功", "user_id", user.ID)
	return user, nil
}

// Logout 呼叫 MTProto 登出（撤銷伺服器端授權）並清除本地加密 session。
// 本地無 session 時直接回傳 ErrNotLoggedIn，不建立連線。
func (s *AuthService) Logout(ctx context.Context) error {
	if !s.storage.Exists() {
		return ErrNotLoggedIn
	}

	err := s.mgr.Run(ctx, func(ctx context.Context, client *gotd.Client, api *tg.Client) error {
		_, err := api.AuthLogOut(ctx) // v0.166.0：AuthLogOut 無請求參數
		return err
	})
	if err != nil {
		return fmt.Errorf("telegram: 伺服器端登出失敗: %w", err)
	}

	if err := s.storage.Clear(ctx); err != nil {
		return err
	}
	s.log.Info("Telegram 已登出，本地 session 已清除")
	return nil
}
