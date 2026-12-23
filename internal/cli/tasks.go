package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newDownloadCmd 建立下載任務並前台執行。
func newDownloadCmd(f *globalFlags) *cobra.Command {
	var (
		peerRef    string
		ids        string
		noRun      bool
		extract    bool
		passwordID string
		remote     string
		keepLocal  bool
		destName   string
	)

	cmd := &cobra.Command{
		Use:   "download",
		Short: "建立下載任務（--ids 指定消息；--extract 附帶解壓；前台執行）",
		Long: "從掃描結果選定消息建立下載任務並立即執行。\n" +
			"以 Ctrl+C 中斷時任務自動轉為已暫停（進度保留）；\n" +
			"之後以 tasks resume --run 續跑。\n" +
			"已下載完成的消息不會因中斷或重試而重新下載。\n\n" +
			"--extract：對下載結果中的壓縮包候選（副檔名/MIME 篩選）執行解壓。\n" +
			"實際格式以下載後 Magic Bytes 驗證為準；密碼候選取自密碼庫（--password-ids）。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			if err := app.hasTelegramAccess(cmd.Context()); err != nil {
				return err
			}
			if peerRef == "" {
				return fmt.Errorf("缺少 --peer")
			}
			messageIDs, err := parseIDList(ids)
			if err != nil {
				return err
			}

			cfg := tasks.Config{Extract: extract}
			if remote != "" {
				if strings.TrimSpace(destName) == "" {
					return fmt.Errorf("使用 --remote 自動上傳時必須指定 --dest-name" +
						"（產物資料夾名；本機與雲端同名，避免檔案平鋪到目標根目錄）")
				}
				cfg.TargetRemote = remote
				cfg.AutoUpload = true
				cfg.KeepLocal = keepLocal
				cfg.DestName = destName
			}
			if extract {
				if passwordID != "" {
					cfg.PasswordMode = "vault"
					for _, p := range strings.Split(passwordID, ",") {
						var id int64
						if _, err := fmt.Sscanf(strings.TrimSpace(p), "%d", &id); err != nil || id <= 0 {
							return fmt.Errorf("無效密碼 ID %q", p)
						}
						cfg.PasswordIDs = append(cfg.PasswordIDs, id)
					}
				}
			}

			// 有解壓配置時使用 archive 任務類型；否則純媒體下載
			taskType := tasks.TypeMediaDownload
			if extract {
				taskType = tasks.TypeArchive
			}

			svc := tasks.NewService(app.DB)
			task, err := svc.Create(cmd.Context(), tasks.CreateParams{
				Type:       taskType,
				PeerRef:    peerRef,
				MessageIDs: messageIDs,
				Config:     cfg,
			})
			if err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已建立：%d 個項目（重複項目已自動跳過）。\n",
				task.ID, task.TotalItems)
			if extract {
				fmt.Printf("解壓已啟用（密碼模式: %s）。\n", orDash(cfg.PasswordMode))
			}

			if noRun {
				fmt.Printf("未執行（--no-run）；執行 omniarchive tasks run %d 以開始下載。\n", task.ID)
				return nil
			}
			return runTaskForeground(cmd.Context(), app, task.ID)
		},
	}

	cmd.Flags().StringVar(&peerRef, "peer", "", "聊天 PeerRef")
	cmd.Flags().StringVar(&ids, "ids", "", "消息 ID 清單（逗號分隔，如 5120,5121,5155）")
	cmd.Flags().BoolVar(&noRun, "no-run", false, "僅建立任務不執行（之後以 tasks run <id> 執行）")
	cmd.Flags().BoolVar(&extract, "extract", false, "下載後對壓縮包候選執行解壓（實際格式以 Magic Bytes 驗證為準）")
	cmd.Flags().StringVar(&passwordID, "password-ids", "", "密碼庫候選 ID 順序（逗號分隔；配合 --extract）")
	cmd.Flags().StringVar(&remote, "remote", "", "上傳目標（remote:path，如 gdrive:archive/2026）；上傳成功後依 --keep-local 清理本地")
	cmd.Flags().BoolVar(&keepLocal, "keep-local", false, "上傳成功後保留本地暫存（預設刪除）")
	cmd.Flags().StringVar(&destName, "dest-name", "", "產物資料夾名（--remote 自動上傳時必填；本機與雲端同名）")
	return cmd
}

// runTaskForeground 前台執行任務：Ctrl+C（SIGINT/SIGTERM）觸發暫停並保留進度。
func runTaskForeground(ctx context.Context, app *App, taskID int64) error {
	svc := tasks.NewService(app.DB)
	t, err := svc.Get(ctx, taskID)
	if err != nil {
		return err
	}
	var mgr *telegram.Manager
	if !tasks.IsNonMTProtoTask(t.Type) {
		mgr, err = app.telegramManager(ctx)
		if err != nil {
			return err
		}
	}
	return runTaskForegroundWithManager(ctx, app, mgr, taskID)
}

