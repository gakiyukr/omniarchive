// Package config 負責載入、合併與驗證 omniarchive 的啟動配置。
//
// 配置優先順序（高 → 低）：
//  1. 命令列旗標（由呼叫方傳入 Overrides）
//  2. 環境變數 OMNIARCHIVE_*（敏感值如 API Hash 僅能由此注入，不落配置檔）
//  3. YAML 配置檔
//  4. 內建預設值
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// 環境變數名稱常數；統一以 OMNIARCHIVE_ 為前綴，避免與其他工具衝突。
const (
	envPrefix          = "OMNIARCHIVE_"
	envListen          = envPrefix + "LISTEN"
	envDataDir         = envPrefix + "DATA_DIR"
	envLogLevel        = envPrefix + "LOG_LEVEL"
	envAPIID           = envPrefix + "API_ID"
	envAPIHash         = envPrefix + "API_HASH"
	envDeviceModel     = envPrefix + "DEVICE_MODEL"
	envRclonePath      = envPrefix + "RCLONE_PATH"
	envRcloneCfgPath   = envPrefix + "RCLONE_CONFIG_PATH"
	envUploadMode      = envPrefix + "UPLOAD_MODE"
	envSevenZip        = envPrefix + "SEVENZIP_PATH"
	envDownloadWorkers = envPrefix + "DOWNLOAD_WORKERS"
	envUploadWorkers   = envPrefix + "UPLOAD_WORKERS"

	// OIDC SSO（secret 僅經環境變數或 Web 設定注入，不落 YAML）
	envOIDCEnabled      = envPrefix + "OIDC_ENABLED"
	envOIDCIssuer       = envPrefix + "OIDC_ISSUER"
	envOIDCClientID     = envPrefix + "OIDC_CLIENT_ID"
	envOIDCClientSecret = envPrefix + "OIDC_CLIENT_SECRET"
	envOIDCRedirectURL  = envPrefix + "OIDC_REDIRECT_URL"
	envOIDCScopes       = envPrefix + "OIDC_SCOPES"
	envOIDCClaim        = envPrefix + "OIDC_USERNAME_CLAIM"
	envOIDCAllowed      = envPrefix + "OIDC_ALLOWED_EMAILS"
	envRequireVerified  = envPrefix + "OIDC_REQUIRE_EMAIL_VERIFIED"
	envOwnerEmail       = envPrefix + "OWNER_EMAIL"
)

// legacyEnvPrefix 為改名前（tg-archive）的環境變數前綴。新前綴未設定時回退讀取，
// 讓既有部署的環境檔不必立即遷移；新舊同時存在時以新前綴為準。
const legacyEnvPrefix = "TG_ARCHIVE_"

// envGet 讀取環境變數：優先新前綴 OMNIARCHIVE_，未設定時回退舊前綴 TG_ARCHIVE_。
func envGet(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	if strings.HasPrefix(name, envPrefix) {
		return os.Getenv(legacyEnvPrefix + strings.TrimPrefix(name, envPrefix))
	}
	return ""
}

// 上傳配置模式；對應架構文件 §7.5 的 rclone 雙模式設計。
const (
	// ModeUserConfig（預設）：不傳 --config，rclone 讀取用戶既有配置；
	// 本程序只發起讀取與傳輸命令，永不修改用戶配置。
	ModeUserConfig = "user_config"
	// ModeIsolated：--config ""（記憶體配置）+ RCLONE_CONFIG_* 環境變數注入憑證；
	// 此模式下用戶既有 Remote 不可見。
	ModeIsolated = "isolated"
)

// Config 為 omniarchive 的完整啟動配置。
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Auth     AuthConfig     `yaml:"auth"`
	Telegram TelegramConfig `yaml:"telegram"`
	Storage  StorageConfig  `yaml:"storage"`
	Limits   LimitsConfig   `yaml:"limits"`
	Upload   UploadConfig   `yaml:"upload"`
	Extract  ExtractConfig  `yaml:"extract"`
	Logging  LoggingConfig  `yaml:"logging"`

	// Paths 為由 DataDir 派生的檔案路徑集合；不參與 YAML 序列化，
	// 由 Normalize 統一填充，其他模組一律從此讀取路徑，不得自行拼接。
	Paths Paths `yaml:"-"`
}

