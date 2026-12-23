package tasks

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/metadata"
	"github.com/gakiyukr/omniarchive/internal/rules"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// ExternalItem 為單筆外部下載項目（yt-dlp / HTTP 直鏈 / Aria2 / JS 插件解析產出）。
type ExternalItem struct {
	URL      string `json:"url"`
	FileName string `json:"file_name,omitempty"`
}

// CreateExternalParams 為建立外部下載源任務（yt-dlp / direct_link / aria2）的參數。
type CreateExternalParams struct {
	Type   TaskType
	Title  string
	URLs   []ExternalItem
	Config Config
}

// CreateExternal 建立外部下載任務（免 Telegram 憑證，可自動銜接解壓與 Rclone 上傳）。
func (s *Service) CreateExternal(ctx context.Context, p CreateExternalParams) (*Task, error) {
	switch p.Type {
	case TypeYtdlp, TypeDirectLink, TypeAria2, TypeMediaFire:
	default:
		return nil, fmt.Errorf("無效外部任務類型：%s", p.Type)
	}
	validURLs := make([]ExternalItem, 0, len(p.URLs))
	for _, u := range p.URLs {
		rawURL := strings.TrimSpace(u.URL)
		if rawURL == "" {
			continue
		}
		validURLs = append(validURLs, ExternalItem{
			URL:      rawURL,
			FileName: strings.TrimSpace(u.FileName),
		})
	}
	if len(validURLs) == 0 {
		return nil, ErrNoItems
	}
	dest := strings.TrimSpace(p.Config.DestName)
	if dest == "" {
		return nil, errors.New("請填寫保存資料夾名（dest_name）")
	}
	p.Config.DestName = dest
	if p.Title == "" {
		p.Title = fmt.Sprintf("%s: %s (%d)", p.Type, dest, len(validURLs))
	}
	cfgJSON, err := json.Marshal(p.Config)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, title, status, config, total_items, created_at, updated_at)
			VALUES (?, ?, 'pending', ?, ?, ?, ?)`,
			string(p.Type), p.Title, string(cfgJSON), len(validURLs), now, now)
		if err != nil {
			return err
		}
		taskID, _ = res.LastInsertId()
		for i, u := range validURLs {
			fn := u.FileName
			if fn == "" {
				fn = fmt.Sprintf("item_%03d", i+1)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_items
				(task_id, peer_type, peer_id, message_id, media_type, file_name, media_key, source_url, status, created_at, updated_at)
				VALUES (?, 'external', 0, ?, 'document', ?, ?, ?, 'pending', ?, ?)`,
				taskID, int64(i+1), fn, fmt.Sprintf("ext:%d:%d", taskID, i+1), u.URL, now, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// CreateTransfer 建立 Rclone 跨 Remote 互傳任務（免 Telegram，Claim 直接進入 uploading 階段）。
