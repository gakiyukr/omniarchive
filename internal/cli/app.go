package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/logging"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// App 為命令執行期的共用依賴集合；各子命令透過 Bootstrap 取得。
type App struct {
	Cfg *config.Config
	Log *slog.Logger
	DB  *database.DB
	Key [crypt.KeySize]byte

	logCloser io.Closer
}

// bootstrapOptions 控制 Bootstrap 行為。
type bootstrapOptions struct {
	// RequireDB 為 true 時：建立資料目錄、開啟資料庫、執行遷移、載入 master key。
	RequireDB bool
}

// Bootstrap 載入配置並裝配 logger / 資料庫 / master key。
// 呼叫方必須在結束時呼叫 App.Close（建議 defer）。
func Bootstrap(f *globalFlags, opt bootstrapOptions) (*App, error) {
	cfg, err := config.Load(config.SearchPath(f.configPath), f.toOverrides())
	if err != nil {
		return nil, err
	}

	logger, logCloser, err := logging.New(logging.Options{
		Level:    cfg.Logging.Level,
		FilePath: filepath.Join(cfg.Paths.Logs, "omniarchive.log"),
	})
	if err != nil {
		return nil, err
	}

	app := &App{Cfg: cfg, Log: logger, logCloser: logCloser}
	if !opt.RequireDB {
		return app, nil
	}

	// 資料目錄 → 資料庫（含遷移）→ master key，任一失敗都需回收已開啟的資源
	if err := cfg.EnsureDataDirs(); err != nil {
		app.Close()
		return nil, err
	}
	db, err := database.Open(cfg.Paths.DB)
	if err != nil {
		app.Close()
		return nil, err
	}
	app.DB = db
	if err := db.Migrate(context.Background()); err != nil {
		app.Close()
		return nil, err
	}
	key, err := crypt.EnsureKey(cfg.Paths.MasterKey)
	if err != nil {
		app.Close()
		return nil, err
	}
	app.Key = key
	app.applySettingsOverrides(context.Background())
	return app, nil
}

// applySettingsOverrides 讀取 Web 設定頁寫入 SQLite settings 表的覆蓋值，
// 使重啟後（包含啟動引導項與上傳預設參數）能實際套用最新設定。
func (a *App) applySettingsOverrides(ctx context.Context) {
	if a.DB == nil || a.Cfg == nil {
		return
	}
	rows, err := a.DB.QueryContext(ctx, "SELECT key, value FROM settings")
	if err != nil {
		return
	}
	defer rows.Close()
	vals := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err == nil {
			vals[k] = v
		}
	}
	parseStr := func(raw string) (string, bool) {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			return s, true
		}
		return raw, true
	}
	parseInt64 := func(raw string) (int64, bool) {
		var n int64
		if err := json.Unmarshal([]byte(raw), &n); err == nil {
			return n, true
		}
		if s, ok := parseStr(raw); ok {
			if v, err := strconv.ParseInt(s, 10, 64); err == nil {
				return v, true
			}
		}
		return 0, false
	}

	if raw, ok := vals["upload.rclone_path"]; ok {
		if s, ok := parseStr(raw); ok && s != "" {
			a.Cfg.Upload.RclonePath = s
		}
	}
	if raw, ok := vals["upload.config_mode"]; ok {
		if s, ok := parseStr(raw); ok && s != "" {
			a.Cfg.Upload.ConfigMode = s
		}
	}
	if raw, ok := vals["upload.transfers"]; ok {
		if n, ok := parseInt64(raw); ok && n > 0 {
			a.Cfg.Upload.Transfers = int(n)
		}
	}
	if raw, ok := vals["upload.bwlimit"]; ok {
		if s, ok := parseStr(raw); ok {
			a.Cfg.Upload.BWLimit = s
		}
	}
	if raw, ok := vals["extract.sevenzip_path"]; ok {
		if s, ok := parseStr(raw); ok && s != "" {
			a.Cfg.Extract.SevenZipPath = s
		}
	}
	if raw, ok := vals["extract.max_extract_size"]; ok {
		if n, ok := parseInt64(raw); ok && n > 0 {
			a.Cfg.Extract.MaxExtractSize = n
		}
	}
	if raw, ok := vals["extract.max_file_count"]; ok {
		if n, ok := parseInt64(raw); ok && n > 0 {
			a.Cfg.Extract.MaxFileCount = int(n)
		}
	}
	if raw, ok := vals["limits.download_workers"]; ok {
		if n, ok := parseInt64(raw); ok && n > 0 {
			a.Cfg.Limits.DownloadWorkers = int(n)
		}
	}
	if raw, ok := vals["limits.min_free_space_mb"]; ok {
		if n, ok := parseInt64(raw); ok && n >= 0 {
			a.Cfg.Limits.MinFreeSpaceMB = n
		}
	}
	if raw, ok := vals["limits.events_retention_days"]; ok {
		if n, ok := parseInt64(raw); ok && n > 0 {
			a.Cfg.Limits.EventsRetentionDays = int(n)
		}
	}
}