// runTaskForegroundWithManager 以指定 MTProto 管理器前台執行任務。
func runTaskForegroundWithManager(ctx context.Context, app *App, mgr *telegram.Manager, taskID int64) error {
	svc := tasks.NewService(app.DB)
	pwSvc := service.NewPasswordService(app.DB, app.Key, app.Log)
	creds := service.NewCredentialStore(app.DB, app.Key, app.Cfg.Telegram)
	accSvc := service.NewAccountService(app.DB, app.Key, app.Cfg.Paths.AccountSessions, creds, app.Cfg.Telegram, app.Log)
	worker := tasks.NewWorker(mgr, svc, tasks.WorkerOptions{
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
		MasterKey:      app.Key,
		Accounts:       service.NewAccountPool(accSvc),
	})

	// Ctrl+C → context 取消 → Worker 保存進度返回 → 任務轉 paused
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("開始執行任務 #%d（Ctrl+C 暫停；進度與 .part 保留）...\n", taskID)
	if err := worker.RunTask(runCtx, taskID); err != nil {
		settleForegroundError(runCtx, svc, taskID, err)
		return err
	}

	// 執行結束後依當前狀態收尾：非終態（被中斷）→ 暫停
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

// settleForegroundError 在前景 RunTask 異常返回時收斂任務狀態：
// 使用者中斷（ctx 取消）→ paused；其他異常 → failed，絕不留下 active 卻無 worker。
func settleForegroundError(ctx context.Context, svc *tasks.Service, taskID int64, runErr error) {
	t, err := svc.Get(context.Background(), taskID)
	if err != nil || !t.Status.Active() {
		return
	}
	if ctx.Err() != nil {
		_ = svc.Pause(context.Background(), taskID)
		return
	}
	_ = svc.Transition(context.Background(), taskID, tasks.StatusFailed, runErr.Error())
}

// printTaskSummary 輸出任務終況。
func printTaskSummary(taskID int64, svc *tasks.Service) {
	t, err := svc.Get(context.Background(), taskID)
	if err != nil {
		return
	}
	fmt.Println()
	fmt.Printf("任務 #%d：%s（完成 %d/%d，失敗 %d，總計 %s）\n",
		t.ID, t.Status, t.DoneItems, t.TotalItems, t.FailedItems, humanBytes(t.DoneBytes))
	if t.Error != "" {
		fmt.Printf("  錯誤: %s\n", t.Error)
	}
	if t.Status == tasks.StatusFailed {
		fmt.Println("  以 omniarchive tasks retry 重試（僅重跑失敗項，已完成項不重下載）。")
	}
}

// parseIDList 解析逗號分隔的整數清單。
func parseIDList(s string) ([]int64, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("缺少 --ids（消息 ID 清單；由 messages list 取得）")
	}
	var out []int64
	for _, part := range strings.Split(s, ",") {
		var id int64
		if _, err := fmt.Sscanf(strings.TrimSpace(part), "%d", &id); err != nil || id <= 0 {
			return nil, fmt.Errorf("無效消息 ID %q", part)
		}
		out = append(out, id)
	}
	return out, nil
}

// newTasksCmd 任務管理命令組。
func newTasksCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tasks",
		Short: "任務管理（列出 / 詳情 / 暫停 / 恢復 / 取消 / 重試）",
	}
	cmd.AddCommand(
		newTasksListCmd(f),
		newTasksShowCmd(f),
		newTasksRunCmd(f),
		newTasksPauseCmd(f),
		newTasksResumeCmd(f),
		newTasksCancelCmd(f),
		newTasksRetryCmd(f),
	)
	return cmd
}

func newTasksRunCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "run <task-id>",
		Short: "前台執行待處理任務（pending）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			taskID, err := parseTaskID(args[0])
			if err != nil {
				return err
			}
			return runTaskForeground(cmd.Context(), app, taskID)
		},
	}
}

func newTasksListCmd(f *globalFlags) *cobra.Command {
	var status, taskType string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "列出任務（--status / --type 過濾）",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			svc := tasks.NewService(app.DB)
			list, err := svc.List(cmd.Context(), status, taskType)
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Println("尚無任務。")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\t狀態\t類型\t進度\t失敗\t總量\t標題")
			for _, t := range list {
				fmt.Fprintf(w, "%d\t%s\t%s\t%d/%d\t%d\t%s\t%s\n",
					t.ID, t.Status, t.Type, t.DoneItems, t.TotalItems, t.FailedItems,
					humanBytes(t.DoneBytes), t.Title)
			}
			w.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&status, "status", "", "依狀態過濾（pending/downloading/paused/completed/failed/cancelled）")
	cmd.Flags().StringVar(&taskType, "type", "", "依類型過濾（media_download/archive/telegraph/upload）")
	return cmd
}

