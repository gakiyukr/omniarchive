package cli

import (
	"context"
	"io"
	"log/slog"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// dynamicFetcher 每次下載／取消息時即時從 CredentialStore（settings 表優先）
// 解析 API 憑證並建立 Manager，讓 run daemon 在 Web 設定頁更新憑證後無需
// 重啟即可執行任務（telegram.NewManager 僅構造設定，不在建立時連線）。
type dynamicFetcher struct {
	credStore   *service.CredentialStore
	baseCfg     config.TelegramConfig
	sessionPath string
	key         [crypt.KeySize]byte
	log         *slog.Logger
}

var _ telegram.Fetcher = (*dynamicFetcher)(nil)

// manager 依當前憑證建立 Manager；憑證缺失或設定變更立即反映。
func (f *dynamicFetcher) manager(ctx context.Context) (*telegram.Manager, error) {
	creds, err := f.credStore.GetTelegramCredentials(ctx)
	if err != nil {
		return nil, err
	}
	cfg := f.baseCfg
	cfg.APIID = creds.APIID
	cfg.APIHash = creds.APIHash
	return telegram.NewManager(cfg, f.sessionPath, f.key, f.log)
}

func (f *dynamicFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	mgr, err := f.manager(ctx)
	if err != nil {
		return telegram.MediaInfo{}, err
	}
	return mgr.FetchMedia(ctx, peer, messageID)
}

func (f *dynamicFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	mgr, err := f.manager(ctx)
	if err != nil {
		return err
	}
	return mgr.DownloadMedia(ctx, info, partPath, partOffset, threads, onProgress)
}

func (f *dynamicFetcher) DownloadStream(ctx context.Context, info telegram.MediaInfo, threads int, dst io.Writer, onProgress telegram.DownloadProgress) error {
	mgr, err := f.manager(ctx)
	if err != nil {
		return err
	}
	return mgr.DownloadStream(ctx, info, threads, dst, onProgress)
}

// DownloadMediaWithRelay 讓單帳號模式同樣支援 Helper Bots 中轉加速池。
func (f *dynamicFetcher) DownloadMediaWithRelay(ctx context.Context, sourcePeer telegram.PeerRef, sourceMsgID int64, info telegram.MediaInfo, partPath string, partOffset int64, threads int, relayOpt telegram.RelayOptions, onProgress telegram.DownloadProgress) error {
	mgr, err := f.manager(ctx)
	if err != nil {
		return err
	}
	return mgr.DownloadMediaWithRelay(ctx, sourcePeer, sourceMsgID, info, partPath, partOffset, threads, relayOpt, onProgress)
}
