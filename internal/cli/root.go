// Package cli 實作 omniarchive 命令列介面（Cobra）。
// CLI 與未來 Web API 共用 Service Layer；本包只負責旗標解析與輸出格式化。
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/config"
)

// globalFlags 為根命令旗標集合；子命令以指標讀取，避免全域狀態。
type globalFlags struct {
	configPath string
	dataDir    string
	logLevel   string
}

// toOverrides 將旗標轉為配置覆蓋（最高優先順序）。
func (f *globalFlags) toOverrides() config.Overrides {
	return config.Overrides{
		DataDir:  f.dataDir,
		LogLevel: f.logLevel,
	}
}

// NewRootCmd 建構根命令、全域旗標與全部子命令。
func NewRootCmd() *cobra.Command {
	f := &globalFlags{}

	root := &cobra.Command{
		Use:           "omniarchive",
		Short:         "Telegram 文件與媒體歸檔系統",
		SilenceUsage:  true, // 錯誤時不傾印 usage，讓錯誤訊息可讀
		SilenceErrors: true, // 錯誤由 Execute 統一輸出
		Long: "omniarchive：自託管 Telegram 文件及媒體歸檔系統。\n" +
			"提供消息掃描、媒體下載、壓縮包解壓與 rclone 雲端上傳的完整任務管理。",
		Version: versionShort(),
	}

	root.PersistentFlags().StringVarP(&f.configPath, "config", "c", "",
		"配置檔路徑（預設自動搜尋 config.yaml；可用 OMNIARCHIVE_CONFIG 指定）")
	root.PersistentFlags().StringVar(&f.dataDir, "data-dir", "",
		"資料目錄（覆蓋配置檔與 OMNIARCHIVE_DATA_DIR）")
	root.PersistentFlags().StringVar(&f.logLevel, "log-level", "",
		"日誌等級 debug|info|warn|error（覆蓋配置檔）")

	root.AddCommand(
		newInitCmd(f),
		newVersionCmd(),
		newConfigCmd(f),
		newStatusCmd(f),
		newLoginCmd(f),
		newLogoutCmd(f),
		newChatsCmd(f),
		newDownloadCmd(f),
		newTasksCmd(f),
		newPasswordsCmd(f),
		newRemotesCmd(f),
		newUploadsCmd(f),
		newFilesCmd(f),
		newLinkCmd(f),
		newTelegraphCmd(f),
		newRunCmd(f),
		newAgentCmd(),
		newAdminCmd(f),
		newChannelCmd(f),
		newOIDCCmd(f),
		newPluginSandboxCmd(),
	)
	return root
}

// Execute 執行根命令並統一輸出錯誤。
func Execute() error {
	if err := NewRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "錯誤:", err)
		return err
	}
	return nil
}