func (s *Service) CreateTransfer(ctx context.Context, srcRemotePath, dstRemotePath, includeFilter string) (*Task, error) {
	if _, _, err := upload.SplitRemotePath(srcRemotePath); err != nil {
		return nil, fmt.Errorf("來源目標無效：%w", err)
	}
	if _, _, err := upload.SplitRemotePath(dstRemotePath); err != nil {
		return nil, fmt.Errorf("目的目標無效：%w", err)
	}
	cfg := Config{
		SourceRemote:   strings.TrimSpace(srcRemotePath),
		TargetRemote:   strings.TrimSpace(dstRemotePath),
		TransferFilter: strings.TrimSpace(includeFilter),
		AutoUpload:     true,
		KeepLocal:      true,
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	title := fmt.Sprintf("跨雲互傳: %s → %s", cfg.SourceRemote, cfg.TargetRemote)
	now := time.Now().UnixMilli()
	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, title, status, config, total_items, created_at, updated_at)
			VALUES (?, ?, 'pending', ?, 1, ?, ?)`,
			string(TypeTransfer), title, string(cfgJSON), now, now)
		if err != nil {
			return err
		}
		taskID, _ = res.LastInsertId()
		_, err = tx.ExecContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, media_key, status, created_at, updated_at)
			VALUES (?, 'transfer', 0, 1, 'document', ?, ?, 'downloaded', ?, ?)`,
			taskID, cfg.SourceRemote, fmt.Sprintf("transfer:%d", taskID), now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// IsNonMTProtoTask 回報任務類型是否不需要 Telegram MTProto 連線。
func IsNonMTProtoTask(t TaskType) bool {
	switch t {
	case TypeTelegraph, TypeUpload, TypeTransfer, TypeYtdlp, TypeDirectLink, TypeAria2, TypeMediaFire, TypeLocalProcess:
		return true
	default:
		return false
	}
}

// runTransferPhase 執行 Rclone 跨 Remote 互傳任務。
func (w *Worker) runTransferPhase(ctx context.Context, t *Task) error {
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil || len(items) == 0 {
		return err
	}
	item := items[0]
	if item.Status == ItemDone {
		return w.finalizeTask(ctx, t.ID)
	}
	cfg := w.effectiveUploadConfig(ctx)
	if p := w.effectiveConflictPolicy(ctx, t.Config); p != "" {
		cfg.ConflictPolicy = p
	}
	client, err := upload.NewClient(cfg)
	if err != nil {
		_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemFailedUP, Error: err.Error()})
		return w.finalizeTask(ctx, t.ID)
	}
	remoteName, _, _ := upload.SplitRemotePath(t.Config.TargetRemote)
	upID, _ := w.insertUpload(ctx, t.ID, item.ID, remoteName, t.Config.TargetRemote, 0)
	_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemUploading})

	res, err := client.Transfer(ctx, t.Config.SourceRemote, t.Config.TargetRemote, t.Config.TransferFilter,
		func(done, total int64, speed float64) {
			_ = w.updateUploadProgress(ctx, upID, done, total, speed)
		})
	if err != nil {
		if ctx.Err() != nil {
			_ = w.finishUpload(context.WithoutCancel(ctx), upID, "failed", 0, 0, ctx.Err().Error())
			return nil
		}
		_ = w.finishUpload(ctx, upID, "failed", 0, 0, err.Error())
		_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemFailedUP, Error: err.Error()})
		return w.finalizeTask(ctx, t.ID)
	}
	_ = w.finishUpload(ctx, upID, "success", res.Bytes, int64(res.SpeedBps), "")
	_ = w.settleItem(ctx, item, ItemUpdate{Status: ItemDone})
	return w.finalizeTask(ctx, t.ID)
}

// runExternalDownloadPhase 處理 yt-dlp / HTTP 直鏈 / Aria2 / MediaFire 下載任務。
func (w *Worker) runExternalDownloadPhase(ctx context.Context, t *Task) error {
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}
	// MediaFire 以瀏覽器下載時，整個任務共用一個工作階段：首次需要時才啟動 Chrome，
	// 多檔任務不必逐檔重開
	browser := w.mediaFireBrowser(ctx, t)
	if browser != nil {
		defer browser.Close()
	}
	for _, item := range items {
		if ctx.Err() != nil || w.taskStopped(ctx, t.ID) {
			return nil
		}
		if item.Status != ItemPending && item.Status != ItemFailedDL && item.Status != ItemDownloading {
			continue
		}
		if err := w.downloadExternalItem(ctx, t, item, browser); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, ErrDiskFull) {
				return w.transitionTask(ctx, t.ID, StatusPaused, err.Error())
			}
			_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemFailedDL, Error: err.Error()})
		}
		_ = w.svc.RefreshCounters(ctx, t.ID)
	}
	return nil
}

