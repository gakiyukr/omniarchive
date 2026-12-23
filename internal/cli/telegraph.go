package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegraph"
)

// newTelegraphCmd Telegraph（telegra.ph）圖片下載。
//
// 頁面是公開 HTTP 內容，不需要 Telegram 帳號：先解析頁面取得全部圖片 URL，
// 再建立 type=telegraph 任務，由 Worker 以 HTTP 下載（.part 續傳、SHA-256
// 去重、可選上傳），與其他任務共用同一套狀態機與本地檔案管理。
func newTelegraphCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telegraph",
		Short: "下載 telegra.ph 頁面的全部圖片",
		Long: "解析 Telegraph 頁面並下載其中所有圖片（jpg/png/gif/webp）。\n" +
			"頁面內容取自官方 api.telegra.ph，無需登入 Telegram。",
	}
	cmd.AddCommand(newTelegraphInfoCmd(), newTelegraphGetCmd(f))
	return cmd
}

// newTelegraphInfoCmd 只解析頁面並列出圖片（不建任務）。
func newTelegraphInfoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "info <url>",
		Short: "解析頁面並列出圖片（不建立任務）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			page, err := fetchTelegraphPage(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Printf("標題：%s\n", orDash(page.Title))
			fmt.Printf("頁面：%s\n", page.URL)
			if page.Author != "" {
				fmt.Printf("作者：%s\n", page.Author)
			}
			fmt.Printf("圖片：%d 張\n", len(page.Images))
			for i, img := range page.Images {
				fmt.Printf("  %03d  %s\n", i+1, img.URL)
			}
			return nil
		},
	}
}

// newTelegraphGetCmd 建立（並可立即執行）Telegraph 圖片下載任務。
func newTelegraphGetCmd(f *globalFlags) *cobra.Command {
	var (
		folder    string
		remote    string
		noRun     bool
		keepLocal bool
	)

	cmd := &cobra.Command{
		Use:   "get <url>",
		Short: "建立 Telegraph 圖片下載任務（預設前台執行）",
		Long: "建立 type=telegraph 任務並立即執行。\n" +
			"--folder 指定保存資料夾名（本機與雲端同名；留空取頁面標題）。\n" +
			"--remote 指定上傳目標（remote:path），下載完成後自動上傳。",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			page, err := fetchTelegraphPage(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if len(page.Images) == 0 {
				return fmt.Errorf("頁面沒有圖片：%s", page.URL)
			}

			dest := strings.TrimSpace(folder)
			if dest == "" {
				dest = telegraph.SuggestFolder(page)
			}

			cfg := tasks.Config{DestName: dest, KeepLocal: true}
			if remote != "" {
				cfg.TargetRemote = remote
				cfg.AutoUpload = true
				cfg.KeepLocal = keepLocal
			}

			images := make([]tasks.TelegraphImage, 0, len(page.Images))
			for _, img := range page.Images {
				images = append(images, tasks.TelegraphImage{URL: img.URL, FileName: img.FileName})
			}

			svc := tasks.NewService(app.DB)
			task, err := svc.CreateTelegraph(cmd.Context(), tasks.CreateTelegraphParams{
				PagePath: page.Path,
				PageURL:  page.URL,
				Title:    page.Title,
				Images:   images,
				Config:   cfg,
			})
			if err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已建立：%d 張圖片 → %s/\n", task.ID, task.TotalItems, dest)

			if noRun {
				fmt.Println("未執行（--no-run）；執行 omniarchive tasks resume --run 以開始下載。")
				return nil
			}
			return runTelegraphForeground(cmd.Context(), app, task.ID)
		},
	}

	cmd.Flags().StringVar(&folder, "folder", "", "保存資料夾名（預設取頁面標題）")
	cmd.Flags().StringVar(&remote, "remote", "", "上傳目標 remote:path（指定即下載後上傳）")
	cmd.Flags().BoolVar(&noRun, "no-run", false, "僅建立任務不執行")
	cmd.Flags().BoolVar(&keepLocal, "keep-local", true, "上傳完成後保留本機檔案")
	return cmd
}

// fetchTelegraphPage 解析連結並取得頁面內容。
func fetchTelegraphPage(ctx context.Context, raw string) (*telegraph.Page, error) {
	pagePath, err := telegraph.ParsePath(raw)
	if err != nil {
		return nil, err
	}
	page, err := telegraph.NewClient().GetPage(ctx, pagePath)
	if err != nil {
		return nil, err
	}
	return page, nil
}

// runTelegraphForeground 前台執行 Telegraph 任務。
// 圖片走一般 HTTP，不需要 MTProto 管理器（mgr 傳 nil）。
func runTelegraphForeground(ctx context.Context, app *App, taskID int64) error {
	svc := tasks.NewService(app.DB)
	pwSvc := service.NewPasswordService(app.DB, app.Key, app.Log)
	worker := tasks.NewWorker(nil, svc, tasks.WorkerOptions{
		DownloadsDir:   app.Cfg.Paths.Downloads,
		TempDir:        app.Cfg.Paths.Temp,
		ExtractDir:     app.Cfg.Paths.Extract,
		FilesDir:       app.Cfg.Paths.Files,
		Threads:        app.Cfg.Limits.DownloadWorkers,
		SevenZipPath:   app.Cfg.Extract.SevenZipPath,
		MaxExtractSize: app.Cfg.Extract.MaxExtractSize,
		MaxFileCount:   app.Cfg.Extract.MaxFileCount,
		Passwords:      pwSvc,
		Log:            app.Log,
		MinFreeSpace:   app.Cfg.Limits.MinFreeSpaceMB << 20,
		Upload:         app.uploadConfig(),
	})

	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("開始執行任務 #%d（Ctrl+C 暫停；進度與 .part 保留）...\n", taskID)
	if err := worker.RunTask(runCtx, taskID); err != nil {
		settleForegroundError(runCtx, svc, taskID, err)
		return err
	}

	t, err := svc.Get(context.Background(), taskID)
	if err != nil {
		return err
	}
	if t.Status.Active() {
		if err := svc.Pause(context.Background(), taskID); err != nil {
			return err
		}
		fmt.Println("任務已暫停；執行 omniarchive tasks resume --run 續跑。")
	}
	printTaskSummary(t.ID, svc)
	return nil
}