// ServerConfig 定義 Web API 監聽與部署語意（Phase 7 使用，此處僅定義結構）。
type ServerConfig struct {
	Listen string `yaml:"listen"` // 預設僅監聽本機回環位址
	TLS    bool   `yaml:"tls"`    // 部署於 TLS 反向代理之後時設 true，啟用 Cookie Secure 標記
}

// AuthConfig 定義 Web 認證參數（網頁僅接受 OIDC SSO）。
// 舊設定鍵 username / rescue_password / local_login_enabled 會被 YAML 解析
// 安全忽略，不再有效；應急登入改由 CLI 一次性連結提供。
type AuthConfig struct {
	// OwnerEmail 為唯一允許登入的所有者信箱；可於 OOBE / Web 設定頁保存（settings 優先），
	// 此處與 OMNIARCHIVE_OWNER_EMAIL 僅作 fallback 預設。
	OwnerEmail string `yaml:"owner_email"`
	// RequireEmailVerified 要求 IdP 明確回報 email_verified=true（JSON 布林）；
	// 預設 true，可於 Web 設定頁覆蓋。
	RequireEmailVerified bool       `yaml:"require_email_verified"`
	OIDC                 OIDCConfig `yaml:"oidc"`
	SessionMaxHours      int        `yaml:"session_max_hours"`
	IdleMaxMinutes       int        `yaml:"idle_max_minutes"`
	MaxLoginFailures     int        `yaml:"max_login_failures"`
	LockoutMinutes       int        `yaml:"lockout_minutes"`
}

// OIDCConfig 定義 SSO（OpenID Connect）認證參數。
// ClientSecret 可設於配置檔（建議 0600 權限）、環境變數 OMNIARCHIVE_OIDC_CLIENT_SECRET，
// 或在 Web 設定頁保存（AES-256-GCM 加密存於 settings，優先於此處）。
type OIDCConfig struct {
	Enabled       bool     `yaml:"enabled"`
	Issuer        string   `yaml:"issuer"`
	ClientID      string   `yaml:"client_id"`
	ClientSecret  string   `yaml:"client_secret"`
	RedirectURL   string   `yaml:"redirect_url"`
	Scopes        []string `yaml:"scopes"`
	UsernameClaim string   `yaml:"username_claim"`
	// AllowedEmails 為空代表不限制（單人使用情境）。
	AllowedEmails []string `yaml:"allowed_emails"`
}

// TelegramConfig 定義 MTProto 帳號參數（https://my.telegram.org/apps 取得）。
type TelegramConfig struct {
	APIID       int    `yaml:"api_id"`
	APIHash     string `yaml:"api_hash"` // 敏感值；建議以環境變數注入
	DeviceModel string `yaml:"device_model"`
	LangCode    string `yaml:"lang_code"`
}

// StorageConfig 僅儲存資料根目錄；其餘路徑由 Normalize 派生，
// 避免配置檔中出現大量冗餘且可能互相矛盾的路徑欄位。
type StorageConfig struct {
	DataDir  string `yaml:"data_dir"`
	FilesDir string `yaml:"files_dir"` // 用戶檔案根目錄（任務 dest_name 落此）；空 = <data_dir>/files
}

// LimitsConfig 控制各階段併發與節流。
type LimitsConfig struct {
	DownloadWorkers     int   `yaml:"download_workers"`      // 任務級併發（同時執行任務數）
	UploadWorkers       int   `yaml:"upload_workers"`        // 上傳階段併發
	ScanPageIntervalMS  int   `yaml:"scan_page_interval_ms"` // 歷史掃描分頁間隔，預防 FloodWait
	MinFreeSpaceMB      int64 `yaml:"min_free_space_mb"`     // 下載目錄最低可用空間；不足暫停任務
	EventsRetentionDays int   `yaml:"events_retention_days"` // 事件流保留天數
}

// UploadConfig 控制 rclone 調用方式與傳輸參數。
type UploadConfig struct {
	RclonePath string `yaml:"rclone_path"`
	ConfigMode string `yaml:"config_mode"` // user_config（預設）| isolated
	// RcloneConfigPath 為 rclone 配置檔明確路徑（服務帳號無法讀用戶預設
	// 位置時使用，如 /etc/omniarchive/rclone.conf）；空 = rclone 預設搜尋。
	RcloneConfigPath string `yaml:"rclone_config_path"`
	Transfers        int    `yaml:"transfers"`
	BWLimit          string `yaml:"bwlimit"` // rclone --bwlimit 語法（bytes/s，如 10M）；空 = 不限速
	Retries          int    `yaml:"retries"`
}

