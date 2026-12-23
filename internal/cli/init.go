package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/config"
)

// newInitCmd 初始化資料目錄、資料庫與 master key；冪等，重複執行不破壞既有資料。
func newInitCmd(f *globalFlags) *cobra.Command {
	var writeConfig bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "初始化資料目錄與資料庫（冪等）",
		Long: "建立資料目錄結構、生成 master key（0600）、開啟 SQLite 資料庫並應用全部遷移。\n" +
			"重複執行安全：既有金鑰與資料庫一律保留不覆寫。",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := config.SearchPath(f.configPath)
			if writeConfig && cfgPath == "" {
				// 未有任何配置檔時生成示例（不自動覆寫既有檔案）
				if err := os.WriteFile("config.yaml", []byte(config.ExampleYAML()), 0o600); err != nil {
					return fmt.Errorf("寫入 config.yaml 失敗: %w", err)
				}
				cfgPath = "config.yaml"
				fmt.Println("已生成示例配置檔 config.yaml（請依部署環境調整 data_dir 與憑證）")
			}

			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			fmt.Println("初始化完成。")
			fmt.Printf("  配置來源:   %s\n", orNone(cfgPath))
			fmt.Printf("  資料目錄:   %s\n", app.Cfg.Storage.DataDir)
			fmt.Printf("  資料庫:     %s\n", app.Cfg.Paths.DB)
			fmt.Printf("  master key: %s\n", app.Cfg.Paths.MasterKey)
			fmt.Printf("  session:    %s\n", app.Cfg.Paths.Session)
			fmt.Printf("  日誌目錄:   %s\n", app.Cfg.Paths.Logs)
			if app.Cfg.Telegram.APIID == 0 || app.Cfg.Telegram.APIHash == "" {
				fmt.Println()
				fmt.Println("提示：尚未配置 Telegram API 憑證。")
				fmt.Println("  於 https://my.telegram.org/apps 申請後設定")
				fmt.Println("  OMNIARCHIVE_API_ID / OMNIARCHIVE_API_HASH 或編輯配置檔 telegram 區段。")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&writeConfig, "write-config", false,
		"在當前目錄生成 config.yaml 示例（僅在不存在時）")
	return cmd
}

func orNone(s string) string {
	if s == "" {
		return "（未載入配置檔，使用預設值）"
	}
	return filepath.Clean(s)
}
