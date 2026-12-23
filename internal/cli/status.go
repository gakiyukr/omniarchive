package cli

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/gakiyukr/omniarchive/internal/version"
)

// yamlMarshal 以縮排 2 序列化為 YAML。
func yamlMarshal(v any) ([]byte, error) {
	return yaml.Marshal(v)
}

// newStatusCmd 顯示系統狀態：資料庫統計、session 存在性與外部工具可用性。
func newStatusCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "顯示系統狀態（資料庫統計、session、外部工具）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()
			ctx := cmd.Context()

			// ── 資料庫統計 ──
			count := func(query string, args ...any) int {
				var n int
				_ = app.DB.QueryRowContext(ctx, query, args...).Scan(&n)
				return n
			}
			tasksTotal := count("SELECT COUNT(*) FROM tasks")
			tasksActive := count("SELECT COUNT(*) FROM tasks WHERE status IN ('pending','scanning','downloading','extracting','uploading')")
			tasksCompleted := count("SELECT COUNT(*) FROM tasks WHERE status = 'completed'")
			tasksFailed := count("SELECT COUNT(*) FROM tasks WHERE status = 'failed'")
			tasksPaused := count("SELECT COUNT(*) FROM tasks WHERE status = 'paused'")
			chats := count("SELECT COUNT(*) FROM chats")
			messages := count("SELECT COUNT(*) FROM messages")
			files := count("SELECT COUNT(*) FROM files")

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			line := func(format string, a ...any) {
				fmt.Fprintf(w, format+"\n", a...)
			}

			line("omniarchive 狀態")
			line("  版本:\t%s", version.Version)
			line("")
			line("資料庫 (%s):", app.Cfg.Paths.DB)
			line("  聊天:\t%d", chats)
			line("  消息:\t%d", messages)
			line("  檔案登記:\t%d", files)
			line("  任務總數:\t%d", tasksTotal)
			line("    進行中:\t%d", tasksActive)
			line("    已完成:\t%d", tasksCompleted)
			line("    失敗:\t%d", tasksFailed)
			line("    已暫停:\t%d", tasksPaused)
			w.Flush()

			fmt.Println()
			fmt.Println("Telegram session:")
			accTotal := count("SELECT COUNT(*) FROM accounts")
			accEnabled := count("SELECT COUNT(*) FROM accounts WHERE enabled = 1")
			if accTotal > 0 {
				fmt.Printf("  多賬號卡片: %d/%d 啟用\n", accEnabled, accTotal)
			} else if _, err := os.Stat(app.Cfg.Paths.Session); err == nil {
				fmt.Printf("  %-36s  已存在（登入狀態）\n", app.Cfg.Paths.Session)
			} else {
				fmt.Printf("  %-36s  不存在（未登入）\n", app.Cfg.Paths.Session)
			}

			// ── 外部工具 ──
			fmt.Println()
			fmt.Println("外部工具:")
			printTool("rclone", app.Cfg.Upload.RclonePath, []string{"version"})
			printTool("7zz", app.Cfg.Extract.SevenZipPath, []string{"-h"})

			// ── 資料目錄用量 ──
			used, filesCount, err := dirUsage(app.Cfg.Storage.DataDir)
			if err == nil {
				fmt.Printf("\n資料目錄用量: %s（%d 個檔案）\n", humanBytes(used), filesCount)
			}
			return nil
		},
	}
}

// printTool 顯示外部工具的路徑與版本（不可用時顯示提示，不中斷）。
func printTool(name, path string, versionArgs []string) {
	abs, err := exec.LookPath(path)
	if err != nil {
		fmt.Printf("  %-8s  ✗ 未找到 %q（安裝後或以配置指定完整路徑）\n", name, path)
		return
	}
	out, err := exec.Command(abs, versionArgs...).CombinedOutput()
	ver := ""
	if err == nil {
		// 取輸出第一行作為版本描述
		for i, b := range out {
			if b == '\n' {
				ver = string(out[:i])
				break
			}
		}
		if ver == "" {
			ver = string(out)
		}
	}
	if ver != "" {
		fmt.Printf("  %-8s  ✓ %s\n        %s\n", name, abs, ver)
	} else {
		fmt.Printf("  %-8s  ✓ %s\n", name, abs)
	}
}

// dirUsage 遞迴統計目錄總大小與檔案數。
func dirUsage(root string) (int64, int, error) {
	var total int64
	var count int
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 跳過不可讀項目，不中斷統計
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		count++
		return nil
	})
	return total, count, err
}

// humanBytes 將位元組數轉為人類可讀格式。
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), units[exp])
}
