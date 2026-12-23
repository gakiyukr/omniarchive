package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// newRemotesCmd 列出當前 rclone 配置模式下可用的 Remote。
func newRemotesCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "remotes",
		Short: "列出 rclone Remote（依 upload.config_mode）",
		Long: "user_config 模式（預設）：讀取用戶既有 rclone 配置，本程序只讀不寫；\n" +
			"isolated 模式：記憶體配置（--config \"\"），用戶 Remote 不可見，憑證經環境變數注入。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{})
			if err != nil {
				return err
			}
			defer app.Close()

			client, err := upload.NewClient(app.uploadConfig())
			if err != nil {
				return err
			}

			remotes, err := client.ListRemotes(cmd.Context())
			if err != nil {
				return err
			}
			if len(remotes) == 0 {
				fmt.Printf("配置模式 %s 下沒有可用 Remote（可先以 rclone config 配置，\n或改用 isolated 模式 + OMNIARCHIVE_* 環境變數注入）。\n",
					app.Cfg.Upload.ConfigMode)
				return nil
			}
			fmt.Printf("配置模式: %s\n可用 Remote:\n", app.Cfg.Upload.ConfigMode)
			for _, r := range remotes {
				fmt.Printf("  %s:\n", r)
			}
			fmt.Printf("\n共 %d 個。上傳目標格式：remote:path（如 %s:archive/2026）。\n",
				len(remotes), remotes[0])
			return nil
		},
	}
}

// newUploadsCmd 上傳記錄管理命令組。
func newUploadsCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "uploads",
		Short: "上傳記錄管理（列出 / 重試）",
	}
	cmd.AddCommand(newUploadsListCmd(f), newUploadsRetryCmd(f))
	return cmd
}

// newUploadsListCmd 列出上傳記錄。
func newUploadsListCmd(f *globalFlags) *cobra.Command {
	var status string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "列出上傳記錄（--status 過濾）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			rows, err := app.DB.QueryContext(cmd.Context(), `SELECT
				u.id, u.task_id, COALESCE(u.task_item_id,0), u.remote_name, u.remote_path,
				u.status, COALESCE(u.bytes_total,0), COALESCE(u.bytes_done,0),
				COALESCE(u.speed_bps,0), COALESCE(u.error,''), u.attempts
				FROM uploads u
				WHERE (? = '' OR u.status = ?)
				ORDER BY u.id DESC LIMIT 200`,
				status, status)
			if err != nil {
				return fmt.Errorf("查詢上傳記錄失敗: %w", err)
			}
			defer rows.Close()

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\t任務\t項目\tRemote\t目標\t狀態\t進度\t次數\t備註")
			count := 0
			for rows.Next() {
				var (
					id, taskID, itemID, total, done, attempts int64
					speed                                     float64
					remoteName, remotePath, upStatus, errMsg  string
				)
				if err := rows.Scan(&id, &taskID, &itemID, &remoteName, &remotePath,
					&upStatus, &total, &done, &speed, &errMsg, &attempts); err != nil {
					return err
				}
				note := orDash(errMsg)
				if speed > 0 && upStatus == "uploading" {
					note = fmt.Sprintf("%s/s", humanBytes(int64(speed)))
				}
				fmt.Fprintf(w, "%d\t%d\t%d\t%s\t%s\t%s\t%s/%s\t%d\t%s\n",
					id, taskID, itemID, remoteName, truncate(remotePath, 40),
					upStatus, humanBytes(done), humanBytes(total), attempts, truncate(note, 40))
				count++
			}
			w.Flush()
			if count == 0 {
				fmt.Println("尚無上傳記錄。")
			}
			return rows.Err()
		},
	}
	cmd.Flags().StringVar(&status, "status", "",
		"依狀態過濾（pending/uploading/success/failed）；留空列出全部")
	return cmd
}

// newUploadsRetryCmd 重試失敗的上傳記錄（只重試該筆上傳對應的單一項目）。
//
// 與 Web 的 /api/uploads/{id}/retry 一致：呼叫 RetryUploadItem，不重排
// 任務內其他項目、絕不重新下載或重新解壓；上傳記錄必須為 failed。
func newUploadsRetryCmd(f *globalFlags) *cobra.Command {
	var run bool
	cmd := &cobra.Command{
		Use:   "retry <upload-id>",
		Short: "重試失敗的上傳記錄（僅重跑該筆上傳，絕不重新下載）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			var uploadID int64
			if _, err := fmt.Sscanf(strings.TrimSpace(args[0]), "%d", &uploadID); err != nil || uploadID <= 0 {
				return fmt.Errorf("無效上傳記錄 ID %q", args[0])
			}

			svc := tasks.NewService(app.DB)
			if err := svc.RetryUploadItem(cmd.Context(), uploadID); err != nil {
				if errors.Is(err, tasks.ErrNotFound) {
					return fmt.Errorf("上傳記錄 %d 不存在", uploadID)
				}
				return err
			}
			var taskID int64
			if err := app.DB.QueryRowContext(cmd.Context(),
				"SELECT task_id FROM uploads WHERE id = ?", uploadID).Scan(&taskID); err != nil {
				return fmt.Errorf("讀取上傳記錄所屬任務失敗: %w", err)
			}
			fmt.Printf("任務 #%d 已重新排隊（僅重試該筆上傳，不重新下載）。\n", taskID)
			if run {
				return runTaskForeground(cmd.Context(), app, taskID)
			}
			fmt.Printf("執行 omniarchive tasks run %d 以執行。\n", taskID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&run, "run", false, "重試後立即前台執行")
	return cmd
}