// downloadExternalItem 下載單一外部項目；browser 為 MediaFire 用的瀏覽器工作階段，
// 僅在該任務的引擎不是 http 時提供。
func (w *Worker) downloadExternalItem(ctx context.Context, t *Task, item Item, browser *external.LazyBrowserSession) error {
	if w.minFreeSpace > 0 {
		for _, dir := range w.spaceCheckDirs(t.Config.DestName) {
			if free, err := FreeSpace(dir); err == nil && free < w.minFreeSpace {
				return fmt.Errorf("%w（可用 %d MB < 最低 %d MB）", ErrDiskFull, free>>20, w.minFreeSpace>>20)
			}
		}
	}
	_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading})

	destDir := w.finalDir(t.ID, t.Config.DestName)
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return err
	}

	var finalPath string
	var fileName string

	resolveProxy, downloadProxy := w.resolveTaskProxy(ctx, t.Config)

	switch t.Type {
	case TypeYtdlp:
		proxies := w.readSettingLines(ctx, "ytdlp.proxies")
		if len(proxies) == 0 && downloadProxy != "" {
			proxies = []string{downloadProxy}
		}
		bin := w.readSettingString(ctx, "ytdlp.path")
		if eff, ok := external.ResolveEffectiveToolPath(external.ToolYtdlp, w.effectiveDataDir(), bin); ok {
			bin = eff
		}
		produced, err := external.RunYtdlp(ctx, external.YtdlpRequest{
			BinaryPath:   bin,
			URL:          item.SourceURL,
			OutputDir:    destDir,
			Format:       t.Config.YtdlpFormat,
			ExtractAudio: t.Config.ExtractAudio,
			AudioFormat:  t.Config.AudioFormat,
			ExtraArgs:    t.Config.YtdlpArgs,
			Proxies:      proxies,
		})
		if err != nil {
			return err
		}
		finalPath = produced[0]
		fileName = filepath.Base(finalPath)
		// yt-dlp 若同次產出多個檔案（例如字幕／音視訊分檔），其餘檔案同步登記入 files 表便於管理清理
		for idx, extraPath := range produced[1:] {
			if est, eerr := os.Stat(extraPath); eerr == nil && est.Mode().IsRegular() {
				_ = w.registerFile(ctx, telegram.MediaInfo{
					Key:      fmt.Sprintf("%s:extra:%d", item.MediaKey, idx+1),
					Kind:     telegram.MediaDocument,
					FileName: filepath.Base(extraPath),
					Size:     est.Size(),
				}, extraPath, "")
			}
		}

	case TypeDirectLink:
		partPath := filepath.Join(w.partDir(t.ID), fmt.Sprintf("ext-%d.part", item.ID))
		res, err := external.DownloadDirect(ctx, external.DirectRequest{
			URL:      item.SourceURL,
			PartPath: partPath,
			Headers:  t.Config.Headers,
			ProxyURL: downloadProxy,
			// 直鏈過期或觸發防爬時常回 200 + HTML 驗證頁；不拒絕就會把錯誤頁
			// 當成檔案落地、入庫並上傳，靜默汙染歸檔。
			RejectHTML: true,
			OnProgress: func(done, total int64) {
				_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading, PartOffset: done, HasPartOffset: true})
			},
		})
		if err != nil {
			return err
		}
		fileName = item.FileName
		if fileName == "" || strings.HasPrefix(fileName, "item_") {
			fileName = res.FileName
		}
		if filepath.Ext(fileName) == "" {
			if ext := extForContentType(res.ContentType); ext != "" {
				fileName += ext
			}
		}
		fp, err := w.finalizeAndRename(partPath, t.ID, t.Config.DestName, fileName)
		if err != nil {
			return err
		}
		finalPath = fp
		fileName = filepath.Base(finalPath)

	case TypeAria2:
		secret := w.readAria2Secret(ctx)
		client := &external.Aria2Client{
			RPCURL:   w.readSettingString(ctx, "aria2.rpc_url"),
			Secret:   secret,
			ProxyURL: downloadProxy,
		}
		files, err := client.AddAndWait(ctx, item.SourceURL, destDir, func(done, total int64) {
			_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading, PartOffset: done, HasPartOffset: true})
		})
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return errors.New("Aria2 下載完成但未回傳有效檔案路徑")
		}
		finalPath = files[0]
		fileName = filepath.Base(finalPath)
		// Aria2（特別是磁力／種子多檔任務）產出的其餘檔案同步登記入 files 表，避免漏入庫無法清理
		for idx, extraPath := range files[1:] {
			if est, eerr := os.Stat(extraPath); eerr == nil && est.Mode().IsRegular() {
				_ = w.registerFile(ctx, telegram.MediaInfo{
					Key:      fmt.Sprintf("%s:extra:%d", item.MediaKey, idx+1),
					Kind:     telegram.MediaDocument,
					FileName: filepath.Base(extraPath),
					Size:     est.Size(),
				}, extraPath, "")
			}
		}

	case TypeMediaFire:
		policy := w.effectiveConflictPolicy(ctx, t.Config)
		if strings.EqualFold(policy, "skip") && item.FileName != "" && !strings.HasPrefix(item.FileName, "item_") {
			preName := w.resolveEffectiveFileName(ctx, t, item, item.FileName)
			candidate := filepath.Join(destDir, sanitizeFileName(preName))
			if st, statErr := os.Stat(candidate); statErr == nil && st.Mode().IsRegular() {
				// 啟用解壓或自動上傳時，復用磁碟既有檔案並標記 downloaded 供後續階段接手，
				// 不以 conflict_skip 跳過解壓／上傳。
				if t.Config.Extract || w.taskHasUpload(ctx, t.ID) {
					finalPath = candidate
					fileName = filepath.Base(candidate)
					break
				}
				return w.settleItem(ctx, item, ItemUpdate{
					Status:     ItemSkipped,
					SkipReason: "conflict_skip",
					LocalPath:  candidate,
				})
			}
		}
		partPath := filepath.Join(w.partDir(t.ID), fmt.Sprintf("mf-%d.part", item.ID))
		mfSettings := w.mediaFireSettingsForTask(ctx, t.Config)
		req := external.MediaFireDownloadRequest{
			PageURL:       item.SourceURL,
			PartPath:      partPath,
			ProxyURL:      resolveProxy,
			ProxyDownload: downloadProxy != "",
			OnProgress: func(done, total int64) {
				_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading, PartOffset: done, HasPartOffset: true})
			},
			Engine:     mfSettings.Engine,
			ChromeMode: mfSettings.ChromeMode,
			OnStage:    func(stage string) { w.recordMediaFireStageEvent(ctx, t.ID, item, stage) },
		}
		// 工作階段在任務開始時建立；執行中才把引擎改成 chrome 時沒有可用的工作階段，退回 HTTP。
		// 只在非 nil 時指定，避免把 nil 指標包成「非 nil 的介面」。
		if browser != nil {
			req.Browser = browser
		}
		res, err := external.DownloadMediaFire(ctx, req)
		if err != nil {
			return err
		}
		fileName = item.FileName
		if fileName == "" || strings.HasPrefix(fileName, "item_") {
			fileName = res.FileName
		}
		if filepath.Ext(fileName) == "" {
			if ext := extForContentType(res.ContentType); ext != "" {
				fileName += ext
			}
		}
		effectiveName := w.resolveEffectiveFileName(ctx, t, item, fileName)
		fp, skipped, err := w.finalizeAndRenameWithPolicy(partPath, t.ID, t.Config.DestName, effectiveName, policy)
		if err != nil {
			return err
		}
		if skipped {
			if t.Config.Extract || w.taskHasUpload(ctx, t.ID) {
				finalPath = fp
				fileName = filepath.Base(fp)
				break
			}
			return w.settleItem(ctx, item, ItemUpdate{
				Status:     ItemSkipped,
				SkipReason: "conflict_skip",
				LocalPath:  fp,
			})
		}
		finalPath = fp
		fileName = filepath.Base(finalPath)
	}

	st, err := os.Stat(finalPath)
	if err != nil {
		return err
	}
	hash, err := sha256File(finalPath)
	if err != nil {
		return err
	}
	info := telegram.MediaInfo{
		Key:      item.MediaKey,
		Kind:     telegram.MediaDocument,
		FileName: fileName,
		Size:     st.Size(),
	}
	_ = w.registerFile(ctx, info, finalPath, hash)
	_, _ = w.svc.db.ExecContext(ctx, "UPDATE task_items SET file_size=?, file_name=? WHERE id=?", st.Size(), fileName, item.ID)

	w.maybeWriteMetadataSidecar(ctx, t, item, finalPath, fileName, st.Size(), hash)

	next := ItemDone
	if t.Config.Extract || w.taskHasUpload(ctx, t.ID) {
		next = ItemDownloaded
	}
	return w.settleItem(ctx, item, ItemUpdate{Status: next, LocalPath: finalPath, ContentHash: hash})
}

