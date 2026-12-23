// Package bot 實作 Telegram Bot 遙控入口（官方 Bot API 長輪詢，不與 UserBot MTProto 衝突）。
//
// 核心能力：
//   - 管理員白名單（allowed_user_ids）驗證
//   - 發送 t.me/...、telegra.ph/...、YouTube/X/插件連結或直接轉發頻道貼文 → 互動按鈕一鍵歸檔
//   - 指令：/start、/help、/status、/tasks、/rules、/watch、/transfer
//   - 任務完成／失敗／監聽觸發即時推送通知給管理員
package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/notify"
	"github.com/gakiyukr/omniarchive/internal/plugins"
	"github.com/gakiyukr/omniarchive/internal/rules"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/telegraph"
)

const (
	SettingBotEnabled      = "bot.enabled"
	SettingBotTokenEnc     = "bot.token_enc"
	SettingBotAllowedUsers = "bot.allowed_users"
	SettingBotNotify       = "bot.notify_enabled"
)

// Controller 為 Telegram Bot 遙控器背景服務。
type Controller struct {
	db          *database.DB
	key         [crypt.KeySize]byte
	tasks       *tasks.Service
	rules       *rules.Service
	monitors    *service.MonitorService
	plugins     *plugins.Service
	linkScanner func(ctx context.Context, rawLink string) (*service.LinkScanResult, error)
	log         *slog.Logger
	http        *http.Client

	mu       sync.Mutex
	pending  map[string]pendingAction // callback_data key -> 待確認動作
	offset   int64
	botToken string
}

type pendingAction struct {
	Kind       string // "tme" | "telegraph" | "mediafire" | "external"
	URL        string
	DestName   string
	PeerRef    string
	MessageIDs []int64
	MFItems    []tasks.ExternalItem
	Extract    bool
	CreatedAt  time.Time
}

type Deps struct {
	DB          *database.DB
	Key         [crypt.KeySize]byte
	Tasks       *tasks.Service
	Rules       *rules.Service
	Monitors    *service.MonitorService
	Plugins     *plugins.Service
	LinkScanner func(ctx context.Context, rawLink string) (*service.LinkScanResult, error)
	Log         *slog.Logger
}

func NewController(d Deps) *Controller {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Controller{
		db:          d.DB,
		key:         d.Key,
		tasks:       d.Tasks,
		rules:       d.Rules,
		monitors:    d.Monitors,
		plugins:     d.Plugins,
		linkScanner: d.LinkScanner,
		log:         d.Log,
		http:        &http.Client{Timeout: 35 * time.Second},
		pending:     make(map[string]pendingAction),
	}
}

// ConfigView 為脫敏後的 Bot 設定視圖（供 Web 設定頁顯示）。
type ConfigView struct {
	Enabled       bool    `json:"enabled"`
	TokenSet      bool    `json:"token_set"`
	AllowedUsers  []int64 `json:"allowed_users"`
	NotifyEnabled bool    `json:"notify_enabled"`
}

func (c *Controller) ReadConfig(ctx context.Context) (ConfigView, string) {
	readStr := func(key string) string {
		var raw string
		if err := c.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&raw); err != nil {
			return ""
		}
		var s string
		if json.Unmarshal([]byte(raw), &s) == nil {
			return s
		}
		return raw
	}
	var view ConfigView
	view.Enabled = strings.EqualFold(strings.TrimSpace(readStr(SettingBotEnabled)), "true")
	view.NotifyEnabled = strings.EqualFold(strings.TrimSpace(readStr(SettingBotNotify)), "true")
	if rawUsers := readStr(SettingBotAllowedUsers); rawUsers != "" {
		for _, part := range strings.FieldsFunc(rawUsers, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id != 0 {
				view.AllowedUsers = append(view.AllowedUsers, id)
			}
		}
	}
	if view.AllowedUsers == nil {
		view.AllowedUsers = []int64{}
	}
	var token string
	if encB64 := readStr(SettingBotTokenEnc); encB64 != "" {
		if plain, err := crypt.DecryptBase64(c.key, encB64); err == nil && len(plain) > 0 {
			token = string(plain)
			view.TokenSet = true
		}
	}
	return view, token
}

