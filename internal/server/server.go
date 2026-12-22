// Package server 實作 Web 管理 API 與靜態資源服務（架構 §7）。
// 認證：HttpOnly Cookie + SameSite=Strict + CSRF 雙重驗證 + 登入限流；
// 本包僅做協議層（驗證/序列化/脫敏），業務一律呼叫 Service Layer。
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/tg-archive/internal/bot"
	"github.com/gakiyukr/tg-archive/internal/config"
	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/database"
	"github.com/gakiyukr/tg-archive/internal/external"
	"github.com/gakiyukr/tg-archive/internal/nodes"
	"github.com/gakiyukr/tg-archive/internal/notify"
	"github.com/gakiyukr/tg-archive/internal/plugins"
	"github.com/gakiyukr/tg-archive/internal/rules"
	"github.com/gakiyukr/tg-archive/internal/service"
	"github.com/gakiyukr/tg-archive/internal/tasks"
)

// Cookie / 表頭常數（架構 §7.1）。
const (
	sessionCookie = "tgarch_session"
	csrfCookie    = "tgarch_csrf"
	csrfHeader    = "X-CSRF-Token"
)

// Server 為 HTTP 伺服器依賴集合。
type Server struct {
	cfg *config.Config
	log *slog.Logger
	db  *database.DB
	key [crypt.KeySize]byte

	// Telegram 憑證與互動式登入（Web 填寫憑證/掃碼/手機號流程）
	credStore *service.CredentialStore
	accounts  *service.AccountService
	loginSvc  *service.TelegramLoginService
	// 本地檔案管理（列表與使用者確認後的清理）
	localFiles *service.LocalFileService
	// 頻道增量監聽
	monitors *service.MonitorService
	// 自動分類規則、JS 解析器插件、Helper Bots 加速池、通知派發與 Telegram Bot 遙控器
	rules      *rules.Service
	parsers    *plugins.Service
	helperBots *service.HelperBotService
	notifier   *notify.Service
	botCtrl    *bot.Controller
	// nodes 管理分散式子節點、租約與最小權限工單派發
	nodes *nodes.Service
	// taskSvc 為全 Server 共用（與 run 的 Scheduler 共用時可即時取消在途 Worker）；
	// 不再每個請求新建 Service，否則 Pause/Cancel 的 activeRuns 註冊表互相看不到。
	taskSvcMu sync.Mutex
	taskSvc   *tasks.Service
	// rcloneMu 串行化 rclone.conf 的讀寫修改，防止併發請求互相覆蓋。
	rcloneMu sync.Mutex
	// browserInstaller 管理背景一鍵下載安裝 Chrome for Testing 的狀態與互斥鎖。
	browserInstallerMu sync.Mutex
	browserInstaller   *external.ChromeInstaller
	// toolInstallers 管理可選依賴模組（7z / aria2 / yt-dlp / rclone）的背景安裝狀態。
	toolInstallersMu sync.Mutex
	toolInstallers   *external.ToolInstallerManager
	// aria2Daemon 管理程式託管的本機 Aria2 RPC 守護進程。
	aria2DaemonMu sync.Mutex
	aria2Daemon   *external.ManagedAria2Daemon
	// telegraphAPIBase 覆蓋 telegra.ph API 前綴（測試用；空 = 官方端點）
	telegraphAPIBase string
	// startedAt 記錄進程啟動時間（供 /api/system/info 計算運行時長）
	startedAt time.Time
	// restartFn 供 /api/system/restart 與 /api/system/update 觸發優雅關機並重啟
	restartFn func()
}

// SetRestartHook 注入優雅重啟回呼（由 cli/run.go 掛載，確保關閉 DB 後以非零碼退出觸發 systemd Restart=on-failure）。
func (s *Server) SetRestartHook(fn func()) {
	s.restartFn = fn
}

// triggerRestart 先刷出 HTTP 回應，再異步執行優雅重啟（或以非零碼 42 退出觸發 systemd Restart=on-failure）。
func (s *Server) triggerRestart(w http.ResponseWriter) {
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	fn := s.restartFn
	go func() {
		time.Sleep(800 * time.Millisecond)
		if fn != nil {
			fn()
			return
		}
		os.Exit(42)
	}()
}