// streamFetcher 為支援流式下載的 Fetcher 擴充介面（*telegram.Manager 與 dynamicFetcher 皆實作）。
type streamFetcher interface {
	DownloadStream(ctx context.Context, info telegram.MediaInfo, threads int, dst io.Writer, onProgress telegram.DownloadProgress) error
}

// relayFetcher 為支援 Helper Bot 中轉多路加速的 Fetcher 擴充介面（*telegram.Manager 與 dynamicFetcher 皆實作）。
type relayFetcher interface {
	DownloadMediaWithRelay(ctx context.Context, sourcePeer telegram.PeerRef, sourceMsgID int64, info telegram.MediaInfo, partPath string, partOffset int64, threads int, relayOpt telegram.RelayOptions, onProgress telegram.DownloadProgress) error
}

// tryStreamDownloadUpload 在滿足流式直傳條件時，以 io.Pipe 直接將 Telegram 下載串流接給 rclone rcat。
// 回傳 (true, err) 表示已走流式模式處理；回傳 (false, nil) 表示不適用，繼續走標準落盤流程。
func (w *Worker) tryStreamDownloadUpload(ctx context.Context, fetcher telegram.Fetcher, t *Task, item Item, info telegram.MediaInfo) (bool, error) {
	if !t.Config.Stream || t.Config.KeepLocal || t.Config.Extract || !t.Config.AutoUpload || t.Config.TargetRemote == "" {
		return false, nil
	}
	sf, ok := fetcher.(streamFetcher)
	if !ok {
		return false, nil
	}
	remoteName, remotePath, err := upload.SplitRemotePath(t.Config.TargetRemote)
	if err != nil {
		return false, nil
	}
	folder := uploadFolder(t.Config, "")
	if folder == "" {
		return false, nil
	}
	fileName := w.resolveEffectiveFileName(ctx, t, item, info.FileName)
	dst := remoteDestination(remoteName, remotePath, folder, fileName, false)

	upCfg := w.effectiveUploadConfig(ctx)
	if p := w.effectiveConflictPolicy(ctx, t.Config); p != "" {
		upCfg.ConflictPolicy = p
	}
	client, err := upload.NewClient(upCfg)
	if err != nil {
		return true, err
	}
	upID, _ := w.insertUpload(ctx, t.ID, item.ID, remoteName, dst, info.Size)

	pr, pw := io.Pipe()
	dlCtx, cancelDL := context.WithCancel(ctx)
	defer cancelDL()
	dlErrCh := make(chan error, 1)
	go func() {
		dlErr := sf.DownloadStream(dlCtx, info, w.threads, pw, func(done, total int64) {
			_ = w.svc.UpdateItem(dlCtx, item.ID, ItemUpdate{Status: ItemDownloading, PartOffset: done, HasPartOffset: true})
		})
		_ = pw.CloseWithError(dlErr)
		dlErrCh <- dlErr
	}()

	res, upErr := client.RCat(ctx, pr, dst, info.Size, func(done, total int64, speed float64) {
		_ = w.updateUploadProgress(ctx, upID, done, total, speed)
	})
	// RCat 返回（無論成功或提早失敗）後立刻取消下載協程並關閉 pipe，防止阻塞
	cancelDL()
	_ = pr.Close()
	dlErr := <-dlErrCh

	if dlErr != nil || upErr != nil {
		// 若 RCat 先失敗，取消管道會讓 dlErr 成為 io.ErrClosedPipe / context.Canceled，應保留真正的 rclone 錯誤
		errCombined := upErr
		if errCombined == nil || (dlErr != nil && !errors.Is(dlErr, io.ErrClosedPipe) && !errors.Is(dlErr, context.Canceled)) {
			errCombined = dlErr
		}
		_ = w.finishUpload(context.WithoutCancel(ctx), upID, "failed", 0, 0, errCombined.Error())
		return true, errCombined
	}
	_ = w.finishUpload(ctx, upID, "success", res.Bytes, int64(res.SpeedBps), "")
	// 流式直傳無本地落盤，仍登記 files 記錄使 markFileUploaded 生效並供後續身份追蹤
	if info.Key != "" {
		_ = w.registerFile(ctx, info, "", "")
		_ = w.markFileUploaded(ctx, info.Key, remoteName, dst)
	}
	// 若啟用元資料歸檔，流式直傳同步寫入 DB 並以 rcat 上傳伴隨 .meta.json
	if rawJSON := w.buildMetadataJSON(ctx, t, item, fileName, res.Bytes, ""); len(rawJSON) > 0 {
		_, _ = w.svc.db.ExecContext(ctx, "UPDATE task_items SET metadata_json=? WHERE id=?", string(rawJSON), item.ID)
		_, _ = client.RCat(ctx, bytes.NewReader(rawJSON), dst+metadata.SidecarSuffix, int64(len(rawJSON)), nil)
	}
	return true, w.settleItem(ctx, item, ItemUpdate{Status: ItemDone})
}