// ExtractConfig 控制 7zz 解壓與 Zip Bomb 防護上限。
type ExtractConfig struct {
	SevenZipPath   string `yaml:"sevenzip_path"`
	MaxExtractSize int64  `yaml:"max_extract_size"` // 單一壓縮包解壓後總大小上限（位元組）
	MaxFileCount   int    `yaml:"max_file_count"`   // 單一壓縮包條目數上限
}

// LoggingConfig 定義日誌等級與輸出目錄。
type LoggingConfig struct {
	Level string `yaml:"level"` // debug|info|warn|error
	Dir   string `yaml:"dir"`   // 空 = <data_dir>/logs
}

// Paths 為資料目錄內的派生路徑。
type Paths struct {
	ConfigFile string // 實際載入的配置檔路徑（可能為空 = 全預設）
	DB         string
	MasterKey  string
	Session    string
	// AccountSessions 為多賬號卡片的 session 檔根目錄（<data_dir>/sessions，
	// 每張卡片一份 <id>.enc）。舊單賬號的 Session 保留作為遷移來源與回退。
	AccountSessions string
	Downloads       string
	Extract         string
	Temp            string
	Logs            string
	Files           string // 用戶檔案根目錄（dest_name 任務的產物落此）
}

// Default 回傳內建預設配置；data_dir 相對當前工作目錄，部署時以配置檔或旗標覆寫。
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Listen: "127.0.0.1:8080",
		},
		Auth: AuthConfig{
			RequireEmailVerified: true,
			SessionMaxHours:      24,
			IdleMaxMinutes:       60,
			MaxLoginFailures:     5,
			LockoutMinutes:       15,
			OIDC: OIDCConfig{
				Scopes:        []string{"openid", "profile", "email"},
				UsernameClaim: "preferred_username",
			},
		},
		Telegram: TelegramConfig{
			DeviceModel: "omniarchive",
			LangCode:    "en",
		},
		Storage: StorageConfig{
			DataDir: "data",
		},
		Limits: LimitsConfig{
			DownloadWorkers:     3,
			UploadWorkers:       2,
			ScanPageIntervalMS:  2000,
			MinFreeSpaceMB:      1024,
			EventsRetentionDays: 7,
		},
		Upload: UploadConfig{
			RclonePath: "rclone",
			ConfigMode: ModeUserConfig,
			Transfers:  4,
			Retries:    3,
		},
		Extract: ExtractConfig{
			SevenZipPath:   "7zz",
			MaxExtractSize: 20 << 30, // 20 GiB
			MaxFileCount:   100000,
		},
		Logging: LoggingConfig{
			Level: "info",
		},
	}
}

// Overrides 承載命令列旗標覆蓋（最高優先順序）；空值表示不覆蓋。
type Overrides struct {
	DataDir  string
	LogLevel string
}

func (o Overrides) apply(c *Config) {
	if o.DataDir != "" {
		c.Storage.DataDir = o.DataDir
	}
	if o.LogLevel != "" {
		c.Logging.Level = o.LogLevel
	}
}

// Load 依優先順序載入配置並完成 Normalize。
// yamlPath 為空時直接使用預設值 + 環境變數；配置檔不存在會回傳錯誤（呼叫方先用 SearchPath 探測）。
func Load(yamlPath string, ov Overrides) (*Config, error) {
	cfg := Default()
	if yamlPath != "" {
		data, err := os.ReadFile(yamlPath)
		if err != nil {
			return nil, fmt.Errorf("讀取配置檔失敗: %w", err)
		}
		// 直接 Unmarshal 進預設值物件：YAML 中未出現的欄位保留預設
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("解析配置檔 %s 失敗: %w", yamlPath, err)
		}
	}
	applyEnv(cfg)
	ov.apply(cfg)
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	cfg.Paths.ConfigFile = yamlPath
	return cfg, nil
}