// SaveConfig 加密保存 Bot Token 與設定（即時熱生效，無需重啟服務）。
func (c *Controller) SaveConfig(ctx context.Context, enabled, notifyEnabled bool, rawToken string, allowedUsers []int64) error {
	now := time.Now().UnixMilli()
	writeSetting := func(key string, val any) error {
		b, _ := json.Marshal(val)
		_, err := c.db.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			key, string(b), now)
		return err
	}
	if err := writeSetting(SettingBotEnabled, fmt.Sprint(enabled)); err != nil {
		return err
	}
	if err := writeSetting(SettingBotNotify, fmt.Sprint(notifyEnabled)); err != nil {
		return err
	}
	parts := make([]string, 0, len(allowedUsers))
	for _, id := range allowedUsers {
		if id != 0 {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	if err := writeSetting(SettingBotAllowedUsers, strings.Join(parts, ",")); err != nil {
		return err
	}
	if tok := strings.TrimSpace(rawToken); tok != "" {
		enc, err := crypt.EncryptBase64(c.key, []byte(tok))
		if err != nil {
			return err
		}
		if err := writeSetting(SettingBotTokenEnc, enc); err != nil {
			return err
		}
	}
	return nil
}

// NotifyListener 掛載至 notify.Service：任務完成／失敗／監聽觸發時推送訊息給管理員。
func (c *Controller) NotifyListener(ctx context.Context, ev notify.Event) {
	cfg, token := c.ReadConfig(ctx)
	if !cfg.Enabled || !cfg.NotifyEnabled || token == "" || len(cfg.AllowedUsers) == 0 {
		return
	}
	icon := "ℹ️"
	switch ev.Type {
	case notify.EventTaskCompleted:
		icon = "✅"
	case notify.EventTaskFailed:
		icon = "❌"
	case notify.EventTaskPaused:
		icon = "⏸️"
	case notify.EventMonitorTriggered:
		icon = "📡"
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("%s %s", icon, ev.Title))
	if ev.TaskID > 0 {
		lines = append(lines, fmt.Sprintf("任務 #%d（%s）· 狀態：%s", ev.TaskID, ev.TaskType, ev.Status))
	}
	if ev.TotalItems > 0 {
		lines = append(lines, fmt.Sprintf("進度：%d/%d（失敗 %d）", ev.DoneItems, ev.TotalItems, ev.FailedItems))
	}
	if ev.Message != "" {
		lines = append(lines, ev.Message)
	}
	if ev.Error != "" {
		if ev.ErrorCode != "" {
			lines = append(lines, fmt.Sprintf("代碼：%s（建議：%s）", ev.ErrorCode, ev.ResumeAction))
		}
		lines = append(lines, "錯誤："+ev.Error)
	}
	text := strings.Join(lines, "\n")
	for _, uid := range cfg.AllowedUsers {
		_ = c.sendMessage(ctx, token, uid, text, nil)
	}
}

// Run 持續長輪詢 Telegram Bot API（熱偵測設定變更，未啟用時低開銷休眠）。
func (c *Controller) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		cfg, token := c.ReadConfig(ctx)
		if !cfg.Enabled || token == "" {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		// 熱換 Token 時重置輪詢 offset，避免舊 Bot 的 update_id 讓新 Bot 漏接早期訊息
		c.mu.Lock()
		if token != c.botToken {
			c.botToken = token
			c.offset = 0
		}
		curOffset := c.offset
		c.mu.Unlock()

		updates, err := c.getUpdates(ctx, token, curOffset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			c.log.Warn("Telegram Bot 輪詢失敗", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		for _, upd := range updates {
			c.mu.Lock()
			if upd.UpdateID >= c.offset {
				c.offset = upd.UpdateID + 1
			}
			c.mu.Unlock()
			c.handleUpdate(ctx, token, cfg.AllowedUsers, upd)
		}
	}
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgBotMessage    `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgBotUser struct {
	ID int64 `json:"id"`
}

type tgBotChat struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Title    string `json:"title"`
}

type tgForwardOrigin struct {
	Type      string     `json:"type"`
	Chat      *tgBotChat `json:"chat"`
	MessageID int64      `json:"message_id"`
}

type tgBotMessage struct {
	MessageID     int64            `json:"message_id"`
	From          *tgBotUser       `json:"from"`
	Chat          tgBotChat        `json:"chat"`
	Text          string           `json:"text"`
	Caption       string           `json:"caption"`
	ForwardOrigin *tgForwardOrigin `json:"forward_origin"`
}

type tgCallbackQuery struct {
	ID      string        `json:"id"`
	From    tgBotUser     `json:"from"`
	Message *tgBotMessage `json:"message"`
	Data    string        `json:"data"`
}

func isAllowedUser(uid int64, allowed []int64) bool {
	for _, id := range allowed {
		if id == uid {
			return true
		}
	}
	return false
}

var urlExtractRe = regexp.MustCompile(`https?://[^\s]+`)

func (c *Controller) handleUpdate(ctx context.Context, token string, allowed []int64, upd tgUpdate) {
	if upd.CallbackQuery != nil {
		cq := upd.CallbackQuery
		if !isAllowedUser(cq.From.ID, allowed) {
			return
		}
		c.handleCallback(ctx, token, cq)
		return
	}
	msg := upd.Message
	if msg == nil || msg.From == nil || !isAllowedUser(msg.From.ID, allowed) {
		return
	}
	chatID := msg.Chat.ID
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}

	// 指令路由
	if strings.HasPrefix(text, "/") {
		fields := strings.Fields(text)
		cmd := strings.ToLower(strings.Split(fields[0], "@")[0])
		switch cmd {
		case "/start", "/help":
			_ = c.sendMessage(ctx, token, chatID,
				"omniarchive 遙控 Bot 已就緒：\n"+
					"• 直接傳送 t.me / telegra.ph / YouTube / X / 直鏈 URL 即可歸檔\n"+
					"• 直接轉發頻道貼文給我，將透過 UserBot 歸檔原帖\n"+
					"• /status — 檢視系統與任務概況\n"+
					"• /tasks — 檢視最近 8 筆任務\n"+
					"• /rules — 檢視分類路由規則\n"+
					"• /watch — 檢視頻道監聽清單\n"+
					"• /transfer <src:path> <dst:path> [regex] — Rclone 跨雲互傳", nil)
			return
		case "/status":
			c.cmdStatus(ctx, token, chatID)
			return
		case "/tasks":
			c.cmdTasks(ctx, token, chatID)
			return
		case "/rules":
			c.cmdRules(ctx, token, chatID)
			return
		case "/watch":
			c.cmdWatch(ctx, token, chatID)
			return
		case "/transfer":
			c.cmdTransfer(ctx, token, chatID, fields[1:])
			return
		}
	}

	// 轉發頻道訊息：自動反推出原頻道連結並交由 UserBot 下載
	if msg.ForwardOrigin != nil && msg.ForwardOrigin.Type == "channel" && msg.ForwardOrigin.Chat != nil && msg.ForwardOrigin.MessageID > 0 {
		ch := msg.ForwardOrigin.Chat
		var link string
		if ch.Username != "" {
			link = fmt.Sprintf("https://t.me/%s/%d", ch.Username, msg.ForwardOrigin.MessageID)
		} else {
			plainID := strings.TrimPrefix(strconv.FormatInt(ch.ID, 10), "-100")
			link = fmt.Sprintf("https://t.me/c/%s/%d", plainID, msg.ForwardOrigin.MessageID)
		}
		c.handleIncomingURL(ctx, token, chatID, link)
		return
	}

	// 訊息包含 URL
	if u := urlExtractRe.FindString(text); u != "" {
		c.handleIncomingURL(ctx, token, chatID, u)
		return
	}
}

func (c *Controller) handleIncomingURL(ctx context.Context, token string, chatID int64, rawURL string) {
	// 1. t.me 連結
	if _, err := telegram.ParseTMeLink(rawURL); err == nil && c.linkScanner != nil {
		res, err := c.linkScanner(ctx, rawURL)
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 解析 Telegram 連結失敗："+err.Error(), nil)
			return
		}
		ids := []int64{res.MessageID}
		if len(res.AlbumIDs) > 1 {
			ids = res.AlbumIDs
		}
		destTitle := res.PeerRef
		if res.FileName != "" {
			destTitle = strings.TrimSuffix(res.FileName, filepath.Ext(res.FileName))
		}
		key := fmt.Sprintf("act_%d", time.Now().UnixNano())
		c.savePending(key, pendingAction{
			Kind:       "tme",
			URL:        rawURL,
			DestName:   destTitle,
			PeerRef:    res.PeerRef,
			MessageIDs: ids,
			Extract:    res.MediaType == "archive",
			CreatedAt:  time.Now(),
		})
		kb := map[string]any{
			"inline_keyboard": [][]map[string]string{
				{
					{"text": "📥 下載並自動上傳", "callback_data": "go:" + key + ":up"},
					{"text": "💾 僅下載本機", "callback_data": "go:" + key + ":local"},
				},
				{
					{"text": "📦 壓縮包下載並解壓", "callback_data": "go:" + key + ":ext"},
					{"text": "⚡ 流式直傳雲端", "callback_data": "go:" + key + ":stream"},
				},
			},
		}
		_ = c.sendMessage(ctx, token, chatID,
			fmt.Sprintf("🔗 已解析：%s\n來源：%s（%d 筆媒體，類型：%s）\n請選擇操作：",
				rawURL, destTitle, len(ids), res.MediaType), kb)
		return
	}

	// 2. Telegraph 圖片頁
	if _, err := telegraph.ParsePath(rawURL); err == nil {
		key := fmt.Sprintf("act_%d", time.Now().UnixNano())
		c.savePending(key, pendingAction{Kind: "telegraph", URL: rawURL, CreatedAt: time.Now()})
		kb := map[string]any{
			"inline_keyboard": [][]map[string]string{
				{
					{"text": "🖼 下載 Telegraph 全部圖片並上傳", "callback_data": "go:" + key + ":up"},
					{"text": "💾 僅下載本機", "callback_data": "go:" + key + ":local"},
				},
			},
		}
		_ = c.sendMessage(ctx, token, chatID, "🖼 偵測到 Telegraph 頁面：\n"+rawURL, kb)
		return
	}

	// 2.5 MediaFire 單檔／資料夾連結
	if external.IsMediaFireURL(rawURL) {
		mfOpt, closeBrowser := c.mediaFireResolveOptions(ctx)
		defer closeBrowser()
		// 以瀏覽器解析時需容納 Chrome 啟動與頁面就緒，逾時跟著放寬
		rctx, cancel := context.WithTimeout(ctx, c.mediaFireSettings(ctx).ResolveTimeout(25*time.Second))
		res, err := external.ResolveMediaFire(rctx, rawURL, mfOpt)
		cancel()
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 解析 MediaFire 連結失敗："+err.Error(), nil)
			return
		}
		items := make([]tasks.ExternalItem, 0, len(res.Items))
		for _, it := range res.Items {
			items = append(items, tasks.ExternalItem{URL: it.PageURL, FileName: it.FileName})
		}
		key := fmt.Sprintf("act_%d", time.Now().UnixNano())
		c.savePending(key, pendingAction{
			Kind:      "mediafire",
			URL:       rawURL,
			DestName:  res.SuggestedFolder,
			MFItems:   items,
			CreatedAt: time.Now(),
		})
		kb := map[string]any{
			"inline_keyboard": [][]map[string]string{
				{
					{"text": "📥 下載並自動上傳", "callback_data": "go:" + key + ":up"},
					{"text": "📦 下載並自動解壓", "callback_data": "go:" + key + ":ext"},
				},
				{
					{"text": "💾 僅下載本機", "callback_data": "go:" + key + ":local"},
				},
			},
		}
		_ = c.sendMessage(ctx, token, chatID,
			fmt.Sprintf("🔥 已解析 MediaFire（%s）：%s\n共 %d 個檔案，請選擇操作：",
				res.Kind, res.Title, len(items)), kb)
		return
	}

	// 3. 其他外部連結：提供插件解析 / yt-dlp / 直鏈三選一按鈕
	key := fmt.Sprintf("act_%d", time.Now().UnixNano())
	c.savePending(key, pendingAction{Kind: "external", URL: rawURL, CreatedAt: time.Now()})
	kb := map[string]any{
		"inline_keyboard": [][]map[string]string{
			{
				{"text": "🎬 yt-dlp 影片下載", "callback_data": "go:" + key + ":ytdlp"},
				{"text": "🧩 JS 插件解析下載", "callback_data": "go:" + key + ":plugin"},
			},
			{
				{"text": "🌐 HTTP 直鏈下載", "callback_data": "go:" + key + ":direct"},
			},
		},
	}
	_ = c.sendMessage(ctx, token, chatID, "🌐 偵測到外部連結：\n"+rawURL+"\n請選擇下載方式：", kb)
}