// buildMetadataJSON 在啟用元資料歸檔時組裝結構化 JSON（未啟用時回傳 nil）。
func (w *Worker) buildMetadataJSON(ctx context.Context, t *Task, item Item, fileName string, size int64, hash string) []byte {
	enabled := t.Config.SaveMetadata || strings.EqualFold(w.readSettingString(ctx, "archive.save_metadata"), "true")
	if !enabled {
		return nil
	}
	var msgText, mediaGroupID, chatTitle, chatUser string
	var msgDate int64
	if item.PeerType != "" && item.PeerID > 0 && item.MessageID > 0 {
		_ = w.svc.db.QueryRowContext(ctx,
			`SELECT COALESCE(text,''), COALESCE(media_group_id,''), COALESCE(date,0)
			 FROM messages WHERE peer_type=? AND peer_id=? AND message_id=?`,
			item.PeerType, item.PeerID, item.MessageID).Scan(&msgText, &mediaGroupID, &msgDate)
		_ = w.svc.db.QueryRowContext(ctx,
			`SELECT COALESCE(title,''), COALESCE(username,'')
			 FROM chats WHERE peer_type=? AND peer_id=?`,
			item.PeerType, item.PeerID).Scan(&chatTitle, &chatUser)
	}
	dateStr := ""
	if msgDate > 0 {
		dateStr = time.Unix(msgDate, 0).UTC().Format(time.RFC3339)
	}
	meta := metadata.FileMetadata{
		Version: metadata.SchemaVersion,
		Message: metadata.MessageInfo{
			ID:           item.MessageID,
			Date:         dateStr,
			Chat:         metadata.ChatInfo{PeerType: item.PeerType, PeerID: item.PeerID, Title: chatTitle, Username: chatUser},
			Text:         msgText,
			MediaGroupID: mediaGroupID,
			Link:         metadata.BuildLink(item.PeerType, item.PeerID, chatUser, item.MessageID),
			SourceURL:    item.SourceURL,
		},
		File: metadata.FileInfo{
			Name:         fileName,
			OriginalName: item.FileName,
			MediaType:    item.MediaType,
			MimeType:     item.MimeType,
			Size:         size,
			ContentHash:  hash,
			MediaKey:     item.MediaKey,
		},
	}
	rawJSON, err := meta.Marshal()
	if err != nil {
		return nil
	}
	return rawJSON
}