func newTasksShowCmd(f *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "show <task-id>",
		Short: "顯示任務詳情與項目清單",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			taskID, err := parseTaskID(args[0])
			if err != nil {
				return err
			}
			svc := tasks.NewService(app.DB)
			t, err := svc.Get(cmd.Context(), taskID)
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			line := func(k string, v any) { fmt.Fprintf(w, "%s:\t%v\n", k, v) }
			line("ID", t.ID)
			line("類型", t.Type)
			line("來源", taskPeerText(t.PeerType, t.PeerID))
			line("標題", t.Title)
			line("狀態", t.Status)
			if t.Phase != "" {
				line("階段", t.Phase)
			}
			line("項目", fmt.Sprintf("%d（完成 %d，失敗 %d）", t.TotalItems, t.DoneItems, t.FailedItems))
			line("位元組", fmt.Sprintf("%s / %s", humanBytes(t.DoneBytes), humanBytes(t.TotalBytes)))
			line("嘗試", t.Attempts)
			if t.Error != "" {
				line("錯誤", t.Error)
			}
			w.Flush()

			items, err := svc.Items(cmd.Context(), taskID, "")
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return nil
			}
			fmt.Println()
			iw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(iw, "ITEM\tMESSAGE\t狀態\t檔名\t大小\t備註")
			for _, it := range items {
				note := orDash(it.SkipReason)
				if it.Error != "" {
					note = it.Error
				}
				size := "-"
				if it.FileSize > 0 {
					size = humanBytes(it.FileSize)
				}
				fmt.Fprintf(iw, "%d\t%d\t%s\t%s\t%s\t%s\n",
					it.ID, it.MessageID, it.Status, orDash(it.FileName), size, truncate(note, 60))
			}
			iw.Flush()
			return nil
		},
	}
}

func newTasksPauseCmd(f *globalFlags) *cobra.Command {
	return taskActionCmd(f, "pause", "暫停執行中的任務（進度保留）", func(ctx context.Context, svc *tasks.Service, id int64) error {
		return svc.Pause(ctx, id)
	}, "任務 #%d 已暫停。")
}

func newTasksResumeCmd(f *globalFlags) *cobra.Command {
	var run bool
	cmd := &cobra.Command{
		Use:   "resume <task-id>",
		Short: "恢復暫停中的任務（--run 立即前台執行）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			taskID, err := parseTaskID(args[0])
			if err != nil {
				return err
			}
			svc := tasks.NewService(app.DB)
			if err := svc.Resume(cmd.Context(), taskID); err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已恢復。\n", taskID)
			if run {
				return runTaskForeground(cmd.Context(), app, taskID)
			}
			fmt.Printf("執行 omniarchive tasks run %d 以開始執行。\n", taskID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&run, "run", false, "恢復後立即前台執行")
	return cmd
}

func newTasksCancelCmd(f *globalFlags) *cobra.Command {
	return taskActionCmd(f, "cancel", "取消任務", func(ctx context.Context, svc *tasks.Service, id int64) error {
		return svc.Cancel(ctx, id)
	}, "任務 #%d 已取消。")
}

func newTasksRetryCmd(f *globalFlags) *cobra.Command {
	var run bool
	cmd := &cobra.Command{
		Use:   "retry <task-id>",
		Short: "重試失敗或已取消的任務（僅重跑失敗項；--run 立即執行）",
		Long: "重試任務。已到達 downloaded/extracted/done/skipped 的項目一律保留，\n" +
			"僅失敗階段（下載/解壓/上傳）重新執行——上傳失敗絕不重新下載。",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			taskID, err := parseTaskID(args[0])
			if err != nil {
				return err
			}
			svc := tasks.NewService(app.DB)
			if err := svc.Retry(cmd.Context(), taskID); err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已重新排隊（僅重跑失敗項）。\n", taskID)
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

// taskActionCmd 構建「取任務 ID → 執行動作 → 輸出確認」的簡單命令。
func taskActionCmd(f *globalFlags, use, short string, action func(context.Context, *tasks.Service, int64) error, done string) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <task-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			taskID, err := parseTaskID(args[0])
			if err != nil {
				return err
			}
			if err := action(cmd.Context(), tasks.NewService(app.DB), taskID); err != nil {
				return err
			}
			fmt.Printf(done+"\n", taskID)
			return nil
		},
	}
}

func parseTaskID(s string) (int64, error) {
	var id int64
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &id); err != nil || id <= 0 {
		return 0, fmt.Errorf("無效任務 ID %q", s)
	}
	return id, nil
}

func taskPeerText(peerType string, peerID int64) string {
	if peerType == "" || peerID == 0 {
		return "-"
	}
	return peerType + ":" + fmt.Sprint(peerID)
}

// truncate 截斷過長文字供表格顯示。
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
