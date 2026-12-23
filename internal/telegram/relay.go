package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/td/session"
	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/config"
)

// RelayBotSpec 描述一個用於單檔多路分塊加速的 Helper Bot。
type RelayBotSpec struct {
	ID    int64
	Name  string
	Token string
}

// RelayOptions 控制中轉頻道（Relay Channel）單檔多路分塊下載加速參數。
// 運作原理：大檔（Size >= MinSizeBytes）由主 UserBot 轉發至私密中轉頻道，
// 再由 2+ 個加入該頻道的 Helper Bot 各自以獨立連線輪詢拉取不同 512KiB 分塊，
// 下載結束後自動刪除中轉訊息（KeepMessages=false）。
type RelayOptions struct {
	// ChannelID 為中轉頻道的原生 ChannelID（正數，不含 -100 前綴）。
	ChannelID int64
	// ChannelAccessHash 為中轉頻道的 access_hash（0 時嘗試自動解析）。
	ChannelAccessHash int64
	// MinSizeBytes 低於此門檻的檔案不走中轉，直接單連線下載（預設 50 MiB）。
	MinSizeBytes int64
	// KeepMessages 為 true 時不自動刪除中轉頻道內的臨時轉發訊息。
	KeepMessages bool
	// Bots 為啟用的 Helper Bot 清單（至少需要 2 個才會啟用加速）。
	Bots []RelayBotSpec
}

// DownloadMediaWithRelay 在符合條件時啟用 Helper Bot 中轉多路分塊加速；
// 任一前置條件不符（檔案太小、Bot 數 < 2、來源頻道禁止轉發等）皆自動無縫退回標準單帳號下載。
func (m *Manager) DownloadMediaWithRelay(
	ctx context.Context,
	sourcePeer PeerRef,
	sourceMsgID int64,
	info MediaInfo,
	partPath string,
	partOffset int64,
	threads int,
	relayOpt RelayOptions,
	onProgress DownloadProgress,
) error {
	minSize := relayOpt.MinSizeBytes
	if minSize <= 0 {
		minSize = 50 << 20
	}
	if relayOpt.ChannelID <= 0 || len(relayOpt.Bots) < 2 || info.Size < minSize || sourceMsgID <= 0 {
		return m.DownloadMedia(ctx, info, partPath, partOffset, threads, onProgress)
	}

	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return fmt.Errorf("telegram: 建立下載目錄失敗: %w", err)
	}
	file, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("telegram: 開啟 part 檔失敗: %w", err)
	}
	defer file.Close()

	fi, err := file.Stat()
	if err != nil {
		return fmt.Errorf("telegram: 讀取 part 檔狀態失敗: %w", err)
	}
	offset := partOffset
	if offset < 0 || offset > fi.Size() {
		offset = 0
	}
	if offset > 0 {
		offset -= offset % partSize
	}
	if err := file.Truncate(offset); err != nil {
		return fmt.Errorf("telegram: 截斷 part 檔失敗: %w", err)
	}
	if offset == 0 {
		_ = os.Remove(partCheckpointPath(partPath))
	}

	fallback := false
	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		srcPeer, pErr := sourcePeer.InputPeer()
		if pErr != nil {
			fallback = true
			return nil
		}
		relayPeer, rErr := resolveRelayChannelPeer(ctx, api, relayOpt.ChannelID, relayOpt.ChannelAccessHash)
		if rErr != nil {
			m.log.Warn("中轉頻道解析失敗，回退單帳號下載", "channel_id", relayOpt.ChannelID, "error", rErr)
			fallback = true
			return nil
		}

		// 轉發原訊息至中轉頻道（若來源禁止轉發會回報 CHAT_FORWARDS_RESTRICTED，平滑回退）
		fwdUpdates, fErr := api.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
			FromPeer: srcPeer,
			ToPeer:   relayPeer,
			ID:       []int{int(sourceMsgID)},
			RandomID: []int64{randomInt64()},
		})
		if fErr != nil {
			m.log.Info("無法轉發至中轉頻道（可能受限頻道），自動回退單帳號下載", "error", fErr)
			fallback = true
			return nil
		}
		relayMsgID := extractForwardedMsgID(fwdUpdates, relayPeer.ChannelID)
		if relayMsgID <= 0 {
			fallback = true
			return nil
		}

		// 確保下載結束（無論成功或失敗）清理中轉訊息
		defer func() {
			if relayOpt.KeepMessages {
				return
			}
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = api.ChannelsDeleteMessages(cleanCtx, &tg.ChannelsDeleteMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: relayPeer.ChannelID, AccessHash: relayPeer.AccessHash},
				ID:      []int{relayMsgID},
			})
		}()

		botCtx, cancelBots := context.WithCancel(ctx)
		workers, closeWorkers := startRelayBots(botCtx, cancelBots, m.cfg, relayOpt.Bots, relayPeer.ChannelID, relayMsgID)
		defer closeWorkers()

		if len(workers) < 2 {
			m.log.Warn("可用 Helper Bot 不足 2 個，回退單帳號下載", "ready_bots", len(workers))
			fallback = true
			return nil
		}

		m.log.Info("啟用 Helper Bot 中轉多路加速下載",
			"file", info.FileName, "size", info.Size, "bots", len(workers), "relay_msg_id", relayMsgID)

		tracker := newPartTracker(file, offset)
		mc := &relayMultiClient{
			workers: workers,
			base:    api,
			size:    info.Size,
		}
		totalThreads := BestDownloadThreads(info.Size, threads) * len(workers)
		if totalThreads > 16 {
			totalThreads = 16
		}
		d := downloader.NewDownloader().WithPartSize(partSize)
		builder := d.Download(mc, info.Location).
			WithThreads(totalThreads).
			WithSize(info.Size)
		if offset > 0 {
			builder = builder.WithOffset(offset)
		}

		var (
			mu       sync.Mutex
			lastCall time.Time
		)
		builder = builder.WithProgress(func(done, total int64) {
			now := time.Now()
			mu.Lock()
			shouldEmit := now.Sub(lastCall) >= progressThrottle || (total > 0 && done >= total)
			if shouldEmit {
				lastCall = now
			}
			mu.Unlock()
			if !shouldEmit {
				return
			}
			contig := tracker.Contiguous()
			_ = writePartCheckpoint(partPath, contig)
			if onProgress != nil {
				onProgress(contig, total)
			}
		})

		if _, dlErr := builder.Parallel(ctx, tracker); dlErr != nil {
			_ = file.Sync()
			_ = writePartCheckpoint(partPath, tracker.Contiguous())
			return fmt.Errorf("telegram: 中轉加速下載失敗: %w", dlErr)
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("telegram: 刷寫 part 檔失敗: %w", err)
		}
		contig := tracker.Contiguous()
		if info.Size > 0 && contig != info.Size {
			_ = writePartCheckpoint(partPath, contig)
			return fmt.Errorf("telegram: 下載長度不符（連續前綴 %d，預期 %d）", contig, info.Size)
		}
		if err := file.Truncate(contig); err != nil {
			return fmt.Errorf("telegram: 調整 part 檔長度失敗: %w", err)
		}
		_ = file.Sync()
		_ = os.Remove(partCheckpointPath(partPath))
		return nil
	})
	if err != nil {
		return err
	}
	if fallback {
		_ = file.Close()
		// 傳入已對齊截斷的 offset（而非原 partOffset），防止 DownloadMedia 誤判超長清空既有 .part 進度
		return m.DownloadMedia(ctx, info, partPath, offset, threads, onProgress)
	}
	return nil
}