// maybeWriteMetadataSidecar 在啟用元資料歸檔時寫入 `<finalPath>.meta.json` 並持久化至 task_items.metadata_json。
func (w *Worker) maybeWriteMetadataSidecar(ctx context.Context, t *Task, item Item, finalPath, fileName string, size int64, hash string) {
	if finalPath == "" {
		return
	}
	rawJSON := w.buildMetadataJSON(ctx, t, item, fileName, size, hash)
	if len(rawJSON) == 0 {
		return
	}
	_, _ = w.svc.db.ExecContext(ctx, "UPDATE task_items SET metadata_json=? WHERE id=?", string(rawJSON), item.ID)
	var meta metadata.FileMetadata
	if json.Unmarshal(rawJSON, &meta) == nil {
		if _, err := metadata.WriteSidecar(finalPath, meta); err != nil {
			w.log.Warn("寫入 .meta.json 失敗（不影響主檔）", "path", finalPath, "error", err)
		}
	}
}

// uploadMetadataSidecarIfPresent 若本地存在伴隨的 .meta.json，於主檔上傳成功後一併上傳至遠端同目錄。
func (w *Worker) uploadMetadataSidecarIfPresent(ctx context.Context, client *upload.Client, localPath, remoteDst string) {
	if localPath == "" || remoteDst == "" {
		return
	}
	sidecar := localPath + metadata.SidecarSuffix
	if _, err := os.Stat(sidecar); err != nil {
		return
	}
	_, _ = client.CopyTo(ctx, sidecar, remoteDst+metadata.SidecarSuffix, nil)
}

