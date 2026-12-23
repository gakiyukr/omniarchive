package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newLoginCmd 互動式登入 Telegram 帳號。
func newLoginCmd(f *globalFlags) *cobra.Command {
	var phone string

	cmd := &cobra.Command{
		Use:   "login",
		Short: "登入 Telegram 帳號（互動輸入手機號、驗證碼與 2FA）",
		Long: "使用個人 Telegram 帳號登入（MTProto）。Session 以 AES-256-GCM 加密存儲於\n" +
			"資料目錄，程序重啟後自動復用，無需重複登入。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			tgCfg, err := app.requireTelegramCredentials(cmd.Context())
			if err != nil {
				return err
			}

			mgr, err := telegram.NewManager(tgCfg, app.Cfg.Paths.Session, app.Key, app.Log)
			if err != nil {
				return err
			}
			svc := service.NewAuthService(mgr, mgr.Storage(), app.Log)

			user, err := svc.Login(cmd.Context(), phone, os.Stdin, os.Stdout)
			if err != nil {
				return err
			}

			fmt.Println()
			fmt.Println("登入成功。")
			name := fmt.Sprintf("%s %s", user.FirstName, user.LastName)
			fmt.Printf("  帳號: %s (ID: %d)\n", trimSpaces(name), user.ID)
			if user.Username != "" {
				fmt.Printf("  用戶名: @%s\n", user.Username)
			}
			fmt.Printf("  Session 已加密存儲於 %s\n", app.Cfg.Paths.Session)
			fmt.Println("下次執行其他命令時將自動復用此 session。")
			return nil
		},
	}
	cmd.Flags().StringVar(&phone, "phone", "", "手機號（國際格式，如 +886912345678）；缺省時互動輸入")
	return cmd
}

// newLogoutCmd 登出 Telegram 帳號（伺服器端撤銷 + 本地 session 清除）。
func newLogoutCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "登出 Telegram 帳號並清除本地 session",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			tgCfg, err := app.requireTelegramCredentials(cmd.Context())
			if err != nil {
				return err
			}

			mgr, err := telegram.NewManager(tgCfg, app.Cfg.Paths.Session, app.Key, app.Log)
			if err != nil {
				return err
			}
			svc := service.NewAuthService(mgr, mgr.Storage(), app.Log)

			if err := svc.Logout(cmd.Context()); err != nil {
				return err
			}
			fmt.Println("已登出：伺服器端授權已撤銷，本地 session 已刪除。")
			return nil
		},
	}
}

// trimSpaces 折疊字串中連續空白（姓名組合用）。
func trimSpaces(s string) string {
	out := make([]byte, 0, len(s))
	lastSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' {
			if lastSpace {
				continue
			}
			lastSpace = true
			out = append(out, ' ')
			continue
		}
		lastSpace = false
		out = append(out, c)
	}
	return string(out)
}
