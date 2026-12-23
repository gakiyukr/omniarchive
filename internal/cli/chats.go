package cli

import (
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
)

// newChatsCmd 聊天列表管理命令組。
func newChatsCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "chats",
		Short: "聊天列表管理（列出 / 同步）",
		Long: "chats list 從本地資料庫列出已同步的聊天；\n" +
			"chats sync 連線 Telegram 拉取最新 dialog 列表（含群組、頻道、私人聊天）。",
	}
	cmd.AddCommand(newChatsListCmd(f), newChatsSyncCmd(f))
	return cmd
}

// newChatsListCmd 從資料庫列出聊天。
func newChatsListCmd(f *globalFlags) *cobra.Command {
	var search, kind string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "列出已同步的聊天（--search 搜尋、--kind 過濾）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			// 列表查詢為純資料庫操作，不需要 Telegram 連線（mgr 傳 nil）
			svc := service.NewChatService(nil, app.DB, app.Log)
			chats, err := svc.List(cmd.Context(), search, kind)
			if err != nil {
				return err
			}
			if len(chats) == 0 {
				fmt.Println("本地無聊天記錄；請先執行 omniarchive chats sync")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "PEER_REF\t類型\t子類\t標題\t用戶名\t最近同步")
			for _, c := range chats {
				synced := "-"
				if c.LastSyncedAt > 0 {
					synced = time.UnixMilli(c.LastSyncedAt).Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
					c.PeerRef, c.Type, c.Kind, c.Title, c.Username, synced)
			}
			w.Flush()
			fmt.Printf("\n共 %d 個聊天。\n", len(chats))
			return nil
		},
	}
	cmd.Flags().StringVar(&search, "search", "", "按標題或用戶名模糊搜尋")
	cmd.Flags().StringVar(&kind, "kind", "", "過濾子類型：broadcast（頻道）/ megagroup（超級群組）/ basic_group（普通群組）/ private（私人）")
	return cmd
}

// newChatsSyncCmd 連線 Telegram 同步聊天列表。
func newChatsSyncCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "sync",
		Short: "同步 Telegram 聊天列表到本地資料庫",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			accID, mgr, err := app.telegramScanManager(cmd.Context())
			if err != nil {
				return err
			}

			svc := service.NewChatService(mgr, app.DB, app.Log)
			var n int
			if accID > 0 {
				// 主賬號卡片：access_hash 寫入該賬號 account_chats（不覆寫全域）
				n, err = svc.SyncForAccount(cmd.Context(), accID)
			} else {
				n, err = svc.Sync(cmd.Context())
			}
			if err != nil {
				return err
			}
			fmt.Printf("同步完成：共 %d 個聊天（頻道、超級群組、普通群組、私人聊天）。\n", n)
			fmt.Println("執行 omniarchive chats list 查看。")
			return nil
		},
	}
}