func (w *Worker) resolveEffectiveFileName(ctx context.Context, t *Task, item Item, origName string) string {
	// 分卷壓縮包必須維持同組一致的檔名前綴與分卷編號（如 .part1.rar / .part2.rar），
	// 套用含 {msg_id}/{time} 等變動佔位符的檔名模板會導致 7z 找不到續卷，因此直接保留原名。
	if archive.IsMultipartVolume(origName) {
		return origName
	}
	tmpl := strings.TrimSpace(t.Config.FilenameTemplate)
	if tmpl == "" {
		tmpl = strings.TrimSpace(w.readSettingString(ctx, "archive.filename_template"))
	}
	if tmpl == "" {
		return origName
	}
	var caption string
	var msgDate int64
	if item.PeerType != "" && item.PeerID > 0 && item.MessageID > 0 {
		_ = w.svc.db.QueryRowContext(ctx,
			`SELECT COALESCE(text,''), COALESCE(date,0) FROM messages WHERE peer_type=? AND peer_id=? AND message_id=?`,
			item.PeerType, item.PeerID, item.MessageID).Scan(&caption, &msgDate)
	}
	ts := time.Now().UTC()
	if msgDate > 0 {
		ts = time.Unix(msgDate, 0).UTC()
	}
	return rules.RenderFileName(tmpl, rules.NamingVars{
		Date:      ts,
		MessageID: item.MessageID,
		ChatID:    item.PeerID,
		OrigName:  origName,
		Caption:   caption,
	})
}

func (w *Worker) effectiveConflictPolicy(ctx context.Context, cfg Config) string {
	if p := strings.TrimSpace(cfg.ConflictPolicy); p != "" {
		return p
	}
	return strings.TrimSpace(w.readSettingString(ctx, "archive.conflict_policy"))
}

func (w *Worker) readSettingRaw(ctx context.Context, key string) string {
	if w.svc == nil || w.svc.db == nil {
		return ""
	}
	var raw string
	if err := w.svc.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&raw); err != nil {
		return ""
	}
	return strings.TrimSpace(raw)
}

func (w *Worker) readSettingString(ctx context.Context, key string) string {
	raw := w.readSettingRaw(ctx, key)
	if raw == "" {
		return ""
	}
	var s string
	if json.Unmarshal([]byte(raw), &s) == nil {
		return s
	}
	return strings.Trim(raw, `"`)
}

func (w *Worker) externalProxyEntries(ctx context.Context) []external.ProxyEntry {
	rawList := w.readSettingRaw(ctx, "external.proxies")
	legacy := strings.TrimSpace(w.readSettingString(ctx, "external.proxy"))
	if legacy == "" {
		legacy = strings.TrimSpace(w.readSettingString(ctx, "mediafire.proxy"))
	}
	return external.ParseProxyListJSON(rawList, legacy)
}

// resolveTaskProxy 依任務級 ProxyMode（direct / resolve_only / all）與 ProxyID 決定解析階段與下載階段各自使用的外部代理。
func (w *Worker) resolveTaskProxy(ctx context.Context, cfg Config) (resolveProxy, downloadProxy string) {
	mode := strings.ToLower(strings.TrimSpace(cfg.ProxyMode))
	if mode != ProxyModeResolveOnly && mode != ProxyModeAll {
		return "", ""
	}
	entries := w.externalProxyEntries(ctx)
	entry, ok := external.ResolveProxyEntry(entries, cfg.ProxyID)
	if !ok || strings.TrimSpace(entry.URL) == "" {
		if strings.TrimSpace(cfg.ProxyID) != "" && w.log != nil {
			w.log.Warn("任務指定的外部代理不存在或已刪除，將以直連繼續", "proxy_id", cfg.ProxyID)
		}
		return "", ""
	}
	if mode == ProxyModeAll {
		return entry.URL, entry.URL
	}
	return entry.URL, ""
}

// MediaFire 瀏覽器下載的設定鍵（由設定頁的 MediaFire 分區寫入）。
const (
	settingMediaFireEngine       = "mediafire.engine"
	settingMediaFireChromeMode   = "mediafire.chrome_mode"
	settingMediaFireChromePath   = "mediafire.chrome_path"
	settingMediaFireReadyTimeout = "mediafire.browser_timeout_sec"
	settingMediaFireHeadless     = "mediafire.chrome_headless"
)

// mediaFireSettings 讀取 MediaFire 以下載引擎為主的執行期設定；每個項目重新讀取，設定變更即時生效。
func (w *Worker) mediaFireSettings(ctx context.Context) external.MediaFireBrowserSettings {
	return external.ParseMediaFireBrowserSettings(
		w.readSettingString(ctx, settingMediaFireEngine),
		w.readSettingString(ctx, settingMediaFireChromeMode),
		w.readSettingString(ctx, settingMediaFireChromePath),
		w.readSettingInt(ctx, settingMediaFireReadyTimeout),
		w.readSettingString(ctx, settingMediaFireHeadless),
	)
}