// SearchPath 依序探測配置檔位置：旗標 > OMNIARCHIVE_CONFIG > 工作目錄 > 系統目錄。
// 找不到時回傳空字串（表示使用全預設值）。
func SearchPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := envGet(envPrefix + "CONFIG"); v != "" {
		return v
	}
	candidates := []string{"config.yaml", "config.yml"}
	if runtime.GOOS != "windows" {
		// 舊路徑 /etc/tg-archive 作為改名前的相容 fallback
		candidates = append(candidates,
			"/etc/omniarchive/config.yaml", "/etc/tg-archive/config.yaml")
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// applyEnv 以 OMNIARCHIVE_*（舊前綴 TG_ARCHIVE_* 相容）環境變數覆蓋配置。
func applyEnv(c *Config) {
	setStr := func(env string, dst *string) {
		if v := envGet(env); v != "" {
			*dst = v
		}
	}
	setInt := func(env string, dst *int) {
		if v := envGet(env); v != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				*dst = n
			}
		}
	}
	setBool := func(env string, dst *bool) {
		if v := strings.TrimSpace(envGet(env)); v != "" {
			*dst = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		}
	}
	setList := func(env string, dst *[]string) {
		v := strings.TrimSpace(envGet(env))
		if v == "" {
			return
		}
		var out []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		*dst = out
	}
	setStr(envListen, &c.Server.Listen)
	setStr(envDataDir, &c.Storage.DataDir)
	setStr(envLogLevel, &c.Logging.Level)
	setStr(envAPIHash, &c.Telegram.APIHash)
	setStr(envDeviceModel, &c.Telegram.DeviceModel)
	setStr(envRclonePath, &c.Upload.RclonePath)
	setStr(envRcloneCfgPath, &c.Upload.RcloneConfigPath)
	setStr(envUploadMode, &c.Upload.ConfigMode)
	setStr(envSevenZip, &c.Extract.SevenZipPath)
	if v := envGet(envAPIID); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			c.Telegram.APIID = n
		}
	}
	setInt(envDownloadWorkers, &c.Limits.DownloadWorkers)
	setInt(envUploadWorkers, &c.Limits.UploadWorkers)

	// OIDC 與所有者身分（secret 可由環境變數或 Web 設定覆蓋配置檔）
	setBool(envOIDCEnabled, &c.Auth.OIDC.Enabled)
	setStr(envOIDCIssuer, &c.Auth.OIDC.Issuer)
	setStr(envOIDCClientID, &c.Auth.OIDC.ClientID)
	setStr(envOIDCClientSecret, &c.Auth.OIDC.ClientSecret)
	setStr(envOIDCRedirectURL, &c.Auth.OIDC.RedirectURL)
	setStr(envOIDCClaim, &c.Auth.OIDC.UsernameClaim)
	setList(envOIDCScopes, &c.Auth.OIDC.Scopes)
	setList(envOIDCAllowed, &c.Auth.OIDC.AllowedEmails)
	setStr(envOwnerEmail, &c.Auth.OwnerEmail)
	setBool(envRequireVerified, &c.Auth.RequireEmailVerified)
}