func (c *Controller) handleCallback(ctx context.Context, token string, cq *tgCallbackQuery) {
	_ = c.answerCallback(ctx, token, cq.ID, "處理中…")
	parts := strings.Split(cq.Data, ":")
	if len(parts) != 3 || parts[0] != "go" {
		return
	}
	act, ok := c.takePending(parts[1])
	if !ok {
		if cq.Message != nil {
			_ = c.sendMessage(ctx, token, cq.Message.Chat.ID, "⚠️ 該操作已過期，請重新傳送連結。", nil)
		}
		return
	}
	chatID := cq.From.ID
	if cq.Message != nil {
		chatID = cq.Message.Chat.ID
	}
	mode := parts[2]
	defRemote := c.defaultUploadRemote(ctx)

	switch act.Kind {
	case "tme":
		if mode == "stream" && defRemote == "" {
			_ = c.sendMessage(ctx, token, chatID, "❌ 尚未設定預設 Rclone 上傳遠端，無法使用流式直傳；請先在 Web「上傳」頁設定預設遠端。", nil)
			return
		}
		autoUp := mode != "local" && defRemote != ""
		extract := mode == "ext"
		stream := mode == "stream"
		keepLocal := !stream
		taskType := tasks.TypeMediaDownload
		if extract {
			taskType = tasks.TypeArchive
		}
		dest := rules.SanitizeSegment(act.DestName)
		if dest == "" {
			dest = fmt.Sprintf("bot-%d", time.Now().Unix())
		}
		t, err := c.tasks.Create(ctx, tasks.CreateParams{
			Type:       taskType,
			PeerRef:    act.PeerRef,
			MessageIDs: act.MessageIDs,
			Config: tasks.Config{
				TargetRemote: defRemote,
				AutoUpload:   autoUp,
				KeepLocal:    keepLocal,
				Extract:      extract,
				Stream:       stream,
				DestName:     dest,
			},
		})
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 建立任務失敗："+err.Error(), nil)
			return
		}
		_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立任務 #%d（%s），排程器將自動執行。", t.ID, dest), nil)

	case "telegraph":
		pagePath, perr := telegraph.ParsePath(act.URL)
		if perr != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 無效 Telegraph 連結："+perr.Error(), nil)
			return
		}
		client := telegraph.NewClient()
		if proxyURL := c.externalProxyURL(ctx); proxyURL != "" {
			if hc, herr := external.NewSafeHTTPClientWithProxy(30*time.Second, false, proxyURL, false, true); herr == nil {
				client.HTTP = hc
			}
		}
		page, err := client.GetPage(ctx, pagePath)
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 解析 Telegraph 失敗："+err.Error(), nil)
			return
		}
		imgs := make([]tasks.TelegraphImage, 0, len(page.Images))
		for _, im := range page.Images {
			imgs = append(imgs, tasks.TelegraphImage{URL: im.URL, FileName: im.FileName})
		}
		dest := telegraph.SuggestFolder(page)
		if strings.TrimSpace(dest) == "" {
			dest = fmt.Sprintf("telegraph_%d", time.Now().Unix())
		}
		autoUp := mode != "local" && defRemote != ""
		t, err := c.tasks.CreateTelegraph(ctx, tasks.CreateTelegraphParams{
			PagePath: page.Path,
			Title:    page.Title,
			Images:   imgs,
			Config: tasks.Config{
				TargetRemote: defRemote,
				AutoUpload:   autoUp,
				KeepLocal:    true,
				DestName:     dest,
			},
		})
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 建立 Telegraph 任務失敗："+err.Error(), nil)
			return
		}
		_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立 Telegraph 任務 #%d（%d 張圖片）。", t.ID, len(imgs)), nil)

	case "mediafire":
		dest := rules.SanitizeSegment(act.DestName)
		if dest == "" {
			dest = fmt.Sprintf("mediafire-%d", time.Now().Unix())
		}
		autoUp := mode != "local" && defRemote != ""
		extract := mode == "ext"
		proxyMode := tasks.ProxyModeDirect
		if c.externalProxyURL(ctx) != "" {
			proxyMode = tasks.ProxyModeResolveOnly
		}
		cfg := tasks.Config{
			TargetRemote: defRemote,
			AutoUpload:   autoUp,
			KeepLocal:    !autoUp,
			Extract:      extract,
			DestName:     dest,
			ProxyMode:    proxyMode,
		}
		if extract {
			// 自動載入密碼庫全部條目（按成功次數排序）作為候選
			if rows, qerr := c.db.QueryContext(ctx, "SELECT id FROM passwords ORDER BY success_count DESC, id ASC"); qerr == nil {
				var pwIDs []int64
				for rows.Next() {
					var pid int64
					if rows.Scan(&pid) == nil {
						pwIDs = append(pwIDs, pid)
					}
				}
				_ = rows.Close()
				if len(pwIDs) > 0 {
					cfg.PasswordMode = "vault"
					cfg.PasswordIDs = pwIDs
				}
			}
		}
		t, err := c.tasks.CreateExternal(ctx, tasks.CreateExternalParams{
			Type:   tasks.TypeMediaFire,
			Title:  "MediaFire: " + dest,
			URLs:   act.MFItems,
			Config: cfg,
		})
		if err != nil {
			_ = c.sendMessage(ctx, token, chatID, "❌ 建立 MediaFire 任務失敗："+err.Error(), nil)
			return
		}
		_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立 MediaFire 任務 #%d（%d 個檔案，目錄：%s）。", t.ID, len(act.MFItems), dest), nil)

	case "external":
		dest := fmt.Sprintf("ext-%d", time.Now().Unix())
		autoUp := defRemote != ""
		switch mode {
		case "ytdlp":
			t, err := c.tasks.CreateExternal(ctx, tasks.CreateExternalParams{
				Type:  tasks.TypeYtdlp,
				Title: "yt-dlp: " + act.URL,
				URLs:  []tasks.ExternalItem{{URL: act.URL}},
				Config: tasks.Config{
					TargetRemote: defRemote,
					AutoUpload:   autoUp,
					KeepLocal:    true,
					DestName:     dest,
				},
			})
			if err != nil {
				_ = c.sendMessage(ctx, token, chatID, "❌ 建立 yt-dlp 任務失敗："+err.Error(), nil)
				return
			}
			_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立 yt-dlp 任務 #%d。", t.ID), nil)
		case "direct":
			t, err := c.tasks.CreateExternal(ctx, tasks.CreateExternalParams{
				Type:  tasks.TypeDirectLink,
				Title: "直鏈: " + act.URL,
				URLs:  []tasks.ExternalItem{{URL: act.URL}},
				Config: tasks.Config{
					TargetRemote: defRemote,
					AutoUpload:   autoUp,
					KeepLocal:    true,
					DestName:     dest,
				},
			})
			if err != nil {
				_ = c.sendMessage(ctx, token, chatID, "❌ 建立直鏈任務失敗："+err.Error(), nil)
				return
			}
			_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立直鏈任務 #%d。", t.ID), nil)
		case "plugin":
			if c.plugins == nil {
				_ = c.sendMessage(ctx, token, chatID, "❌ 插件系統未啟用。", nil)
				return
			}
			res, err := c.plugins.ResolveURL(ctx, act.URL)
			if err != nil {
				_ = c.sendMessage(ctx, token, chatID, "❌ 插件解析失敗："+err.Error(), nil)
				return
			}
			items := make([]tasks.ExternalItem, 0, len(res.Resources))
			var hdrs map[string]string
			for _, r := range res.Resources {
				items = append(items, tasks.ExternalItem{URL: r.URL, FileName: r.FileName})
				if hdrs == nil && len(r.Headers) > 0 {
					hdrs = r.Headers
				}
			}
			folder := rules.SanitizeSegment(res.Title)
			if folder == "" {
				folder = dest
			}
			t, err := c.tasks.CreateExternal(ctx, tasks.CreateExternalParams{
				Type:  tasks.TypeDirectLink,
				Title: fmt.Sprintf("[%s] %s", res.Plugin, res.Title),
				URLs:  items,
				Config: tasks.Config{
					TargetRemote: defRemote,
					AutoUpload:   autoUp,
					KeepLocal:    true,
					DestName:     folder,
					Headers:      hdrs,
				},
			})
			if err != nil {
				_ = c.sendMessage(ctx, token, chatID, "❌ 建立插件下載任務失敗："+err.Error(), nil)
				return
			}
			_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 插件 %s 解析出 %d 個資源，已建立任務 #%d。", res.Plugin, len(items), t.ID), nil)
		}
	}
}

