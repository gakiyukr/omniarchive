package cli

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
)

// localFileService 由啟動配置組裝本地檔案服務（允許的刪除根目錄）。
func (a *App) localFileService() *service.LocalFileService {
	return service.NewLocalFileService(a.DB, a.Log,
		a.Cfg.Paths.Files, a.Cfg.Paths.Downloads, a.Cfg.Paths.Extract, a.Cfg.Paths.Temp)
}

// newFilesCmd 本地檔案管理命令組。
func newFilesCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "files",
		Short: "本地檔案管理（列出 / 清理已上傳檔案）",
	}
	cmd.AddCommand(newFilesListCmd(f), newFilesCleanupCmd(f))
	return cmd
}

// newFilesListCmd 列出本地檔案與上傳狀態。
func newFilesListCmd(f *globalFlags) *cobra.Command {
	var folder string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "列出本地檔案（含上傳狀態與可否清理）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			list, err := app.localFileService().List(cmd.Context(), folder)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\t資料夾\t檔案\t大小\t上傳狀態\t可清理\t備註")
			for _, it := range list.Items {
				can := "否"
				if it.Deletable {
					can = "是"
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
					it.ID, orDash(it.Folder), orDash(it.FileName), humanBytes(it.FileSize),
					orDash(it.UploadStatus), can, orDash(it.Reason))
			}
			w.Flush()
			fmt.Printf("共 %d 個 / %s；已上傳可清理 %d 個 / %s\n",
				list.TotalCount, humanBytes(list.TotalBytes),
				list.DeletableCount, humanBytes(list.DeletableBytes))
			return nil
		},
	}
	cmd.Flags().StringVar(&folder, "folder", "", "只列出指定資料夾")
	return cmd
}

// newFilesCleanupCmd 清理已上傳的本地檔案；預設僅預覽，必須 --confirm 才刪除。
func newFilesCleanupCmd(f *globalFlags) *cobra.Command {
	var (
		folder  string
		confirm bool
	)
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "清理已上傳的本地檔案（預設僅預覽；--confirm 才真正刪除）",
		Long: "只會刪除 upload_status=uploaded、位於允許資料目錄內的普通檔案。\n" +
			"未帶 --confirm 時一律只預覽，不會刪除任何檔案；未上傳的檔案永遠保留。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			res, err := app.localFileService().Cleanup(cmd.Context(), service.CleanupParams{
				Folder: folder, Confirm: confirm, DryRun: !confirm,
			})
			if err != nil {
				return err
			}
			if !confirm {
				fmt.Printf("預覽：將刪除 %d 個已上傳檔案（%s）。\n",
					len(res.Candidates), humanBytes(res.FreedBytes))
				for _, it := range res.Candidates {
					path := it.EffectivePath
					if path == "" {
						path = it.LocalPath
					}
					fmt.Printf("  %s  %s\n", humanBytes(it.FileSize), path)
				}
				fmt.Println("確認雲端檔案無誤後，加上 --confirm 才會真正刪除。")
				return nil
			}
			fmt.Printf("已刪除 %d 個檔案，釋放 %s。\n", res.Deleted, humanBytes(res.FreedBytes))
			for _, sk := range res.Skipped {
				fmt.Printf("  略過 %s：%s\n", sk.Path, sk.Reason)
			}
			for _, msg := range res.Errors {
				fmt.Fprintln(os.Stderr, "  錯誤:", msg)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&folder, "folder", "", "只清理指定資料夾")
	cmd.Flags().BoolVar(&confirm, "confirm", false, "我已確認這些檔案已上傳完成，真正執行刪除")
	return cmd
}

// orDash 供 CLI 表格輸出顯示空值（原本與已移除的 scan/messages 命令定義在一起）。
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