// Normalize 派生路徑並驗證關鍵欄位；Load 內部已自動呼叫。
func (c *Config) Normalize() error {
	if c.Storage.DataDir == "" {
		c.Storage.DataDir = "data"
	}
	if !filepath.IsAbs(c.Storage.DataDir) {
		abs, err := filepath.Abs(c.Storage.DataDir)
		if err != nil {
			return fmt.Errorf("解析資料目錄失敗: %w", err)
		}
		c.Storage.DataDir = abs
	}
	d := c.Storage.DataDir
	// 資料庫檔名改為 omniarchive.db；若舊檔 tg-archive.db 已存在且新檔尚未建立，
	// 沿用舊檔避免既有部署資料遺失（可手動改名搬遷）。
	dbPath := filepath.Join(d, "omniarchive.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		legacy := filepath.Join(d, "tg-archive.db")
		if _, lerr := os.Stat(legacy); lerr == nil {
			dbPath = legacy
		}
	}
	c.Paths = Paths{
		DB:              dbPath,
		MasterKey:       filepath.Join(d, "master.key"),
		Session:         filepath.Join(d, "session.enc"),
		AccountSessions: filepath.Join(d, "sessions"),
		Downloads:       filepath.Join(d, "downloads"),
		Extract:         filepath.Join(d, "extract"),
		Temp:            filepath.Join(d, "tmp"),
		Logs:            filepath.Join(d, "logs"),
		Files:           filepath.Join(d, "files"),
	}
	// files_dir 明確配置時覆蓋派生值（部署場景：/var/lib/omniarchive/files）
	if c.Storage.FilesDir != "" {
		fd, ferr := filepath.Abs(c.Storage.FilesDir)
		if ferr != nil {
			return fmt.Errorf("解析 files_dir 失敗: %w", ferr)
		}
		c.Paths.Files = fd
	}
	if c.Logging.Dir != "" {
		// 明確配置的日誌目錄優先於派生值（部署場景：/var/log/omniarchive）
		c.Paths.Logs = c.Logging.Dir
	}

	switch c.Upload.ConfigMode {
	case "", ModeUserConfig:
		c.Upload.ConfigMode = ModeUserConfig
	case ModeIsolated:
	default:
		return fmt.Errorf("無效的 upload.config_mode %q（僅支援 %s / %s）",
			c.Upload.ConfigMode, ModeUserConfig, ModeIsolated)
	}

	c.Auth.OwnerEmail = oidc.NormalizeEmail(c.Auth.OwnerEmail)
	if err := normalizeOIDC(&c.Auth.OIDC, c.Auth.OwnerEmail, c.Auth.RequireEmailVerified); err != nil {
		return err
	}

	if c.Limits.DownloadWorkers <= 0 {
		c.Limits.DownloadWorkers = 1
	}
	if c.Limits.UploadWorkers <= 0 {
		c.Limits.UploadWorkers = 1
	}
	if c.Limits.ScanPageIntervalMS < 0 {
		c.Limits.ScanPageIntervalMS = 0
	}
	if c.Limits.MinFreeSpaceMB < 0 {
		c.Limits.MinFreeSpaceMB = 1024
	}
	if c.Limits.EventsRetentionDays <= 0 {
		c.Limits.EventsRetentionDays = 7
	}
	if c.Upload.Transfers <= 0 {
		c.Upload.Transfers = 4
	}
	if c.Upload.Retries <= 0 {
		c.Upload.Retries = 3
	}
	if c.Extract.MaxExtractSize <= 0 {
		c.Extract.MaxExtractSize = 20 << 30
	}
	if c.Extract.MaxFileCount <= 0 {
		c.Extract.MaxFileCount = 100000
	}
	if c.Auth.SessionMaxHours <= 0 {
		c.Auth.SessionMaxHours = 24
	}
	if c.Auth.IdleMaxMinutes <= 0 {
		c.Auth.IdleMaxMinutes = 60
	}
	if c.Auth.MaxLoginFailures <= 0 {
		c.Auth.MaxLoginFailures = 5
	}
	if c.Auth.LockoutMinutes <= 0 {
		c.Auth.LockoutMinutes = 15
	}
	return nil
}

// EnsureDataDirs 建立資料目錄結構（冪等）；0o750 權限適用 Linux 部署，Windows 忽略。
func (c *Config) EnsureDataDirs() error {
	for _, dir := range []string{
		c.Storage.DataDir, c.Paths.Downloads, c.Paths.Extract, c.Paths.Temp, c.Paths.Logs, c.Paths.Files,
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("建立目錄 %s 失敗: %w", dir, err)
		}
	}
	return nil
}

// Redacted 回傳供展示的配置副本：敏感欄位以遮罩取代，僅用於 config show 與除錯輸出。
func (c *Config) Redacted() *Config {
	cp := *c
	if cp.Telegram.APIHash != "" {
		cp.Telegram.APIHash = "***"
	}
	return &cp
}