// Close 釋放資料庫連線與日誌檔；可安全重複呼叫。
func (a *App) Close() {
	if a.DB != nil {
		_ = a.DB.Close()
		a.DB = nil
	}
	if a.logCloser != nil {
		_ = a.logCloser.Close()
		a.logCloser = nil
	}
}

// uploadConfig 由啟動配置組裝 rclone 客戶端配置。
// 集中於此，避免 run daemon / 前台任務 / uploads 指令各自組裝時漏欄位
// （曾發生 rclone_config_path 只在 Web remotes 端點傳遞，實際上傳讀不到
// 非預設位置的 rclone.conf 的斷鏈）。
func (a *App) uploadConfig() upload.Config {
	return upload.Config{
		Path:             a.Cfg.Upload.RclonePath,
		Mode:             a.Cfg.Upload.ConfigMode,
		RcloneConfigPath: a.Cfg.Upload.RcloneConfigPath,
		Transfers:        a.Cfg.Upload.Transfers,
		BWLimit:          a.Cfg.Upload.BWLimit,
		Retries:          a.Cfg.Upload.Retries,
	}
}

// requireTelegramCredentials 解析 Telegram API 憑證（優先 Web settings 加密表，其次 YAML/env）。
func (a *App) requireTelegramCredentials(ctx context.Context) (config.TelegramConfig, error) {
	creds := service.NewCredentialStore(a.DB, a.Key, a.Cfg.Telegram)
	resolved, err := creds.GetTelegramCredentials(ctx)
	if err != nil {
		return config.TelegramConfig{}, err
	}
	tgCfg := a.Cfg.Telegram
	tgCfg.APIID = resolved.APIID
	tgCfg.APIHash = resolved.APIHash
	return tgCfg, nil
}

// hasTelegramAccess 檢查是否已具備可用的 Telegram 憑證或已啟用賬號卡片。
func (a *App) hasTelegramAccess(ctx context.Context) error {
	creds := service.NewCredentialStore(a.DB, a.Key, a.Cfg.Telegram)
	if creds.CredentialsSet(ctx) {
		return nil
	}
	accounts := service.NewAccountService(a.DB, a.Key, a.Cfg.Paths.AccountSessions, creds, a.Cfg.Telegram, a.Log)
	if n, err := accounts.CountEnabled(ctx); err == nil && n > 0 {
		return nil
	}
	return a.requireTelegramConfig()
}

// requireTelegramConfig 檢查 Telegram API 憑證是否已配置，未配置時回傳教學性錯誤。
func (a *App) requireTelegramConfig() error {
	if a.Cfg.Telegram.APIID == 0 || a.Cfg.Telegram.APIHash == "" {
		return fmt.Errorf(
			"尚未配置 Telegram API 憑證；請於 https://my.telegram.org/apps 申請後，\n" +
				"  於 Web 介面設定，或以配置檔 telegram.api_id / telegram.api_hash 或環境變數\n" +
				"  OMNIARCHIVE_API_ID / OMNIARCHIVE_API_HASH 提供")
	}
	return nil
}

// telegramScanManager 建構當前掃描賬號的 MTProto 管理器並回傳賬號卡片 ID
// （多賬號模式取第一張啟用卡；無卡片時回退舊單 session 並回傳 0）。
// 回傳 ID 讓 ScanService 把 access_hash 寫入/讀取該賬號的 account_chats。
func (a *App) telegramScanManager(ctx context.Context) (int64, *telegram.Manager, error) {
	creds := service.NewCredentialStore(a.DB, a.Key, a.Cfg.Telegram)
	accounts := service.NewAccountService(a.DB, a.Key, a.Cfg.Paths.AccountSessions,
		creds, a.Cfg.Telegram, a.Log)
	accID, mgr, err := accounts.PrimaryManagerWithID(ctx)
	if err != nil {
		return 0, nil, err
	}
	if mgr != nil {
		return accID, mgr, nil
	}
	resolved, err := creds.GetTelegramCredentials(ctx)
	if err != nil {
		return 0, nil, err
	}
	tgCfg := a.Cfg.Telegram
	tgCfg.APIID = resolved.APIID
	tgCfg.APIHash = resolved.APIHash
	mgr, err = telegram.NewManager(tgCfg, a.Cfg.Paths.Session, a.Key, a.Log)
	if err != nil {
		return 0, nil, err
	}
	return 0, mgr, nil
}

// telegramManager 建構當前賬號的 MTProto 管理器（只需連線、不需掃描帳號
// 上下文時使用，例如前景執行下載任務）。
func (a *App) telegramManager(ctx context.Context) (*telegram.Manager, error) {
	_, mgr, err := a.telegramScanManager(ctx)
	return mgr, err
}
