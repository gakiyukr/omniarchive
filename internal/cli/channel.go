package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newChannelCmd 建立頻道歷史下載命令群組。
//
// 與「頻道監聽」不同：監聽只追蹤建立後的新訊息，本命令從頻道最新一則往舊掃描，
// 直到使用者指定的終點（日期／訊息 ID／最早一則），再一次性建立下載任務。
func newChannelCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "channel",
		Short: "頻道歷史下載（從最新掃描到指定日期／最早一則）",
	}
	cmd.AddCommand(newChannelDownloadCmd(f))
	return cmd
}

func newChannelDownloadCmd(f *globalFlags) *cobra.Command {
	var (
		peerRef    string
		since      string
		untilID    int64
		all        bool
		mediaTypes string
		maxItems   int
		extract    bool
		passwordID string
		remote     string
		keepLocal  bool
		destName   string
		noRun      bool
	)

	cmd := &cobra.Command{
		Use:   "download",
		Short: "從頻道最新媒體往舊掃描並建立下載任務（終點三選一）",
		Long: "從頻道最新一則訊息往舊翻頁，收集圖片與視頻，直到指定日期、指定訊息 ID，\n" +
			"或頻道最早一則為止，然後建立下載任務。\n\n" +
			"終點必須明確指定其中之一：\n" +
			"  --since     例：2026-01-01（UTC 當天，含當天）\n" +
			"  --until-id  例：12345（含該則）\n" +
			"  --all       一直掃到頻道最早一則\n\n" +
			"預設媒體類型為 photo,video,animation,video_note（圖片與所有形式的視頻）。\n" +
			"大頻道掃描會受 Telegram FloodWait 限制，建議以 --since 縮小範圍；\n" +
			"--max-items 為收集上限（預設 10000），超過即停止並提示截斷。",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(peerRef) == "" {
				return fmt.Errorf("缺少 --peer（支援 @username、t.me/<頻道>、channel:<id>）")
			}
			stopCount := 0
			if strings.TrimSpace(since) != "" {
				stopCount++
			}
			if untilID > 0 {
				stopCount++
			}
			if all {
				stopCount++
			}
			if stopCount == 0 {
				return fmt.Errorf("必須指定掃描終點：--since <日期>、--until-id <訊息 ID> 或 --all 三選一")
			}
			if stopCount > 1 {
				return fmt.Errorf("掃描終點只能指定一種：--since / --until-id / --all")
			}

			var sinceDate time.Time
			if raw := strings.TrimSpace(since); raw != "" {
				parsed, err := parseSinceDate(raw)
				if err != nil {
					return err
				}
				sinceDate = parsed
			}
			kinds, err := telegram.MediaKindFromString(mediaTypes)
			if err != nil {
				return err
			}
			pwIDs, err := parsePasswordIDs(passwordID)
			if err != nil {
				return err
			}
			if len(pwIDs) > 0 && !extract {
				return fmt.Errorf("--password-ids 必須搭配 --extract 使用")
			}

			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()
			if err := app.hasTelegramAccess(cmd.Context()); err != nil {
				return err
			}
			accID, mgr, err := app.telegramScanManager(cmd.Context())
			if err != nil {
				return err
			}

			scanSvc := service.NewChannelScanService(mgr, app.DB, app.Log, accID)

			fmt.Printf("開始掃描頻道 %s（終點：%s）…\n", peerRef, describeChannelEndpoint(since, untilID, all))
			lastReport := time.Now()
			outcome, err := scanSvc.Scan(cmd.Context(), service.ChannelScanRequest{
				PeerInput:  peerRef,
				SinceDate:  sinceDate,
				UntilID:    untilID,
				All:        all,
				MediaKinds: kinds,
				MaxItems:   maxItems,
			}, func(scanned, collected int) {
				// 每 2 秒或每 500 則回報一次，避免逐則輸出洗版
				if time.Since(lastReport) < 2*time.Second && scanned%500 != 0 {
					return
				}
				lastReport = time.Now()
				fmt.Printf("  已檢視 %d 則，收集 %d 則媒體\n", scanned, collected)
			})
			if err != nil {
				return err
			}

			title := strings.TrimSpace(outcome.Title)
			if title == "" {
				title = strings.TrimSpace(peerRef)
			}
			fmt.Printf("掃描完成：%s · 檢視 %d 則 · 收集 %d 則媒體\n",
				title, outcome.Scanned, len(outcome.MessageIDs))
			if outcome.Truncated {
				fmt.Printf("注意：已達收集上限 %d，較舊的媒體未包含在本次任務中。\n", effectiveMaxItems(maxItems))
			}
			if outcome.ReachedStart {
				fmt.Printf("已掃描到頻道最早一則。\n")
			}
			if len(outcome.MessageIDs) == 0 {
				fmt.Println("沒有符合條件的媒體，未建立任務。")
				return nil
			}

			cfg := tasks.Config{
				DestName:  strings.TrimSpace(destName),
				Extract:   extract,
				KeepLocal: true,
			}
			if remote != "" {
				if strings.TrimSpace(destName) == "" {
					return fmt.Errorf("使用 --remote 自動上傳時必須指定 --dest-name（產物資料夾名，本機與雲端同名）")
				}
				cfg.TargetRemote = remote
				cfg.AutoUpload = true
				cfg.KeepLocal = keepLocal
			}
			if extract && len(pwIDs) > 0 {
				cfg.PasswordMode = "vault"
				cfg.PasswordIDs = pwIDs
			}
			taskType := tasks.TypeMediaDownload
			if extract {
				taskType = tasks.TypeArchive
			}

			taskSvc := tasks.NewService(app.DB)
			task, err := taskSvc.Create(cmd.Context(), tasks.CreateParams{
				Type:       taskType,
				PeerRef:    outcome.Peer.Ref(),
				MessageIDs: outcome.MessageIDs,
				Config:     cfg,
				Title:      fmt.Sprintf("%s（歷史 %d 則）", title, len(outcome.MessageIDs)),
			})
			if err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已建立：%d 個項目。\n", task.ID, task.TotalItems)
			if noRun {
				fmt.Printf("未執行（--no-run）；執行 omniarchive tasks run %d 以開始下載。\n", task.ID)
				return nil
			}
			return runTaskForeground(cmd.Context(), app, task.ID)
		},
	}

	cmd.Flags().StringVar(&peerRef, "peer", "", "頻道目標（@username、t.me/<頻道>、t.me/c/<id> 或 channel:<id>）")
	cmd.Flags().StringVar(&since, "since", "", "掃描終點：最早掃到該日期（YYYY-MM-DD，UTC 當天，含當天）")
	cmd.Flags().Int64Var(&untilID, "until-id", 0, "掃描終點：最早的訊息 ID（含該則）")
	cmd.Flags().BoolVar(&all, "all", false, "掃描終點：一直掃到頻道最早一則")
	cmd.Flags().StringVar(&mediaTypes, "types", "photo,video,animation,video_note",
		"收集的媒體類型（逗號分隔；空值代表全部有媒體的訊息）")
	cmd.Flags().IntVar(&maxItems, "max-items", service.ChannelScanDefaultMaxItems,
		"收集上限（0 使用預設值；硬上限 200000）")
	cmd.Flags().BoolVar(&noRun, "no-run", false, "僅建立任務不執行（之後以 tasks run <id> 執行）")
	cmd.Flags().BoolVar(&extract, "extract", false, "下載後對壓縮包候選執行解壓")
	cmd.Flags().StringVar(&passwordID, "password-ids", "", "密碼庫候選 ID 順序（逗號分隔；配合 --extract）")
	cmd.Flags().StringVar(&remote, "remote", "", "上傳目標（remote:path）；上傳成功後依 --keep-local 清理本地")
	cmd.Flags().BoolVar(&keepLocal, "keep-local", false, "上傳成功後保留本地暫存（預設刪除）")
	cmd.Flags().StringVar(&destName, "dest-name", "", "產物資料夾名（--remote 自動上傳時必填）")
	return cmd
}

// parseSinceDate 解析 --since：只接受 YYYY-MM-DD，語意為 UTC 當天。
func parseSinceDate(raw string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("無效的日期 %q：請使用 YYYY-MM-DD（例如 2026-01-01）", raw)
	}
	return t.UTC(), nil
}

// describeChannelEndpoint 產生人類可讀的終點描述。
func describeChannelEndpoint(since string, untilID int64, all bool) string {
	switch {
	case strings.TrimSpace(since) != "":
		return "掃到 " + since + "（含當天）"
	case untilID > 0:
		return fmt.Sprintf("掃到訊息 %d（含）", untilID)
	case all:
		return "一直掃到最早一則"
	}
	return "未指定"
}

// effectiveMaxItems 回報實際生效的收集上限（與 service 的規則一致）。
func effectiveMaxItems(v int) int {
	if v <= 0 {
		return service.ChannelScanDefaultMaxItems
	}
	if v > service.ChannelScanMaxMaxItems {
		return service.ChannelScanMaxMaxItems
	}
	return v
}