func (c *Controller) cmdStatus(ctx context.Context, token string, chatID int64) {
	var total, active, completed, failed int
	_ = c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&total)
	_ = c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status IN ('pending','scanning','downloading','extracting','uploading')").Scan(&active)
	_ = c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status='completed'").Scan(&completed)
	_ = c.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status='failed'").Scan(&failed)
	_ = c.sendMessage(ctx, token, chatID,
		fmt.Sprintf("📊 omniarchive 狀態\n總任務：%d\n進行中：%d\n已完成：%d\n失敗：%d", total, active, completed, failed), nil)
}

func (c *Controller) cmdTasks(ctx context.Context, token string, chatID int64) {
	list, err := c.tasks.List(ctx, "", "")
	if err != nil || len(list) == 0 {
		_ = c.sendMessage(ctx, token, chatID, "目前尚無任務記錄。", nil)
		return
	}
	if len(list) > 8 {
		list = list[:8]
	}
	var lines []string
	for _, t := range list {
		lines = append(lines, fmt.Sprintf("#%d [%s] %s (%d/%d)", t.ID, t.Status, t.Title, t.DoneItems, t.TotalItems))
	}
	_ = c.sendMessage(ctx, token, chatID, strings.Join(lines, "\n"), nil)
}

func (c *Controller) cmdRules(ctx context.Context, token string, chatID int64) {
	if c.rules == nil {
		return
	}
	list, err := c.rules.List(ctx)
	if err != nil || len(list) == 0 {
		_ = c.sendMessage(ctx, token, chatID, "目前尚未設定任何自動分類規則。", nil)
		return
	}
	var lines []string
	for _, r := range list {
		st := "停用"
		if r.Enabled {
			st = "啟用"
		}
		lines = append(lines, fmt.Sprintf("#%d [%s] %s (%s: %s → %s:%s)", r.ID, st, r.Name, r.RuleType, r.Pattern, r.TargetRemote, r.TargetPath))
	}
	_ = c.sendMessage(ctx, token, chatID, strings.Join(lines, "\n"), nil)
}

