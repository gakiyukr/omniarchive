package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/plugins"
)

// newPluginSandboxCmd 建立供父進程呼叫的隱藏子命令：以獨立進程執行 JS 插件。
// 不列在 help、不接受任何參數（請求一律經 stdin 的 JSON 傳入），
// 也不初始化資料庫或配置——它唯一的職責是執行一次插件並回報結果。
func newPluginSandboxCmd() *cobra.Command {
	return &cobra.Command{
		Use:    plugins.SandboxCommand,
		Hidden: true,
		Short:  "（內部）在隔離子進程中執行 JS 插件",
		RunE: func(cmd *cobra.Command, args []string) error {
			// 先在這個進程套用記憶體上限，再解析任何輸入：
			// 上限必須早於 VM 建立，否則失控腳本可能在設限前就吃掉記憶體。
			if err := plugins.ApplySelfLimits(); err != nil {
				return fmt.Errorf("plugin-sandbox: 套用資源上限失敗: %w", err)
			}
			return plugins.RunSandbox(os.Stdin, os.Stdout, func(format string, a ...any) {
				fmt.Fprintf(os.Stderr, format+"\n", a...)
			})
		},
	}
}
