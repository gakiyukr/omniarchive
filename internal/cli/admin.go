package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/adminauth"
)

// newAdminCmd 建立管理員帳號維運命令群組。
//
// 這組命令是 Web 忘記密碼時的救援路徑：直接寫入資料庫的密碼雜湊，
// 不需要舊密碼，也不經 HTTP 服務。服務運行中執行同樣生效——
// 登入每次都會從 settings 重新讀取憑證。
func newAdminCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "管理員帳號維運（初始化與重設密碼）",
		Long: "在伺服器本機設定或重設 Web 管理員帳號。\n" +
			"忘記密碼時執行 omniarchive admin reset-password 即可直接覆寫。\n" +
			"Web 介面首次啟動的 OOBE 頁面與 admin init 等價，擇一使用即可。",
	}
	cmd.AddCommand(newAdminInitCmd(f), newAdminResetPasswordCmd(f))
	return cmd
}

// newAdminInitCmd 首次設定管理員憑證；已初始化時拒絕，避免誤覆寫。
func newAdminInitCmd(f *globalFlags) *cobra.Command {
	var username string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "設定初始管理員使用者名稱與密碼（僅未初始化時）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			if adminauth.Initialized(cmd.Context(), app.DB) {
				return fmt.Errorf("管理員帳號已初始化（使用者名稱：%s）；如需重設密碼請執行 omniarchive admin reset-password",
					adminauth.Username(cmd.Context(), app.DB))
			}
			pw, err := promptNewPassword("設定管理員密碼")
			if err != nil {
				return err
			}
			if err := adminauth.Initialize(cmd.Context(), app.DB, username, pw); err != nil {
				return err
			}
			fmt.Printf("管理員帳號已設定：%s\n", strings.TrimSpace(username))
			fmt.Println("現在可以於 Web 介面登入。")
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "username", "admin", "管理員使用者名稱（3–32 個英數、底線、點或連字號）")
	return cmd
}

// newAdminResetPasswordCmd 忘記密碼時的伺服器端救援：不需要舊密碼。
func newAdminResetPasswordCmd(f *globalFlags) *cobra.Command {
	var username string
	cmd := &cobra.Command{
		Use:   "reset-password",
		Short: "重設管理員密碼（不需舊密碼；忘記密碼時在伺服器執行）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			ctx := cmd.Context()
			if !adminauth.Initialized(ctx, app.DB) {
				return errors.New("管理員帳號尚未初始化；請先執行 omniarchive admin init 或在 Web 完成首次設定")
			}
			pw, err := promptNewPassword("設定新的管理員密碼")
			if err != nil {
				return err
			}
			if strings.TrimSpace(username) != "" {
				if err := adminauth.SetCredentials(ctx, app.DB, username, pw); err != nil {
					return err
				}
				fmt.Printf("已更新管理員帳號：%s\n", strings.TrimSpace(username))
			} else {
				if err := adminauth.SetPassword(ctx, app.DB, pw); err != nil {
					return err
				}
				fmt.Printf("已重設管理員密碼（使用者名稱：%s）\n", adminauth.Username(ctx, app.DB))
			}
			fmt.Println("已生效：現有登入會話將於下次請求時失效，請重新登入。")
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "username", "", "同時修改使用者名稱（留空維持不變）")
	return cmd
}

// promptNewPassword 互動輸入新密碼兩次；輸入不回顯、不一致或政策不符即回錯。
func promptNewPassword(label string) (string, error) {
	fmt.Printf("%s（輸入不回顯）: ", label)
	first, err := readPasswordNoEcho()
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("讀取密碼失敗: %w", err)
	}
	fmt.Print("再次輸入以確認: ")
	second, err := readPasswordNoEcho()
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("讀取確認密碼失敗: %w", err)
	}
	firstPw, secondPw := string(first), string(second)
	if firstPw != secondPw {
		return "", errors.New("兩次輸入的密碼不一致")
	}
	if err := adminauth.ValidatePassword(firstPw); err != nil {
		return "", err
	}
	return firstPw, nil
}