func (c *Controller) cmdWatch(ctx context.Context, token string, chatID int64) {
	if c.monitors == nil {
		return
	}
	list, err := c.monitors.List(ctx)
	if err != nil || len(list) == 0 {
		_ = c.sendMessage(ctx, token, chatID, "目前尚未設定任何頻道監聽。", nil)
		return
	}
	var lines []string
	for _, m := range list {
		st := "停用"
		if m.Enabled {
			st = "啟用"
		}
		lines = append(lines, fmt.Sprintf("#%d [%s] %s（每 %ds，游標 #%d）", m.ID, st, m.Title, m.IntervalSeconds, m.LastMessageID))
	}
	_ = c.sendMessage(ctx, token, chatID, strings.Join(lines, "\n"), nil)
}

func (c *Controller) cmdTransfer(ctx context.Context, token string, chatID int64, args []string) {
	if len(args) < 2 {
		_ = c.sendMessage(ctx, token, chatID, "用法：/transfer <來源remote:路徑> <目標remote:路徑> [可選正則過濾]", nil)
		return
	}
	filter := ""
	if len(args) >= 3 {
		filter = args[2]
	}
	t, err := c.tasks.CreateTransfer(ctx, args[0], args[1], filter)
	if err != nil {
		_ = c.sendMessage(ctx, token, chatID, "❌ 建立跨雲互傳任務失敗："+err.Error(), nil)
		return
	}
	_ = c.sendMessage(ctx, token, chatID, fmt.Sprintf("✅ 已建立跨雲互傳任務 #%d：%s → %s", t.ID, args[0], args[1]), nil)
}