// New 建立伺服器（含管理員密碼確保邏輯）。
func New(cfg *config.Config, log *slog.Logger, db *database.DB, key [crypt.KeySize]byte) (*Server, error) {
	s := &Server{cfg: cfg, log: log, db: db, key: key, startedAt: time.Now()}
	s.credStore = service.NewCredentialStore(db, key, cfg.Telegram)
	s.accounts = service.NewAccountService(db, key, cfg.Paths.AccountSessions,
		s.credStore, cfg.Telegram, log)
	// 啟動遷移：舊單賬號 session.enc 轉為第一張賬號卡片（冪等）
	if err := s.accounts.MigrateLegacySession(context.Background(), cfg.Paths.Session); err != nil {
		log.Warn("舊 session 遷移為賬號卡片失敗（單賬號模式仍可用）", "error", err)
	}
	s.loginSvc = service.NewTelegramLoginService(s.credStore, s.accounts,
		cfg.Paths.Temp, key, cfg.Telegram, log)
	s.taskSvc = tasks.NewService(db)
	s.monitors = service.NewMonitorService(db, s.taskSvc,
		service.NewAccountPool(s.accounts), nil, log)
	s.rules = rules.NewService(db)
	s.parsers = plugins.NewService(db, log)
	s.helperBots = service.NewHelperBotService(db, key)
	s.notifier = notify.NewService(db, key, log)
	s.botCtrl = bot.NewController(bot.Deps{
		DB: db, Key: key, Tasks: s.taskSvc, Rules: s.rules,
		Monitors: s.monitors, Plugins: s.parsers, Log: log,
	})
	s.localFiles = service.NewLocalFileService(db, log,
		cfg.Paths.Files, cfg.Paths.Downloads, cfg.Paths.Extract, cfg.Paths.Temp)
	s.nodes = nodes.NewService(db, key, cfg, s.taskSvc, s.accounts,
		service.NewPasswordService(db, key, log), log)
	if err := s.ensureAdminPassword(); err != nil {
		return nil, err
	}
	if err := s.prepareSchema(); err != nil {
		return nil, err
	}
	return s, nil
}

// SetMonitorService 注入共用的頻道監聽服務（讓 Web 手動檢查與背景輪詢共用同一互斥鎖）。
func (s *Server) SetMonitorService(m *service.MonitorService) {
	if m != nil {
		s.monitors = m
	}
}

// SetAutomationServices 注入與 run daemon 共用的規則、插件、通知與 Bot 服務。
func (s *Server) SetAutomationServices(rs *rules.Service, ps *plugins.Service, hb *service.HelperBotService, ns *notify.Service, bc *bot.Controller) {
	if rs != nil {
		s.rules = rs
	}
	if ps != nil {
		s.parsers = ps
	}
	if hb != nil {
		s.helperBots = hb
	}
	if ns != nil {
		s.notifier = ns
	}
	if bc != nil {
		s.botCtrl = bc
	}
}

// SetTaskService 注入與 Scheduler 共用的任務服務：Web 的 Pause/Cancel
// 必須取消同一個 Service 的 activeRuns，才能即時中斷在途 Worker。
// 必須在 Handler 開始服務前呼叫。
func (s *Server) SetTaskService(svc *tasks.Service) {
	if svc == nil {
		return
	}
	s.taskSvcMu.Lock()
	s.taskSvc = svc
	s.taskSvcMu.Unlock()
}

// SetNodeService 注入與 Scheduler 共用的分散式子節點服務。
func (s *Server) SetNodeService(ns *nodes.Service) {
	if ns != nil {
		s.nodes = ns
	}
}

// ensureAdminPassword 確保管理員密碼可用：
// 環境變數 TG_ARCHIVE_ADMIN_PASSWORD > 配置已注入值 > data/admin_password.txt
// （首次啟動生成隨機密碼，0600，並提示路徑）。
func (s *Server) ensureAdminPassword() error {
	// Web 修改過的密碼存於 settings（加密），優先於啟動配置；
	// 此時不應再生成明文檔案，否則會留下一個已失效卻看似可用的密碼檔。
	// db 為 nil 時（單元測試直接建 Server）跳過查詢。
	if s.db != nil {
		if enc := strings.TrimSpace(s.settingString(context.Background(), settingAdminPasswordEnc)); enc != "" {
			return nil
		}
	}
	if s.cfg.Auth.AdminPassword != "" {
		return nil
	}
	path := filepath.Join(s.cfg.Storage.DataDir, adminPasswordFile)
	if data, err := os.ReadFile(path); err == nil {
		if pw := strings.TrimRight(string(data), "\r\n"); pw != "" {
			s.cfg.Auth.AdminPassword = pw
			return nil
		}
	}
	// 生成 24 字元隨機密碼
	pw, err := randomPassword(24)
	if err != nil {
		return fmt.Errorf("server: 生成管理員密碼失敗: %w", err)
	}
	if err := os.WriteFile(path, []byte(pw), 0o600); err != nil {
		return fmt.Errorf("server: 寫入管理員密碼檔失敗: %w", err)
	}
	s.cfg.Auth.AdminPassword = pw
	s.log.Warn("已生成 Web 管理員初始密碼（請立即查閱並妥善保存）", "path", path)
	return nil
}

