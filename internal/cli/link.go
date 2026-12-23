package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newLinkCmd t.me 連結解析、轉發溯源反查、相冊組與評論區下載入口。
func newLinkCmd(f *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "link",
		Short: "解析 t.me 連結、反查轉發來源與建立下載任務",
		Long: "解析 Telegram t.me 訊息 / 評論連結（支援公開連結與 t.me/c/ 私有連結），\n" +
			"自動偵測相冊組與轉發溯源，並支援反查原頻道原帖及下載評論區媒體。",
	}
	cmd.AddCommand(newLinkInfoCmd(f), newLinkGetCmd(f))
	return cmd
}

func newLinkInfoCmd(f *globalFlags) *cobra.Command {
	var (
		inspectForward bool
		mediaTypes     string
	)

	cmd := &cobra.Command{
		Use:   "info <t.me-url>",
		Short: "解析 t.me 連結並顯示媒體、相冊組、討論區與轉發溯源",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kinds, err := telegram.MediaKindFromString(mediaTypes)
			if err != nil {
				return err
			}

			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			accID, mgr, err := app.telegramScanManager(cmd.Context())
			if err != nil {
				return err
			}

			svc := service.NewScanServiceForAccount(accID, mgr, app.DB, app.Log)
			res, err := svc.ResolveLink(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			printLinkScanResult(res)

			if inspectForward {
				fmt.Println()
				if res.Forwarded == nil {
					fmt.Println("轉發反查：此消息非轉發，無需反查。")
					return nil
				}
				if res.Forwarded.ChannelID == 0 || res.Forwarded.ChannelPost <= 0 {
					fmt.Printf("轉發反查：無法反查——%s\n", uninspectableForwardReasonCLI(res.Forwarded))
					return nil
				}
				ins, err := svc.InspectForwarded(cmd.Context(), res.PeerRef, res.MessageID, kinds)
				if err != nil {
					return err
				}
				printForwardInspection(ins)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&inspectForward, "inspect-forward", false, "若為轉發消息，反查原頻道原消息與原帖評論區")
	cmd.Flags().StringVar(&mediaTypes, "media-types", "photo,video,animation", "反查原帖評論區的媒體類型篩選（逗號分隔；空=全部）")
	return cmd
}

func newLinkGetCmd(f *globalFlags) *cobra.Command {
	var (
		album        bool
		comments     bool
		commentsOnly bool
		original     bool
		mediaTypes   string
		extract      bool
		passwordID   string
		folder       string
		remote       string
		keepLocal    bool
		noRun        bool
	)

	cmd := &cobra.Command{
		Use:   "get <t.me-url>",
		Short: "從 t.me 連結建立下載任務（支援相冊組、評論區與轉發原帖）",
		Long: "解析 t.me 連結並建立下載任務（預設前景執行）：\n" +
			"  • 預設開啟 --album，當目標屬於相冊組時自動下載整組；\n" +
			"  • --comments / --comments-only 可附加或僅下載評論區媒體；\n" +
			"  • --original 可反查轉發消息的原頻道帖與原帖評論區後建立任務；\n" +
			"  • --extract 可對壓縮包執行自動解壓並套用密碼庫。",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if comments && commentsOnly {
				return fmt.Errorf("--comments 與 --comments-only 不可同時使用")
			}
			if extract && (comments || commentsOnly) {
				return fmt.Errorf("--extract 目前僅支援下載訊息本體或原消息，不可與 --comments / --comments-only 同時啟用")
			}
			if strings.TrimSpace(passwordID) != "" && !extract {
				return fmt.Errorf("--password-ids 必須搭配 --extract 使用")
			}

			kinds, err := telegram.MediaKindFromString(mediaTypes)
			if err != nil {
				return err
			}
			pwIDs, err := parsePasswordIDs(passwordID)
			if err != nil {
				return err
			}
			target, err := telegram.ParseTMeLink(args[0])
			if err != nil {
				return err
			}

			app, err := Bootstrap(f, bootstrapOptions{RequireDB: true})
			if err != nil {
				return err
			}
			defer app.Close()

			accID, mgr, err := app.telegramScanManager(cmd.Context())
			if err != nil {
				return err
			}

			dest := strings.TrimSpace(folder)
			if dest == "" {
				dest = defaultFolderFromLinkTarget(target)
			}
			cfg := tasks.Config{
				DestName:  dest,
				Extract:   extract,
				KeepLocal: true,
			}
			if remote != "" {
				if strings.TrimSpace(dest) == "" {
					return fmt.Errorf("使用 --remote 自動上傳時必須指定 --folder")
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

			scanSvc := service.NewScanServiceForAccount(accID, mgr, app.DB, app.Log)
			res, err := scanSvc.ResolveLink(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			var params tasks.CreateParams
			if original {
				if res.Forwarded == nil {
					return fmt.Errorf("該消息不是轉發（無 fwd 溯源來源），無法使用 --original")
				}
				ins, ierr := scanSvc.InspectForwarded(cmd.Context(), res.PeerRef, res.MessageID, kinds)
				if ierr != nil {
					return ierr
				}
				if !ins.Original.Found {
					return fmt.Errorf("無法反查原消息：%s", ins.Original.Note)
				}
				origIDs := selectAlbumIDs(ins.Original.MessageID, ins.Original.AlbumIDs, album)
				origHasMedia := ins.Original.MediaType != ""
				hasCommentsMedia := ins.Discussion != nil && ins.Comments != nil && len(ins.Comments.MediaIDs) > 0

				switch {
				case commentsOnly:
					if !hasCommentsMedia {
						if ins.CommentsNote != "" {
							return fmt.Errorf("無法下載原帖評論區：%s", ins.CommentsNote)
						}
						return fmt.Errorf("原帖評論區無可下載媒體")
					}
					params = tasks.CreateParams{
						Type:       taskType,
						PeerRef:    ins.Discussion.PeerRef,
						MessageIDs: ins.Comments.MediaIDs,
						Config:     cfg,
					}
				case comments:
					switch {
					case origHasMedia && hasCommentsMedia:
						params = tasks.CreateParams{
							Type:    taskType,
							PeerRef: ins.Original.PeerRef,
							Groups: []tasks.CreateGroup{
								{PeerRef: ins.Original.PeerRef, MessageIDs: origIDs},
								{PeerRef: ins.Discussion.PeerRef, MessageIDs: ins.Comments.MediaIDs},
							},
							Config: cfg,
						}
					case origHasMedia:
						if ins.CommentsNote != "" {
							fmt.Printf("提示：%s；將僅下載原消息。\n", ins.CommentsNote)
						}
						params = tasks.CreateParams{
							Type:       taskType,
							PeerRef:    ins.Original.PeerRef,
							MessageIDs: origIDs,
							Config:     cfg,
						}
					case hasCommentsMedia:
						fmt.Println("提示：原消息不含媒體（純文字）；將僅下載原帖評論區媒體。")
						params = tasks.CreateParams{
							Type:       taskType,
							PeerRef:    ins.Discussion.PeerRef,
							MessageIDs: ins.Comments.MediaIDs,
							Config:     cfg,
						}
					default:
						return fmt.Errorf("原消息與原帖評論區均無可下載媒體")
					}
				default:
					if !origHasMedia {
						return fmt.Errorf("原消息不含媒體（純文字）；可加上 --comments 下載原帖評論區")
					}
					params = tasks.CreateParams{
						Type:       taskType,
						PeerRef:    ins.Original.PeerRef,
						MessageIDs: origIDs,
						Config:     cfg,
					}
				}
			} else {
				msgIDs := selectAlbumIDs(res.MessageID, res.AlbumIDs, album)
				hasMsgMedia := res.MediaType != ""

				switch {
				case commentsOnly:
					if res.CommentID > 0 {
						return fmt.Errorf("此連結指向單條評論 #%d，沒有獨立評論區", res.CommentID)
					}
					if res.Discussion == nil {
						return fmt.Errorf("此訊息沒有關聯討論群（無評論區）")
					}
					stats, cerr := scanSvc.ScanLinkComments(cmd.Context(), res.Discussion.PeerRef, res.Discussion.AnchorID, kinds)
					if cerr != nil {
						return cerr
					}
					if len(stats.MediaIDs) == 0 {
						return fmt.Errorf("評論區共 %d 條評論，無符合條件的媒體", stats.Total)
					}
					params = tasks.CreateParams{
						Type:       taskType,
						PeerRef:    res.Discussion.PeerRef,
						MessageIDs: stats.MediaIDs,
						Config:     cfg,
					}
				case comments:
					if res.CommentID > 0 {
						return fmt.Errorf("此連結指向單條評論 #%d，沒有獨立評論區", res.CommentID)
					}
					if res.Discussion == nil {
						return fmt.Errorf("此訊息沒有關聯討論群（無評論區）")
					}
					stats, cerr := scanSvc.ScanLinkComments(cmd.Context(), res.Discussion.PeerRef, res.Discussion.AnchorID, kinds)
					if cerr != nil {
						return cerr
					}
					switch {
					case hasMsgMedia && len(stats.MediaIDs) > 0:
						params = tasks.CreateParams{
							Type:    taskType,
							PeerRef: res.PeerRef,
							Groups: []tasks.CreateGroup{
								{PeerRef: res.PeerRef, MessageIDs: msgIDs},
								{PeerRef: res.Discussion.PeerRef, MessageIDs: stats.MediaIDs},
							},
							Config: cfg,
						}
					case hasMsgMedia:
						fmt.Printf("提示：評論區共 %d 條評論，無符合條件的媒體；將僅下載訊息本體。\n", stats.Total)
						params = tasks.CreateParams{
							Type:       taskType,
							PeerRef:    res.PeerRef,
							MessageIDs: msgIDs,
							Config:     cfg,
						}
					case len(stats.MediaIDs) > 0:
						fmt.Println("提示：訊息本身不含媒體；將僅下載評論區媒體。")
						params = tasks.CreateParams{
							Type:       taskType,
							PeerRef:    res.Discussion.PeerRef,
							MessageIDs: stats.MediaIDs,
							Config:     cfg,
						}
					default:
						return fmt.Errorf("訊息與評論區均無可下載媒體")
					}
				default:
					if !hasMsgMedia {
						return fmt.Errorf("目標消息不含媒體；若為頻道帖且想下載評論，請改用 --comments / --comments-only")
					}
					params = tasks.CreateParams{
						Type:       taskType,
						PeerRef:    res.PeerRef,
						MessageIDs: msgIDs,
						Config:     cfg,
					}
				}
			}

			taskSvc := tasks.NewService(app.DB)
			task, err := taskSvc.Create(cmd.Context(), params)
			if err != nil {
				return err
			}
			fmt.Printf("任務 #%d 已建立：%d 個項目（資料夾 %s/；重複項目已自動跳過）。\n",
				task.ID, task.TotalItems, dest)
			if extract {
				fmt.Printf("解壓已啟用（密碼模式: %s）。\n", orDash(cfg.PasswordMode))
			}

			if noRun {
				fmt.Println("未執行（--no-run）；執行 omniarchive tasks resume --run 以開始下載。")
				return nil
			}
			return runTaskForegroundWithManager(cmd.Context(), app, mgr, task.ID)
		},
	}

	cmd.Flags().BoolVar(&album, "album", true, "相冊組整組下載（--album=false 僅下載本條）")
	cmd.Flags().BoolVar(&comments, "comments", false, "同時下載評論區媒體（與訊息媒體合併為單一任務）")
	cmd.Flags().BoolVar(&commentsOnly, "comments-only", false, "僅下載評論區媒體")
	cmd.Flags().BoolVar(&original, "original", false, "若為轉發消息，反查並下載原頻道原消息 / 原帖評論區")
	cmd.Flags().StringVar(&mediaTypes, "media-types", "photo,video,animation", "評論區媒體篩選（逗號分隔；空=全部）")
	cmd.Flags().BoolVar(&extract, "extract", false, "下載後對壓縮包執行解壓")
	cmd.Flags().StringVar(&passwordID, "password-ids", "", "密碼庫候選 ID 順序（逗號分隔；配合 --extract）")
	cmd.Flags().StringVar(&folder, "folder", "", "保存資料夾名（本機與雲端同名；留空依連結推導）")
	cmd.Flags().StringVar(&remote, "remote", "", "上傳目標 remote:path（指定即下載後自動上傳）")
	cmd.Flags().BoolVar(&keepLocal, "keep-local", true, "上傳完成後保留本地檔案")
	cmd.Flags().BoolVar(&noRun, "no-run", false, "僅建立任務不執行")
	return cmd
}

func defaultFolderFromLinkTarget(t telegram.LinkTarget) string {
	var name string
	switch {
	case t.ChannelID != 0:
		name = fmt.Sprintf("chat-%d-%d", t.ChannelID, t.MessageID)
	case t.Username != "":
		name = fmt.Sprintf("%s-%d", strings.TrimPrefix(strings.TrimSpace(t.Username), "@"), t.MessageID)
	}
	if name != "" && t.CommentID > 0 {
		name += "-評論"
	}
	return name
}

func selectAlbumIDs(primaryID int64, albumIDs []int64, wholeAlbum bool) []int64 {
	if wholeAlbum && len(albumIDs) > 1 {
		out := make([]int64, len(albumIDs))
		copy(out, albumIDs)
		return out
	}
	if primaryID > 0 {
		return []int64{primaryID}
	}
	return nil
}

func parsePasswordIDs(raw string) ([]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		id, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("無效密碼 ID %q", p)
		}
		out = append(out, id)
	}
	return out, nil
}

func formatInt64s(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func formatForwardedSourceCLI(f *service.ForwardedInfo) string {
	if f == nil {
		return "-"
	}
	var label string
	switch {
	case f.Title != "" && f.Username != "":
		label = fmt.Sprintf("%s (@%s)", f.Title, f.Username)
	case f.Title != "":
		label = f.Title
	case f.Username != "":
		label = "@" + f.Username
	case f.ChannelID != 0:
		label = fmt.Sprintf("channel:%d", f.ChannelID)
	case f.ChatID != 0:
		label = fmt.Sprintf("chat:%d", f.ChatID)
	case f.UserID != 0:
		label = fmt.Sprintf("user:%d", f.UserID)
	case f.FromName != "":
		label = f.FromName
	default:
		label = "unknown"
	}
	if f.ChannelPost > 0 {
		return fmt.Sprintf("%s #%d", label, f.ChannelPost)
	}
	return label
}

func uninspectableForwardReasonCLI(f *service.ForwardedInfo) string {
	if f == nil {
		return "非轉發消息"
	}
	if f.FromName != "" && f.ChannelID == 0 && f.ChatID == 0 && f.UserID == 0 {
		return "來源開啟了轉發隱私保護（無原頻道 ID）"
	}
	if f.UserID != 0 {
		return "來源為用戶私聊，目前僅支援頻道貼文反查"
	}
	if f.ChatID != 0 {
		return "來源為普通群組（無原貼文 ID）"
	}
	if f.ChannelID != 0 && f.ChannelPost <= 0 {
		return "轉發來源未包含原頻道貼文 ID（可能來自超級群組）"
	}
	return "無法識別的轉發來源型別"
}

func printLinkScanResult(res *service.LinkScanResult) {
	fmt.Printf("目標：%s #%d\n", res.PeerRef, res.MessageID)
	if res.CommentID > 0 {
		fmt.Printf("類型：單條評論 #%d\n", res.CommentID)
	}
	fmt.Printf("媒體：%s", orDash(res.MediaType))
	if res.FileName != "" {
		fmt.Printf(" · %s", res.FileName)
	}
	if res.FileSize > 0 {
		fmt.Printf(" · %s", humanBytes(res.FileSize))
	}
	fmt.Println()
	if len(res.AlbumIDs) > 1 {
		fmt.Printf("相冊組：共 %d 個（%s）\n", len(res.AlbumIDs), formatInt64s(res.AlbumIDs))
	}
	if res.Discussion != nil && res.CommentID == 0 {
		fmt.Printf("評論區：%s（anchor #%d）\n", res.Discussion.PeerRef, res.Discussion.AnchorID)
	} else {
		fmt.Println("評論區：無")
	}
	if res.Forwarded != nil {
		fmt.Printf("轉發自：%s\n", formatForwardedSourceCLI(res.Forwarded))
	}
	if res.Text != "" {
		fmt.Printf("正文：%s\n", truncate(strings.ReplaceAll(res.Text, "\n", " "), 120))
	}
}

func printForwardInspection(ins *service.ForwardInspection) {
	fmt.Println("── 原消息反查 ──")
	if ins.Source != nil {
		fmt.Printf("溯源來源：%s\n", formatForwardedSourceCLI(ins.Source))
	}
	if !ins.Original.Found {
		fmt.Printf("結果：無法取得（%s）\n", orDash(ins.Original.Note))
		return
	}
	fmt.Printf("原消息：%s #%d\n", ins.Original.PeerRef, ins.Original.MessageID)
	fmt.Printf("媒體：%s", orDash(ins.Original.MediaType))
	if ins.Original.FileName != "" {
		fmt.Printf(" · %s", ins.Original.FileName)
	}
	if ins.Original.FileSize > 0 {
		fmt.Printf(" · %s", humanBytes(ins.Original.FileSize))
	}
	fmt.Println()
	if len(ins.Original.AlbumIDs) > 1 {
		fmt.Printf("原消息相冊組：共 %d 個（%s）\n",
			len(ins.Original.AlbumIDs), formatInt64s(ins.Original.AlbumIDs))
	}
	if ins.Original.Text != "" {
		fmt.Printf("原帖正文：%s\n", truncate(strings.ReplaceAll(ins.Original.Text, "\n", " "), 120))
	}
	if ins.Discussion != nil {
		fmt.Printf("原帖評論區：%s（anchor #%d）\n", ins.Discussion.PeerRef, ins.Discussion.AnchorID)
	}
	if ins.Comments != nil {
		fmt.Printf("原帖評論區媒體：共 %d 條評論，含媒體 %d 個（IDs: %s）\n",
			ins.Comments.Total, ins.Comments.WithMedia, orDash(formatInt64s(ins.Comments.MediaIDs)))
	}
	if ins.CommentsNote != "" {
		fmt.Printf("評論區說明：%s\n", ins.CommentsNote)
	}
}