type activeRelayWorker struct {
	name     string
	api      *tg.Client
	location tg.InputFileLocationClass
}

// relayMultiClient 實作 gotd downloader.Client，輪詢多個 Helper Bot 拉取不同 chunk，
// 任何一個 Bot 失敗時自動切換至下一個 Bot，全數失敗則退回主 UserBot。
type relayMultiClient struct {
	workers []*activeRelayWorker
	base    downloader.Client
	size    int64
	counter atomic.Uint64
}

func (c *relayMultiClient) UploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	if c.size > 0 && req.Offset >= c.size {
		return &tg.UploadFile{}, nil
	}
	sem := currentRPCSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	n := len(c.workers)
	if n > 0 {
		start := int(c.counter.Add(1)-1) % n
		for i := 0; i < n; i++ {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			w := c.workers[(start+i)%n]
			wReq := *req
			wReq.Location = w.location
			res, err := w.api.UploadGetFile(ctx, &wReq)
			if err == nil {
				return res, nil
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return c.base.UploadGetFile(ctx, req)
}

func (c *relayMultiClient) UploadGetFileHashes(ctx context.Context, req *tg.UploadGetFileHashesRequest) ([]tg.FileHash, error) {
	return c.base.UploadGetFileHashes(ctx, req)
}

func (c *relayMultiClient) UploadReuploadCDNFile(ctx context.Context, req *tg.UploadReuploadCDNFileRequest) ([]tg.FileHash, error) {
	return c.base.UploadReuploadCDNFile(ctx, req)
}

func (c *relayMultiClient) UploadGetCDNFileHashes(ctx context.Context, req *tg.UploadGetCDNFileHashesRequest) ([]tg.FileHash, error) {
	return c.base.UploadGetCDNFileHashes(ctx, req)
}

func (c *relayMultiClient) UploadGetWebFile(ctx context.Context, req *tg.UploadGetWebFileRequest) (*tg.UploadWebFile, error) {
	return c.base.UploadGetWebFile(ctx, req)
}

// startRelayBots 並行登入 Helper Bots 並取得各自對中轉訊息的 InputFileLocation。
func startRelayBots(
	ctx context.Context,
	cancelAll context.CancelFunc,
	cfg config.TelegramConfig,
	specs []RelayBotSpec,
	channelID int64,
	relayMsgID int,
) ([]*activeRelayWorker, func()) {
	if cfg.APIID == 0 || cfg.APIHash == "" {
		return nil, func() {
			if cancelAll != nil {
				cancelAll()
			}
		}
	}

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		workers   []*activeRelayWorker
		doneCh    = make(chan struct{})
		readyDone sync.WaitGroup
	)

	readyTimeoutCtx, cancelReady := context.WithTimeout(ctx, 20*time.Second)
	defer cancelReady()

	for _, spec := range specs {
		if spec.Token == "" {
			continue
		}
		wg.Add(1)
		readyDone.Add(1)
		botRunCtx, cancelSingle := context.WithCancel(ctx)
		readyFlag := make(chan struct{})
		// 單個 Bot 握手逾時 20 秒即單獨取消，避免拖住整體啟動
		go func() {
			select {
			case <-readyFlag:
			case <-readyTimeoutCtx.Done():
				cancelSingle()
			}
		}()
		go func(sp RelayBotSpec, runCtx context.Context, cancelMe context.CancelFunc, readyCh chan struct{}) {
			defer wg.Done()
			defer cancelMe()
			signalled := false
			markReady := func() {
				if !signalled {
					signalled = true
					close(readyCh)
					readyDone.Done()
				}
			}
			defer markReady()

			waiter := floodwait.NewWaiter()
			client := gotdTelegram.NewClient(cfg.APIID, cfg.APIHash, gotdTelegram.Options{
				SessionStorage: &session.StorageMemory{},
				Device: gotdTelegram.DeviceConfig{
					DeviceModel: cfg.DeviceModel,
					LangCode:    cfg.LangCode,
				},
				NoUpdates:   true,
				Middlewares: []gotdTelegram.Middleware{waiter},
			})
			_ = waiter.Run(runCtx, func(rctx context.Context) error {
				return client.Run(rctx, func(cctx context.Context) error {
					if _, err := client.Auth().Bot(readyTimeoutCtx, sp.Token); err != nil {
						markReady()
						return err
					}
					api := client.API()
					chPeer, err := resolveRelayChannelPeer(readyTimeoutCtx, api, channelID, 0)
					if err != nil {
						markReady()
						return err
					}
					msgs, err := api.ChannelsGetMessages(readyTimeoutCtx, &tg.ChannelsGetMessagesRequest{
						Channel: &tg.InputChannel{ChannelID: chPeer.ChannelID, AccessHash: chPeer.AccessHash},
						ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: relayMsgID}},
					})
					if err != nil {
						markReady()
						return err
					}
					msg := findMessageIn(msgs, int64(relayMsgID))
					if msg == nil {
						markReady()
						return errors.New("bot 無法讀取中轉訊息")
					}
					mediaInfo, ok := ExtractMedia(msg)
					if !ok {
						markReady()
						return ErrNoMedia
					}
					mu.Lock()
					workers = append(workers, &activeRelayWorker{
						name:     sp.Name,
						api:      api,
						location: mediaInfo.Location,
					})
					mu.Unlock()
					markReady()

					select {
					case <-cctx.Done():
					case <-doneCh:
					}
					return nil
				})
			})
		}(spec, botRunCtx, cancelSingle, readyFlag)
	}

	readyDone.Wait()
	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			// 先取消所有 Bot context，再關閉 doneCh 與等待退出，杜絕 LIFO defer 關閉死鎖
			if cancelAll != nil {
				cancelAll()
			}
			close(doneCh)
			wg.Wait()
		})
	}
	return workers, closeFn
}