func (c *Controller) readSettingString(ctx context.Context, key string) string {
	var raw string
	if err := c.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&raw); err != nil {
		return ""
	}
	var s string
	if json.Unmarshal([]byte(raw), &s) == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(raw)
}

func (c *Controller) externalProxyURL(ctx context.Context) string {
	var rawList string
	_ = c.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='external.proxies'").Scan(&rawList)
	legacy := c.readSettingString(ctx, "external.proxy")
	if legacy == "" {
		legacy = c.readSettingString(ctx, "mediafire.proxy")
	}
	if entry, ok := external.ResolveProxyEntry(external.ParseProxyListJSON(rawList, legacy), ""); ok {
		return entry.URL
	}
	return ""
}

// mediaFireSettings 讀取 MediaFire 以下載引擎為主的執行期設定。
func (c *Controller) mediaFireSettings(ctx context.Context) external.MediaFireBrowserSettings {
	return external.ParseMediaFireBrowserSettings(
		c.readSettingString(ctx, "mediafire.engine"),
		c.readSettingString(ctx, "mediafire.chrome_mode"),
		c.readSettingString(ctx, "mediafire.chrome_path"),
		c.readSettingInt(ctx, "mediafire.browser_timeout_sec"),
		c.readSettingString(ctx, "mediafire.chrome_headless"),
	)
}

