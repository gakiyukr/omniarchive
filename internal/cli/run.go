package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/bot"
	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/nodes"
	"github.com/gakiyukr/omniarchive/internal/notify"
	"github.com/gakiyukr/omniarchive/internal/plugins"
	"github.com/gakiyukr/omniarchive/internal/rules"
	"github.com/gakiyukr/omniarchive/internal/server"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newRunCmd 以 daemon 模式運行任務調度器（--web 同時啟動 Web UI）。
func newRunCmd(f *globalFlags) *cobra.Command {
	var webEnabled bool

	cmd := &cobra.Command{
		Use:   "run",
		Short: "以 daemon 模式運行任務調度器（--web 同時啟動 Web UI）",
		Long: "啟動任務調度器：程序啟動時恢復所有未完成任務（架構 §6.4），\n" +
			"持續掃描 PENDING 任務並依 limits.download_workers 併發上限分派執行。\n" +
			"--web 同時啟動 Web 管理介面（預設監聽 127.0.0.1:8080）。\n" +
			"以 SIGINT / SIGTERM 優雅停止（在跑任務保存進度後退出）。",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			// 憑證解析（settings 表優先——Web 設定頁填寫的憑證；回退啟動配置）。
			// Manager 於每次下載操作動態以最新憑證構建，填入憑證後免重啟生效。
			credStore := service.NewCredentialStore(app.DB, app.Key, app.Cfg.Telegram)
			if _, credErr := credStore.GetTelegramCredentials(context.Background()); credErr != nil {
				app.Log.Warn("尚未配置 Telegram API 憑證；任務待命，於 Web 設定頁或 env 環境檔填入後自動生效")
			}
			dynFetcher := &dynamicFetcher{
				credStore:   credStore,
				baseCfg:     app.Cfg.Telegram,
				sessionPath: app.Cfg.Paths.Session,
				key:         app.Key,
				log:         app.Log,
			}

			// 多賬號卡片服務與逐任務分流池。
			// 啟動時將舊單賬號 session.enc 遷移為第一張卡片（冪等）；
			// 無卡片或卡片 Manager 構建失敗時，Worker 回退動態憑證的單賬號 fetcher。
			accSvc := service.NewAccountService(app.DB, app.Key, app.Cfg.Paths.AccountSessions,
				credStore, app.Cfg.Telegram, app.Log)
			if err := accSvc.MigrateLegacySession(context.Background(), app.Cfg.Paths.Session); err != nil {
				app.Log.Warn("舊 session 遷移為賬號卡片失敗（單賬號模式仍可用）", "error", err)
			}
			if n, err := accSvc.CountEnabled(context.Background()); err == nil && n > 0 {
				app.Log.Info("多賬號分流已啟用", "enabled_accounts", n)
			}
			accountPool := service.NewAccountPool(accSvc)

			svc := tasks.NewService(app.DB)
			pwSvc := service.NewPasswordService(app.DB, app.Key, app.Log)
			rulesSvc := rules.NewService(app.DB)
			pluginsSvc := plugins.NewService(app.DB, app.Log)
			helperBotsSvc := service.NewHelperBotService(app.DB, app.Key)
			notifierSvc := notify.NewService(app.DB, app.Key, app.Log)
			nodesSvc := nodes.NewService(app.DB, app.Key, app.Cfg, svc, accSvc, pwSvc, app.Log)

			// 掛載任務狀態轉移事件 → Webhook / Exec Hook / Telegram Bot 通知
			svc.SetTransitionHook(func(t *tasks.Task, to tasks.Status, errMsg string) {
				var evType string
				switch to {
				case tasks.StatusCompleted:
					evType = notify.EventTaskCompleted
				case tasks.StatusFailed:
					evType = notify.EventTaskFailed
				case tasks.StatusPaused:
					evType = notify.EventTaskPaused
				default:
					return
				}
				ev := notify.Event{
					Type:        evType,
					TaskID:      t.ID,
					TaskType:    string(t.Type),
					Title:       t.Title,
					Status:      string(to),
					DoneItems:   t.DoneItems,
					TotalItems:  t.TotalItems,
					FailedItems: t.FailedItems,
					Error:       errMsg,
				}
				ec := errcode.Code(t.ErrorCode)
				if ec == "" && errMsg != "" {
					ec = errcode.ClassifyMessage(errMsg, t.Phase)
				}
				if ec != "" {
					meta := errcode.MetaOf(ec)
					ev.ErrorCode = string(meta.Code)
					ev.Retryable = meta.Retryable
					ev.ResumeAction = string(meta.ResumeAction)
				}
				notifierSvc.Dispatch(ev)
			})

			worker := tasks.NewWorker(dynFetcher, svc, tasks.WorkerOptions{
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
				Accounts:       accountPool,
				RelayProvider:  helperBotsSvc.RelayOptions,
			})

			scheduler := tasks.NewScheduler(nil, svc, tasks.SchedulerOptions{
				Worker:          worker,
				MaxConcurrent:   app.Cfg.Limits.DownloadWorkers,
				Interval:        5 * time.Second,
				EventsRetention: time.Duration(app.Cfg.Limits.EventsRetentionDays) * 24 * time.Hour,
				Log:             app.Log,
				// 僅檢查歸屬中控本機的啟用帳號（已分配給遠端節點的帳號絕不計入中控本機能力）。
				// 一旦系統已建立過帳號卡片，絕不回退舊版 session.enc。
				CanFetch: func(ctx context.Context) bool {
					if n, err := accSvc.CountLocalEnabled(ctx); err == nil && n > 0 {
						return true
					}
					if hasAny, err := accSvc.HasAnyAccount(ctx); err == nil && hasAny {
						return false
					}
					_, credErr := credStore.GetTelegramCredentials(ctx)
					return credErr == nil
				},
				LocalWorkerEnabled: nodesSvc.LocalWorkerEnabled,
				ReclaimLeases:      nodesSvc.ReclaimExpiredLeases,
				CanRunLocally:      nodesSvc.CanTaskRunLocally,
			})

			// SIGINT/SIGTERM 或 Web 請求重啟 → 優雅停止（在跑任務保存進度）
			sigCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ctx, cancelRun := context.WithCancel(sigCtx)
			defer cancelRun()
			var restartRequested atomic.Bool

			// 頻道增量監聽服務 + Telegram Bot 遙控器 + Web 服務（先完成全部初始化再啟動背景 goroutine）
			monitorSvc := service.NewMonitorService(app.DB, svc, accountPool, nil, app.Log)
			monitorSvc.SetFallbackManagerProvider(dynFetcher.manager)
			monitorSvc.SetRuleService(rulesSvc)
			monitorSvc.SetNotifier(notifierSvc)

			botCtrl := bot.NewController(bot.Deps{
				DB:       app.DB,
				Key:      app.Key,
				Tasks:    svc,
				Rules:    rulesSvc,
				Monitors: monitorSvc,
				Plugins:  pluginsSvc,
				LinkScanner: func(lctx context.Context, rawLink string) (*service.LinkScanResult, error) {
					var (
						accID int64
						mgr   *telegram.Manager
					)
					if id, f, err := accountPool.NextFetcher(lctx); err == nil && f != nil {
						if m, ok := f.(*telegram.Manager); ok {
							accID, mgr = id, m
						}
					}
					if mgr == nil {
						if accountPool.HasAnyAccount(lctx) {
							return nil, fmt.Errorf("中控本機目前無可用的啟用 Telegram 帳號（請確認是否有帳號歸屬中控本機且已啟用）")
						}
						var err error
						mgr, err = dynFetcher.manager(lctx)
						if err != nil {
							return nil, err
						}
						accID = 0
					}
					return service.NewScanServiceForAccount(accID, mgr, app.DB, app.Log).ResolveLink(lctx, rawLink)
				},
				Log: app.Log,
			})
			notifierSvc.AddListener(botCtrl.NotifyListener)

			var webServer *server.Server
			if webEnabled {
				webServer, err = server.New(app.Cfg, app.Log, app.DB, app.Key)
				if err != nil {
					return err
				}
				webServer.SetTaskService(svc)
				webServer.SetNodeService(nodesSvc)
				webServer.SetMonitorService(monitorSvc)
				webServer.SetAutomationServices(rulesSvc, pluginsSvc, helperBotsSvc, notifierSvc, botCtrl)
				webServer.SetRestartHook(func() {
					restartRequested.Store(true)
					cancelRun()
				})
			}

			// 統一用 WaitGroup 追蹤全部背景服務，確保關閉 DB 前所有協程已完成退出
			var (
				bgWG     sync.WaitGroup
				webErrMu sync.Mutex
				webErr   error
			)
			bgWG.Add(3)
			go func() {
				defer bgWG.Done()
				monitorSvc.RunPoller(ctx)
			}()
			go func() {
				defer bgWG.Done()
				monitorSvc.RunRealtime(ctx)
			}()
			go func() {
				defer bgWG.Done()
				botCtrl.Run(ctx)
			}()

			if webServer != nil {
				bgWG.Add(2)
				go func() {
					defer bgWG.Done()
					if err := webServer.ListenAndServe(ctx); err != nil {
						app.Log.Error("Web 服務異常", "error", err)
						webErrMu.Lock()
						webErr = err
						webErrMu.Unlock()
						cancelRun()
					}
				}()
				// 週期清理過期會話
				go func() {
					defer bgWG.Done()
					ticker := time.NewTicker(time.Hour)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							webServer.CleanupSessions(ctx)
						}
					}
				}()
			}

			fmt.Println("omniarchive 調度器運行中（Ctrl+C 優雅停止）。")
			fmt.Printf("  任務併發: %d\n  下載目錄: %s\n  最低空間: %d MB\n  Web: %s\n",
				app.Cfg.Limits.DownloadWorkers, app.Cfg.Paths.Downloads,
				app.Cfg.Limits.MinFreeSpaceMB, onOff(webEnabled, fmt.Sprintf("http://%s", app.Cfg.Server.Listen)))
			runErr := scheduler.Run(ctx)
			cancelRun()
			bgWG.Wait()
			if runErr != nil {
				return runErr
			}
			webErrMu.Lock()
			wErr := webErr
			webErrMu.Unlock()
			if wErr != nil {
				return wErr
			}
			fmt.Println("調度器已停止。")
			if restartRequested.Load() {
				// 明確先完成資源關閉與資料庫 checkpoint，再以非零碼 42 退出通知 systemd 重啟
				app.Close()
				os.Exit(42)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&webEnabled, "web", false, "同時啟動 Web 管理介面")
	return cmd
}

func onOff(enabled bool, detail string) string {
	if enabled {
		return "啟用（" + detail + "）"
	}
	return "停用（--web 啟用）"
}