func resolveRelayChannelPeer(ctx context.Context, api *tg.Client, channelID, accessHash int64) (*tg.InputPeerChannel, error) {
	if accessHash != 0 {
		return &tg.InputPeerChannel{ChannelID: channelID, AccessHash: accessHash}, nil
	}
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: channelID, AccessHash: 0},
	})
	if err != nil {
		return nil, err
	}
	for _, ch := range res.GetChats() {
		if c, ok := ch.(*tg.Channel); ok && c.ID == channelID {
			return &tg.InputPeerChannel{ChannelID: c.ID, AccessHash: c.AccessHash}, nil
		}
	}
	return nil, fmt.Errorf("telegram: 無法解析中轉頻道 %d（請確認帳號與 Helper Bot 均已加入該頻道）", channelID)
}

func extractForwardedMsgID(updates tg.UpdatesClass, relayChannelID int64) int {
	var list []tg.UpdateClass
	switch u := updates.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	default:
		return 0
	}
	for _, upd := range list {
		var msgClass tg.MessageClass
		switch u := upd.(type) {
		case *tg.UpdateNewChannelMessage:
			msgClass = u.Message
		case *tg.UpdateNewMessage:
			msgClass = u.Message
		default:
			continue
		}
		msg, ok := msgClass.(*tg.Message)
		if !ok {
			continue
		}
		if p, ok := msg.GetPeerID().(*tg.PeerChannel); ok && p.ChannelID == relayChannelID {
			return msg.GetID()
		}
	}
	return 0
}

func randomInt64() int64 {
	var b [8]byte
	_, _ = io.ReadFull(rand.Reader, b[:])
	v := int64(binary.LittleEndian.Uint64(b[:]))
	if v == 0 {
		return time.Now().UnixNano()
	}
	return v
}
