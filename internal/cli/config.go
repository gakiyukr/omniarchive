package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/config"
)

// newConfigCmd 提供配置檢視與示例生成子命令。
func newConfigCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "檢視與管理啟動配置",
		Long: "config show 以遮罩方式顯示生效配置（含環境變數與旗標覆蓋結果）；\n" +
			"config path 顯示實際載入的配置檔路徑；config example 輸出示例 YAML。",
	}
	cmd.AddCommand(newConfigShowCmd(f), newConfigPathCmd(f), newConfigExampleCmd())
	return cmd
}

// newConfigShowCmd 顯示脫敏後的生效配置。
func newConfigShowCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "顯示生效配置（敏感欄位已遮罩）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{})
			if err != nil {
				return err
			}
			defer app.Close()

			data, err := yamlMarshal(app.Cfg.Redacted())
			if err != nil {
				return fmt.Errorf("序列化配置失敗: %w", err)
			}
			os.Stdout.Write(data)
			return nil
		},
	}
}

// newConfigPathCmd 顯示配置檔搜尋結果。
func newConfigPathCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "path",
		Short: "顯示實際載入的配置檔路徑",
		RunE: func(cmd *cobra.Command, args []string) error {
			p := config.SearchPath(f.configPath)
			if p == "" {
				fmt.Println("未找到配置檔；將使用內建預設值（可用 --config 指定路徑）")
				return nil
			}
			fmt.Println(p)
			return nil
		},
	}
}

// newConfigExampleCmd 輸出示例配置 YAML。
func newConfigExampleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "example",
		Short: "輸出示例配置（帶註解）",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Print(config.ExampleYAML())
			return nil
		},
	}
}