// mediaFireResolveOptions 組裝 Bot 解析 MediaFire 連結的選項；引擎啟用瀏覽器時一併建立工作階段，
// 並回傳必須於結束時呼叫的清理函式。
func (c *Controller) mediaFireResolveOptions(ctx context.Context) (external.MediaFireOptions, func()) {
	opt := external.MediaFireOptions{
		ProxyURL: c.externalProxyURL(ctx),
		Engine:   c.mediaFireSettings(ctx).Engine,
	}
	browser := c.mediaFireSettings(ctx).NewBrowser(opt.ProxyURL, "")
	if browser == nil {
		return opt, func() {}
	}
	// 只在非 nil 時指定，避免把 nil 指標包成「非 nil 的介面」
	opt.Browser = browser
	return opt, func() { _ = browser.Close() }
}

// readSettingInt 讀取整數設定；缺值或無法解析時回傳 0。
func (c *Controller) readSettingInt(ctx context.Context, key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(c.readSettingString(ctx, key)))
	if err != nil {
		return 0
	}
	return n
}

func (c *Controller) defaultUploadRemote(ctx context.Context) string {
	r := strings.TrimSuffix(c.readSettingString(ctx, "upload.default_remote"), ":")
	if r == "" {
		return ""
	}
	p := strings.TrimPrefix(c.readSettingString(ctx, "upload.default_remote_path"), "/")
	if p == "" {
		return r + ":"
	}
	return r + ":" + p
}

