package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"golang.org/x/time/rate"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
)

// Manager 管理 MTProto 客戶端生命週期：Session 加密存儲、FloodWait 調度、
// 令牌桶限流與連線會話。
//
// 每次呼叫 Run 都是一次完整的「連線 → 執行 → 斷線」生命週期；
// session 由 gotd 在連線期間自動載入與保存（經 EncryptedFileStorage）。
type Manager struct {
	cfg         config.TelegramConfig
	sessionPath string
	key         [crypt.KeySize]byte
	log         *slog.Logger
}

// NewManager 建立客戶端管理器；API 憑證缺失時回傳教學性錯誤。
func NewManager(cfg config.TelegramConfig, sessionPath string, key [crypt.KeySize]byte, log *slog.Logger) (*Manager, error) {
	if cfg.APIID == 0 || cfg.APIHash == "" {
		return nil, fmt.Errorf(
			"telegram: 未配置 API ID / API Hash；請於 https://my.telegram.org/apps 申請後，\n" +
				"  以配置檔 telegram.api_id / telegram.api_hash 或環境變數\n" +
				"  OMNIARCHIVE_API_ID / OMNIARCHIVE_API_HASH 提供")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		cfg:         cfg,
		sessionPath: sessionPath,
		key:         key,
		log:         log,
	}, nil
}

// Storage 回傳加密 session 存儲（logout 清除、狀態檢查共用）。
func (m *Manager) Storage() *EncryptedFileStorage {
	return &EncryptedFileStorage{Path: m.sessionPath, Key: m.key}
}

// Run 建立新連線並執行 fn（主動拉取模式，不啟用更新流）。
//
// gotd 的 api 物件僅在 client.Run 回調期間有效，fn 亦僅在此期間可用。
// floodwait.Waiter 必須以 waiter.Run 包覆 client.Run（官方用法），
// 才能在 FLOOD_WAIT 時調度同類請求的自動等待。
func (m *Manager) Run(ctx context.Context, fn func(ctx context.Context, client *telegram.Client, api *tg.Client) error) error {
	waiter := floodwait.NewWaiter()
	client := newClient(m.cfg, m.Storage(), waiter, true, nil)
	return waiter.Run(ctx, func(ctx context.Context) error {
		return client.Run(ctx, func(ctx context.Context) error {
			return fn(ctx, client, client.API())
		})
	})
}

// RunWithUpdates 建立啟用 MTProto 即時更新流的長連線（供即時頻道監聽使用）。
func (m *Manager) RunWithUpdates(ctx context.Context, handler telegram.UpdateHandler, fn func(ctx context.Context, client *telegram.Client, api *tg.Client) error) error {
	waiter := floodwait.NewWaiter()
	client := newClient(m.cfg, m.Storage(), waiter, false, handler)
	return waiter.Run(ctx, func(ctx context.Context) error {
		return client.Run(ctx, func(ctx context.Context) error {
			return fn(ctx, client, client.API())
		})
	})
}

// newClient 共用客戶端構造：中間件（floodwait 由呼叫方 Run 包覆，
// 此處掛 ratelimit）、設備資訊、更新流開關。
// noUpdates=true 為主動拉取模式（CLI/任務）；false 需提供 handler
// （QR 登入需接收 UpdateLoginToken 事件）。
func newClient(
	cfg config.TelegramConfig,
	storage *EncryptedFileStorage,
	waiter telegram.Middleware,
	noUpdates bool,
	updateHandler telegram.UpdateHandler,
) *telegram.Client {
	return telegram.NewClient(cfg.APIID, cfg.APIHash, telegram.Options{
		SessionStorage: storage,
		Device: telegram.DeviceConfig{
			DeviceModel: cfg.DeviceModel,
			LangCode:    cfg.LangCode,
		},
		NoUpdates:     noUpdates,
		UpdateHandler: updateHandler,
		Middlewares: []telegram.Middleware{
			waiter,
			// 保守限流：平均每秒 10 次 API 呼叫，突發 5；歷史掃描另有分頁間隔
			ratelimit.New(rate.Every(100*time.Millisecond), 5),
		},
	})
}