// ExampleYAML 回傳帶註解的示例配置（config --example 與 init --write-config 使用）。
func ExampleYAML() string {
	return `# omniarchive 啟動引導配置。
# 注意：本檔僅承擔進程啟動引導；運行時設置（併發、限速等）存於 SQLite，
# 以 omniarchive config show / Web UI（Phase 7）查詢與熱更新。
#
# 敏感值建議以環境變數注入而不寫入本檔：
#   OMNIARCHIVE_API_ID / OMNIARCHIVE_API_HASH  — Telegram API 憑證
#
# 網頁僅接受 OIDC SSO 登入，沒有本地密碼入口。首次設定於 Web（OOBE）完成，
# 之後可於 Web「設定 → 帳戶安全」修改（settings 優先於本檔與環境變數）。
# SSO 損壞時在伺服器執行 omniarchive admin emergency-login 取得一次性應急連結。

server:
  # 預設僅監聽本機回環；對外提供服務時請以 TLS 反向代理轉發
  listen: 127.0.0.1:8080
  # 位於 TLS 反向代理之後時設為 true（啟用 Cookie Secure 標記）
  tls: false

auth:
  # 唯一允許登入的所有者信箱（OOBE / Web 設定頁保存的值優先於此處；
  # 亦可經 OMNIARCHIVE_OWNER_EMAIL 注入作為 fallback）。
  owner_email: ""
  # 要求 IdP 在 ID Token 或 UserInfo 明確宣告 email_verified=true（JSON 布林）；
  # 預設 true，可經 OMNIARCHIVE_OIDC_REQUIRE_EMAIL_VERIFIED 或 Web 設定覆蓋。
  require_email_verified: true
  # SSO（OpenID Connect）。client_secret 可設於此處（建議 0600 權限），
  # 或經 OMNIARCHIVE_OIDC_CLIENT_SECRET 環境變數，或在 Web「設定 → 帳戶安全」填寫
  #（Web 保存值以 AES-256-GCM 加密存於 settings，優先於本檔）。
  oidc:
    enabled: false
    issuer: https://auth.example.com/application/o/omniarchive/
    client_id: omniarchive
    client_secret: ""
    redirect_url: https://tg.example.com/api/auth/oidc/callback
    scopes: [openid, profile, email]
    username_claim: preferred_username
    allowed_emails: []
  session_max_hours: 24
  idle_max_minutes: 60
  max_login_failures: 5
  lockout_minutes: 15

telegram:
  # 於 https://my.telegram.org/apps 申請；建議以環境變數注入 api_hash
  api_id: 0
  api_hash: ""
  device_model: omniarchive
  lang_code: en

storage:
  # 資料根目錄：資料庫、master key、加密 session、下載與解壓暫存皆置於此
  data_dir: /var/lib/omniarchive
  # 使用者檔案根目錄（dest_name 任務產物落 <files_dir>/<名稱>/）；留空 = <data_dir>/files
  # files_dir: /var/lib/omniarchive/files

limits:
  download_workers: 3
  upload_workers: 2
  # 歷史掃描分頁間隔（毫秒），預防 FloodWait
  scan_page_interval_ms: 2000

upload:
  rclone_path: /usr/bin/rclone
  # user_config（預設）: 只讀使用 rclone 既有配置，永不修改
  # isolated: --config "" 記憶體模式 + RCLONE_CONFIG_* 環境變數注入（用戶 Remote 不可見）
  config_mode: user_config
  # 服務帳號讀不到 ~/.config/rclone/rclone.conf 時指定明確路徑（如 /etc/omniarchive/rclone.conf）；
  # 亦可透過 OMNIARCHIVE_RCLONE_CONFIG_PATH 注入；留空 = rclone 預設搜尋
  rclone_config_path: ""
  transfers: 4
  # 限速（rclone --bwlimit 語法，bytes/s，如 10M）；留空不限
  bwlimit: ""
  retries: 3

extract:
  sevenzip_path: /usr/bin/7zz
  # Zip Bomb 防護：單一壓縮包解壓後總大小與條目數上限
  max_extract_size: 21474836480   # 20 GiB
  max_file_count: 100000

logging:
  level: info
  # 日誌目錄；留空使用 <data_dir>/logs
  # dir: /var/log/omniarchive
`
}

// normalizeOIDC 以 internal/oidc 的共用規則補齊預設值並驗證必填欄位，
// 確保 config 檔與 Web 保存的行為一致。
func normalizeOIDC(o *OIDCConfig, ownerEmail string, requireEmailVerified bool) error {
	c := oidc.Config{
		Enabled:              o.Enabled,
		Issuer:               o.Issuer,
		ClientID:             o.ClientID,
		ClientSecret:         o.ClientSecret,
		RedirectURL:          o.RedirectURL,
		Scopes:               o.Scopes,
		UsernameClaim:        o.UsernameClaim,
		AllowedEmails:        o.AllowedEmails,
		OwnerEmail:           ownerEmail,
		RequireEmailVerified: requireEmailVerified,
	}
	if err := oidc.Normalize(&c); err != nil {
		return err
	}
	o.Issuer = c.Issuer
	o.ClientID = c.ClientID
	o.ClientSecret = c.ClientSecret
	o.RedirectURL = c.RedirectURL
	o.Scopes = c.Scopes
	o.UsernameClaim = c.UsernameClaim
	o.AllowedEmails = c.AllowedEmails
	return nil
}