// mediaFireSettingsForTask 合併全域 Chrome 環境設定與單一任務的下載引擎／下載方式覆寫。
// 若任務未顯式指定 ChromeMode 且代理模式為 resolve_only（僅解析走代理、下載轉直連），
// 自動改用 hybrid 模式使省代理流量的意圖直接生效。
func (w *Worker) mediaFireSettingsForTask(ctx context.Context, cfg Config) external.MediaFireBrowserSettings {
	s := w.mediaFireSettings(ctx)
	if eng := external.NormalizeMediaFireEngine(cfg.MediaFireEngine); eng != "" {
		s.Engine = eng
	}
	if mode := strings.ToLower(strings.TrimSpace(cfg.MediaFireChromeMode)); mode == external.MediaFireChromeModeBrowser || mode == external.MediaFireChromeModeHybrid {
		s.ChromeMode = mode
	} else if strings.EqualFold(strings.TrimSpace(cfg.ProxyMode), ProxyModeResolveOnly) {
		s.ChromeMode = external.MediaFireChromeModeHybrid
	}
	return s
}

// mediaFireBrowser 依任務有效設定與解析代理建立 MediaFire 用的瀏覽器工作階段；
// 引擎為 http 或任務不是 MediaFire 時回傳 nil。
// 瀏覽器的代理在啟動後無法變更，因此以任務開始時的解析代理為準。
func (w *Worker) mediaFireBrowser(ctx context.Context, t *Task) *external.LazyBrowserSession {
	if t.Type != TypeMediaFire {
		return nil
	}
	resolveProxy, _ := w.resolveTaskProxy(ctx, t.Config)
	return w.mediaFireSettingsForTask(ctx, t.Config).NewBrowser(resolveProxy, w.tempDir)
}

// recordMediaFireStageEvent 將 MediaFire 下載引擎的階段切換寫入 events 表，
// 讓日誌看得出何時改用瀏覽器、以及回退的原因。
func (w *Worker) recordMediaFireStageEvent(ctx context.Context, taskID int64, item Item, stage string) {
	if w.svc == nil || w.svc.db == nil {
		return
	}
	file := item.FileName
	if strings.HasPrefix(file, "item_") {
		file = ""
	}
	payload, _ := json.Marshal(map[string]string{"file": file, "stage": stage})
	_, _ = w.svc.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'info', ?, 'mediafire_stage', ?)`,
		time.Now().UnixMilli(), taskID, string(payload))
}

// readSettingInt 讀取整數設定；缺值或無法解析時回傳 0。
func (w *Worker) readSettingInt(ctx context.Context, key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(w.readSettingString(ctx, key)))
	if err != nil {
		return 0
	}
	return n
}

// telegraphHTTPClient 依任務級 ProxyMode 決定下載 Telegraph 圖片時走外部代理或預設直連 w.httpc。
func (w *Worker) telegraphHTTPClient(ctx context.Context, cfg Config) *http.Client {
	_, downloadProxy := w.resolveTaskProxy(ctx, cfg)
	if downloadProxy == "" {
		return w.httpc
	}
	c, err := external.NewSafeHTTPClientWithProxy(3*time.Minute, len(w.allowedImageHosts) > 0, downloadProxy, false, false)
	if err != nil {
		return w.httpc
	}
	c.CheckRedirect = w.httpc.CheckRedirect
	return c
}

func (w *Worker) readAria2Secret(ctx context.Context) string {
	if enc := strings.TrimSpace(w.readSettingString(ctx, "aria2.secret_enc")); enc != "" {
		plain, err := crypt.DecryptBase64(w.masterKey, enc)
		if err == nil {
			return string(plain)
		}
		w.log.Warn("解密 aria2.secret_enc 失敗", "error", err)
		return ""
	}
	// 向下相容舊版明文設定鍵（下次保存設定時會自動遷移為密文）
	return w.readSettingString(ctx, "aria2.secret")
}

func (w *Worker) readSettingLines(ctx context.Context, key string) []string {
	raw := w.readSettingString(ctx, key)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, ln := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			out = append(out, t)
		}
	}
	return out
}
