package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gakiyukr/omniarchive/internal/service"
)

// newPasswordsCmd 壓縮包密碼庫管理命令組。
func newPasswordsCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "passwords",
		Short: "壓縮包密碼庫管理（明文 AES-GCM 加密落庫，永不顯示）",
	}
	cmd.AddCommand(
		newPasswordsAddCmd(f),
		newPasswordsListCmd(f),
		newPasswordsRemoveCmd(f),
		newPasswordsCheckCmd(f),
	)
	return cmd
}

// newPasswordsAddCmd 新增密碼（--password-file 或互動輸入；密碼不進 argv 歷史）。
func newPasswordsAddCmd(f *globalFlags) *cobra.Command {
	var label, passwordFile string

	cmd := &cobra.Command{
		Use:   "add",
		Short: "新增密碼到密碼庫（互動輸入或 --password-file）",
		Long: "密碼以 AES-256-GCM 加密存入資料庫，任何列表輸出均不顯示明文。\n" +
			"建議以 --password-file 傳入（避免終端歷史記錄洩露）；檔案內容第一行為密碼。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			var password string
			switch {
			case passwordFile != "":
				data, err := os.ReadFile(passwordFile)
				if err != nil {
					return fmt.Errorf("讀取密碼檔失敗: %w", err)
				}
				password = strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
			default:
				fmt.Print("請輸入壓縮包密碼（輸入不回顯）: ")
				b, err := readPasswordNoEcho()
				fmt.Println()
				if err != nil {
					return err
				}
				password = strings.TrimSpace(string(b))
			}

			svc := service.NewPasswordService(app.DB, app.Key, app.Log)
			id, err := svc.Add(cmd.Context(), label, password)
			if err != nil {
				return err
			}
			fmt.Printf("密碼已加入密碼庫（ID: %d，標籤: %s）。\n", id, label)
			return nil
		},
	}
	cmd.Flags().StringVar(&label, "label", "", "備註標籤（如「某頻道通用密碼」）")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "從檔案讀取密碼（第一行為密碼）")
	return cmd
}

// newPasswordsListCmd 列出密碼庫（僅元資料，永不顯示明文）。
func newPasswordsListCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出密碼庫記錄（不顯示明文）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			svc := service.NewPasswordService(app.DB, app.Key, app.Log)
			list, err := svc.List(cmd.Context())
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Println("密碼庫為空。")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\t標籤\t成功次數\t最近使用\t建立時間")
			for _, p := range list {
				used := "-"
				if p.LastUsedAt > 0 {
					used = time.UnixMilli(p.LastUsedAt).Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%d\t%s\t%d\t%s\t%s\n",
					p.ID, p.Label, p.SuccessCount, used,
					time.UnixMilli(p.CreatedAt).Format("2006-01-02"))
			}
			w.Flush()
			fmt.Printf("\n共 %d 條（明文加密存儲，不於此顯示）。\n", len(list))
			return nil
		},
	}
}

// newPasswordsRemoveCmd 移除密碼記錄。
func newPasswordsRemoveCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <password-id>",
		Short: "從密碼庫移除密碼",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			var id int64
			if _, err := fmt.Sscanf(strings.TrimSpace(args[0]), "%d", &id); err != nil || id <= 0 {
				return fmt.Errorf("無效密碼 ID %q", args[0])
			}
			svc := service.NewPasswordService(app.DB, app.Key, app.Log)
			if err := svc.Delete(cmd.Context(), id); err != nil {
				return err
			}
			fmt.Printf("密碼記錄 %d 已移除。\n", id)
			return nil
		},
	}
}

// newPasswordsCheckCmd 檢查 7zz 可用性（解壓前置依賴）。
func newPasswordsCheckCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "檢查 7zz 可用性與版本",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{})
			if err != nil {
				return err
			}
			defer app.Close()

			ver, err := archive.CheckVersion(cmd.Context(), app.Cfg.Extract.SevenZipPath)
			if err != nil {
				return fmt.Errorf("7zz 不可用（配置 extract.sevenzip_path 或安裝 7zip 套件）: %v", err)
			}
			fmt.Printf("7zz 可用: %s\n", ver)
			return nil
		},
	}
}

// readPasswordNoEcho 以不回顯方式讀取一行密碼（term.ReadPassword）。
func readPasswordNoEcho() ([]byte, error) {
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	if err != nil {
		return nil, fmt.Errorf("讀取密碼失敗: %w", err)
	}
	return b, nil
}