// prepareSchema 建立認證相關表（sessions/auth_attempts 已在遷移檔中，
// 此處僅確認存在性；遷移由 CLI Bootstrap 執行，本函式防禦性重複確認）。
func (s *Server) prepareSchema() error {
	var n int
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sessions'").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errors.New("server: sessions 表不存在（請先執行 tg-archive init）")
	}
	return nil
}

// Handler 構建完整 HTTP 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 健康檢查：無需認證
	mux.HandleFunc("GET /api/health", s.handleHealth)

	// Telegram（憑證與互動式登入）
	mux.Handle("GET /api/telegram/status", s.requireAuth(s.handleTelegramStatus))
	mux.Handle("GET /api/telegram/accounts", s.requireAuth(s.handleAccountsList))
	mux.Handle("POST /api/telegram/accounts/{id}/toggle", s.requireAuthCSRF(s.handleAccountToggle))
	mux.Handle("DELETE /api/telegram/accounts/{id}", s.requireAuthCSRF(s.handleAccountRemove))
	mux.Handle("PUT /api/telegram/accounts/{id}/credentials", s.requireAuthCSRF(s.handleAccountCredentials))
	mux.Handle("POST /api/telegram/accounts/{id}/sync-chats", s.requireAuthCSRF(s.handleAccountSyncChats))
	mux.Handle("PUT /api/telegram/accounts/{id}/bind-node", s.requireAuthCSRF(s.handleAccountBindNode))
	mux.Handle("PUT /api/telegram/credentials", s.requireAuthCSRF(s.handleTelegramCredentialsPut))
	mux.Handle("POST /api/telegram/login/phone", s.requireAuthCSRF(s.handleTelegramLoginPhone))
	mux.Handle("POST /api/telegram/login/qr", s.requireAuthCSRF(s.handleTelegramLoginQR))
	mux.Handle("GET /api/telegram/login/state", s.requireAuth(s.handleTelegramLoginState))
	mux.Handle("POST /api/telegram/login/code", s.requireAuthCSRF(s.handleTelegramLoginCode))
	mux.Handle("POST /api/telegram/login/password", s.requireAuthCSRF(s.handleTelegramLoginPassword))
	mux.Handle("POST /api/telegram/login/cancel", s.requireAuthCSRF(s.handleTelegramLoginCancel))
	mux.Handle("POST /api/telegram/logout", s.requireAuthCSRF(s.handleTelegramLogout))
	mux.Handle("POST /api/telegram/tdata", s.requireAuthCSRF(s.handleTelegramTDDataUpload))
	mux.Handle("POST /api/tasks/{id}/upload", s.requireAuthCSRF(s.handleTaskUpload))
	mux.Handle("GET /api/rclone/remotes", s.requireAuth(s.handleRcloneRemotes))
	mux.Handle("GET /api/rclone/config", s.requireAuth(s.handleRcloneConfigGet))
	mux.Handle("POST /api/rclone/config/remotes", s.requireAuthCSRF(s.handleRcloneRemoteCreate))
	mux.Handle("PUT /api/rclone/config/remotes/{name}", s.requireAuthCSRF(s.handleRcloneRemoteUpdate))
	mux.Handle("DELETE /api/rclone/config/remotes/{name}", s.requireAuthCSRF(s.handleRcloneRemoteDelete))
	mux.Handle("POST /api/rclone/config/remotes/{name}/test", s.requireAuthCSRF(s.handleRcloneRemoteTest))
	mux.Handle("GET /api/rclone/config/raw", s.requireAuth(s.handleRcloneConfigRawGet))
	mux.Handle("PUT /api/rclone/config/raw", s.requireAuthCSRF(s.handleRcloneConfigRawPut))
	mux.Handle("POST /api/telegram/resolve-link", s.requireAuthCSRF(s.handleTelegramResolveLink))
	mux.Handle("POST /api/telegram/scan-comments", s.requireAuthCSRF(s.handleTelegramScanComments))
	mux.Handle("POST /api/telegram/inspect-forward", s.requireAuthCSRF(s.handleInspectForward))
	mux.Handle("POST /api/telegraph/resolve", s.requireAuthCSRF(s.handleTelegraphResolve))
	mux.Handle("POST /api/telegraph/tasks", s.requireAuthCSRF(s.handleTelegraphCreate))
	mux.Handle("GET /api/telegram/qrimage", s.requireAuth(s.handleTelegramQRImage))

	// 認證
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.Handle("POST /api/auth/logout", s.requireAuthCSRF(s.handleLogout))
	mux.Handle("POST /api/auth/logout_all", s.requireAuthCSRF(s.handleLogoutAll))
	mux.Handle("PUT /api/auth/password", s.requireAuthCSRF(s.handleChangePassword))
	mux.Handle("GET /api/auth/session", s.requireAuth(s.handleSessionInfo))

	// API（需認證；狀態變更另經 CSRF）
	mux.Handle("GET /api/chats", s.requireAuth(s.handleChatsList))
	mux.Handle("POST /api/chats/sync", s.requireAuthCSRF(s.handleChatsSync))
	mux.Handle("POST /api/tasks", s.requireAuthCSRF(s.handleTaskCreate))
	mux.Handle("GET /api/tasks", s.requireAuth(s.handleTasksList))
	mux.Handle("POST /api/tasks/purge", s.requireAuthCSRF(s.handleTasksPurge))
	mux.Handle("GET /api/tasks/{id}", s.requireAuth(s.handleTaskGet))
	mux.Handle("GET /api/tasks/{id}/items", s.requireAuth(s.handleTaskItems))
	mux.Handle("POST /api/tasks/{id}/pause", s.requireAuthCSRF(s.handleTaskPause))
	mux.Handle("POST /api/tasks/{id}/resume", s.requireAuthCSRF(s.handleTaskResume))
	mux.Handle("POST /api/tasks/{id}/cancel", s.requireAuthCSRF(s.handleTaskCancel))
	mux.Handle("POST /api/tasks/{id}/retry", s.requireAuthCSRF(s.handleTaskRetry))
	mux.Handle("GET /api/events", s.requireAuth(s.handleEvents))
	mux.Handle("GET /api/stats", s.requireAuth(s.handleStats))
	mux.Handle("GET /api/archives", s.requireAuth(s.handleArchivesList))
	mux.Handle("DELETE /api/archives/{id}", s.requireAuthCSRF(s.handleArchivesDelete))
	mux.Handle("POST /api/archives/purge", s.requireAuthCSRF(s.handleArchivesPurge))
	mux.Handle("GET /api/passwords", s.requireAuth(s.handlePasswordsList))
	mux.Handle("POST /api/passwords", s.requireAuthCSRF(s.handlePasswordsAdd))
	mux.Handle("DELETE /api/passwords/{id}", s.requireAuthCSRF(s.handlePasswordsDelete))
	mux.Handle("GET /api/uploads", s.requireAuth(s.handleUploadsList))
	mux.Handle("POST /api/uploads/{id}/retry", s.requireAuthCSRF(s.handleUploadRetry))
	mux.Handle("GET /api/settings", s.requireAuth(s.handleSettingsGet))
	mux.Handle("PUT /api/settings", s.requireAuthCSRF(s.handleSettingsPut))
	mux.Handle("POST /api/settings/proxy/test", s.requireAuthCSRF(s.handleSettingsProxyTest))
	mux.Handle("POST /api/settings/browser/test", s.requireAuthCSRF(s.handleSettingsBrowserTest))
	mux.Handle("GET /api/settings/browser/status", s.requireAuth(s.handleSettingsBrowserStatus))
	mux.Handle("POST /api/settings/browser/install", s.requireAuthCSRF(s.handleSettingsBrowserInstall))
	mux.Handle("POST /api/settings/browser/install/cancel", s.requireAuthCSRF(s.handleSettingsBrowserInstallCancel))
	mux.Handle("DELETE /api/settings/browser/managed", s.requireAuthCSRF(s.handleSettingsBrowserManagedDelete))
	// 可選依賴工具模組（7z / aria2 / ytdlp / rclone）一鍵安裝與託管控制
	mux.Handle("GET /api/settings/tools", s.requireAuth(s.handleSettingsToolsList))
	mux.Handle("GET /api/settings/tools/{name}/status", s.requireAuth(s.handleSettingsToolStatus))
	mux.Handle("POST /api/settings/tools/{name}/install", s.requireAuthCSRF(s.handleSettingsToolInstall))
	mux.Handle("POST /api/settings/tools/{name}/install/cancel", s.requireAuthCSRF(s.handleSettingsToolInstallCancel))
	mux.Handle("DELETE /api/settings/tools/{name}/managed", s.requireAuthCSRF(s.handleSettingsToolManagedDelete))
	mux.Handle("POST /api/settings/tools/aria2/daemon", s.requireAuthCSRF(s.handleSettingsAria2Daemon))
	mux.Handle("GET /api/logs", s.requireAuth(s.handleLogs))
	// 本地檔案管理：清理與單獨解壓／上傳任務皆屬狀態變更，需 CSRF 防護
	mux.Handle("GET /api/local-files", s.requireAuth(s.handleLocalFilesList))
	mux.Handle("POST /api/local-files/cleanup", s.requireAuthCSRF(s.handleLocalFilesCleanup))
	mux.Handle("POST /api/local-files/tasks", s.requireAuthCSRF(s.handleLocalFilesCreateTask))

	// 頻道增量監聽
	mux.Handle("GET /api/monitors", s.requireAuth(s.handleMonitorsList))
	mux.Handle("POST /api/monitors", s.requireAuthCSRF(s.handleMonitorsCreate))
	mux.Handle("PUT /api/monitors/{id}", s.requireAuthCSRF(s.handleMonitorsUpdate))
	mux.Handle("POST /api/monitors/{id}/toggle", s.requireAuthCSRF(s.handleMonitorsToggle))
	mux.Handle("POST /api/monitors/{id}/check", s.requireAuthCSRF(s.handleMonitorsCheck))
	mux.Handle("DELETE /api/monitors/{id}", s.requireAuthCSRF(s.handleMonitorsDelete))

	// 分類規則引擎
	mux.Handle("GET /api/rules", s.requireAuth(s.handleRulesList))
	mux.Handle("POST /api/rules", s.requireAuthCSRF(s.handleRulesCreate))
	mux.Handle("PUT /api/rules/{id}", s.requireAuthCSRF(s.handleRulesUpdate))
	mux.Handle("DELETE /api/rules/{id}", s.requireAuthCSRF(s.handleRulesDelete))
	mux.Handle("POST /api/rules/presets", s.requireAuthCSRF(s.handleRulesImportPresets))

	// Rclone 遠端目錄瀏覽器 & 跨 Remote 互傳
	mux.Handle("GET /api/rclone/browse", s.requireAuth(s.handleRcloneBrowse))
	mux.Handle("POST /api/rclone/transfer", s.requireAuthCSRF(s.handleRcloneTransferCreate))

	// 外部下載源（yt-dlp / HTTP 直鏈 / Aria2 / MediaFire）
	mux.Handle("POST /api/external/tasks", s.requireAuthCSRF(s.handleExternalTaskCreate))
	mux.Handle("POST /api/mediafire/resolve", s.requireAuthCSRF(s.handleMediaFireResolve))

	// JavaScript 解析器插件
	mux.Handle("GET /api/parsers", s.requireAuth(s.handleParsersList))
	mux.Handle("POST /api/parsers", s.requireAuthCSRF(s.handleParsersSave))
	mux.Handle("POST /api/parsers/{id}/toggle", s.requireAuthCSRF(s.handleParsersToggle))
	mux.Handle("DELETE /api/parsers/{id}", s.requireAuthCSRF(s.handleParsersDelete))
	mux.Handle("POST /api/parsers/resolve", s.requireAuthCSRF(s.handleParsersResolve))

	// Helper Bots 中轉加速池
	mux.Handle("GET /api/telegram/helper-bots", s.requireAuth(s.handleHelperBotsList))
	mux.Handle("POST /api/telegram/helper-bots", s.requireAuthCSRF(s.handleHelperBotsCreate))
	mux.Handle("POST /api/telegram/helper-bots/{id}/toggle", s.requireAuthCSRF(s.handleHelperBotsToggle))
	mux.Handle("POST /api/telegram/helper-bots/{id}/test", s.requireAuthCSRF(s.handleHelperBotsTest))
	mux.Handle("DELETE /api/telegram/helper-bots/{id}", s.requireAuthCSRF(s.handleHelperBotsDelete))

	// 任務通知 Webhook / Exec Hook
	mux.Handle("GET /api/webhooks", s.requireAuth(s.handleWebhooksList))
	mux.Handle("POST /api/webhooks", s.requireAuthCSRF(s.handleWebhooksCreate))
	mux.Handle("PUT /api/webhooks/{id}", s.requireAuthCSRF(s.handleWebhooksUpdate))
	mux.Handle("DELETE /api/webhooks/{id}", s.requireAuthCSRF(s.handleWebhooksDelete))
	mux.Handle("POST /api/webhooks/{id}/test", s.requireAuthCSRF(s.handleWebhooksTest))

	// Telegram Bot 遙控器設定
	mux.Handle("GET /api/bot/config", s.requireAuth(s.handleBotConfigGet))
	mux.Handle("PUT /api/bot/config", s.requireAuthCSRF(s.handleBotConfigPut))

	// 系統資訊、錯誤碼字典、重啟與一鍵線上自我更新
	mux.Handle("GET /api/error-codes", s.requireAuth(s.handleErrorCodes))
	mux.Handle("GET /api/system/info", s.requireAuth(s.handleSystemInfo))
	mux.Handle("POST /api/system/restart", s.requireAuthCSRF(s.handleSystemRestart))
	mux.Handle("GET /api/system/update", s.requireAuth(s.handleSystemUpdateCheck))
	mux.Handle("POST /api/system/update", s.requireAuthCSRF(s.handleSystemUpdateApply))

	// 分散式子節點管理 API（管理員認證 + CSRF）
	mux.Handle("GET /api/nodes", s.requireAuth(s.handleNodesList))
	mux.Handle("PUT /api/nodes/local-worker", s.requireAuthCSRF(s.handleNodesLocalWorkerPut))
	mux.Handle("POST /api/nodes/enroll-token", s.requireAuthCSRF(s.handleNodeEnrollTokenCreate))
	mux.Handle("PUT /api/nodes/{id}", s.requireAuthCSRF(s.handleNodeUpdate))
	mux.Handle("POST /api/nodes/{id}/drain", s.requireAuthCSRF(s.handleNodeDrain))
	mux.Handle("POST /api/nodes/{id}/resume", s.requireAuthCSRF(s.handleNodeResume))
	mux.Handle("POST /api/nodes/{id}/upgrade", s.requireAuthCSRF(s.handleNodeUpgrade))
	mux.Handle("POST /api/nodes/{id}/install-chrome", s.requireAuthCSRF(s.handleNodeInstallChrome))
	mux.Handle("DELETE /api/nodes/{id}", s.requireAuthCSRF(s.handleNodeDelete))
	// 一鍵安裝腳本（憑一次性註冊權杖驗證，無需管理員 Cookie）
	mux.HandleFunc("GET /api/nodes/install.sh", s.handleNodeInstallScript)

	// 分散式子節點協議端點（獨立 Bearer 驗簽，與管理員會話完全隔離）
	mux.HandleFunc("POST /api/agent/enroll", s.handleAgentEnroll)
	mux.HandleFunc("POST /api/agent/heartbeat", s.handleAgentHeartbeat)
	mux.HandleFunc("POST /api/agent/claim", s.handleAgentClaim)
	mux.HandleFunc("POST /api/agent/tasks/{id}/progress", s.handleAgentTaskProgress)
	mux.HandleFunc("POST /api/agent/tasks/{id}/complete", s.handleAgentTaskComplete)

	// 靜態資源（embed 前端；SPA fallback）
	mux.Handle("/", s.handleStatic())

	return securityHeaders(mux)
}

// securityHeaders 為全部回應附加安全標頭。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

// ListenAndServe 啟動 HTTP 服務（阻塞；ctx 取消時優雅關閉）。
func (s *Server) ListenAndServe(ctx context.Context) error {
	s.autoStartManagedAria2()
	defer s.stopManagedAria2()

	addr := s.cfg.Server.Listen
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.log.Info("Web 服務啟動", "addr", addr)
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}