func (c *Controller) savePending(k string, act pendingAction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 順手清理超過 30 分鐘的舊暫存
	cutoff := time.Now().Add(-30 * time.Minute)
	for key, v := range c.pending {
		if v.CreatedAt.Before(cutoff) {
			delete(c.pending, key)
		}
	}
	c.pending[k] = act
}

func (c *Controller) takePending(k string) (pendingAction, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.pending[k]
	if ok {
		delete(c.pending, k)
	}
	return v, ok
}

func (c *Controller) getUpdates(ctx context.Context, token string, offset int64) ([]tgUpdate, error) {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?timeout=25&offset=%d", token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		OK          bool       `json:"ok"`
		ErrorCode   int        `json:"error_code"`
		Description string     `json:"description"`
		Result      []tgUpdate `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("telegram bot API HTTP %d", resp.StatusCode)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || !body.OK {
		return nil, fmt.Errorf("telegram bot getUpdates 失敗 (HTTP %d, code=%d): %s", resp.StatusCode, body.ErrorCode, body.Description)
	}
	return body.Result, nil
}

func (c *Controller) sendMessage(ctx context.Context, token string, chatID int64, text string, replyMarkup any) error {
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram sendMessage HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Controller) answerCallback(ctx context.Context, token, callbackID, text string) error {
	b, _ := json.Marshal(map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://api.telegram.org/bot%s/answerCallbackQuery", token), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram answerCallbackQuery HTTP %d", resp.StatusCode)
	}
	return nil
}
