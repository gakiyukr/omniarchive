package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/nodes"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// staticPasswordProvider 僅存記憶體的工單密碼候選提供器（絕不落盤、不寫日誌）。
type staticPasswordProvider struct {
	byID map[int64]tasks.PasswordCandidate
	mu   sync.Mutex
	hits map[int64]bool
}

func newStaticPasswordProvider(list []tasks.PasswordCandidate) (*staticPasswordProvider, []int64) {
	p := &staticPasswordProvider{
		byID: make(map[int64]tasks.PasswordCandidate, len(list)),
		hits: make(map[int64]bool),
	}
	ids := make([]int64, 0, len(list))
	var syntheticID int64 = -1
	for _, cand := range list {
		if strings.TrimSpace(cand.Password) == "" {
			continue
		}
		id := cand.ID
		if id <= 0 {
			id = syntheticID
			syntheticID--
		}
		if _, exists := p.byID[id]; exists {
			continue
		}
		p.byID[id] = tasks.PasswordCandidate{ID: id, Password: cand.Password}
		ids = append(ids, id)
	}
	return p, ids
}

func (p *staticPasswordProvider) PasswordCandidates(_ context.Context, ids []int64) ([]tasks.PasswordCandidate, error) {
	out := make([]tasks.PasswordCandidate, 0, len(ids))
	for _, id := range ids {
		if cand, ok := p.byID[id]; ok {
			out = append(out, cand)
		}
	}
	return out, nil
}

func (p *staticPasswordProvider) MarkPasswordSuccess(_ context.Context, id int64) {
	if id <= 0 {
		return // 負數為手動密碼虛擬 ID，不需回報中控密碼庫計數
	}
	p.mu.Lock()
	p.hits[id] = true
	p.mu.Unlock()
}

func (p *staticPasswordProvider) Hits() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int64, 0, len(p.hits))
	for id := range p.hits {
		out = append(out, id)
	}
	return out
}

// Executor 在隔離的工單暫存空間中，以工單專屬迷你 SQLite 直接驅動原生 tasks.Worker，
// 100% 複用現有所有下載引擎（MediaFire/Chrome、yt-dlp、HTTP、Aria2、Telegraph、Rclone 跨雲、Telegram MTProto）、
// 解壓與自適應 rclone 上傳管線，確保子節點與中控行為完全一致且零憑證殘留。
type Executor struct {
	cfg    *Config
	client *Client
	log    *slog.Logger
}

// NewExecutor 建立工單執行器。
func NewExecutor(cfg *Config, client *Client, log *slog.Logger) *Executor {
	if log == nil {
		log = slog.Default()
	}
	return &Executor{cfg: cfg, client: client, log: log}
}

// Execute 執行單一 JobBundle，全程定時同步進度並於結束後回報完整結果與粉碎暫存憑證。
// isShuttingDown 用於區分「Agent 本機升級／重啟關閉」與「中控要求取消／暫停」：
// 若為本機升級關機且 keep_local=false，不上報 paused 讓中控租約回收給其他健康節點接手。
func (e *Executor) Execute(ctx context.Context, bundle *nodes.JobBundle, isShuttingDown func() bool) {
	taskID := bundle.Task.ID
	jobDir := filepath.Join(e.cfg.DataDir, "jobs", fmt.Sprintf("job_%d_%d", taskID, time.Now().UnixNano()))
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		e.reportFatal(taskID, fmt.Sprintf("子節點建立工單工作目錄失敗: %v", err))
		return
	}
	// 任務無論成功、失敗或取消，一律徹底清除本工單暫存目錄（含臨時 0600 rclone.conf、TG session 與 job.db）
	defer func() { _ = os.RemoveAll(jobDir) }()

	if err := os.MkdirAll(e.cfg.FilesDir, 0o755); err != nil {
		e.reportFatal(taskID, fmt.Sprintf("子節點建立檔案目錄失敗: %v", err))
		return
	}

	// 1. 準備迷你工單資料庫
	jobDBPath := filepath.Join(jobDir, "job.db")
	db, err := database.Open(jobDBPath)
	if err != nil {
		e.reportFatal(taskID, fmt.Sprintf("初始化工單資料庫失敗: %v", err))
		return
	}
	defer func() { _ = db.Close() }()
	if err := db.Migrate(context.Background()); err != nil {
		e.reportFatal(taskID, fmt.Sprintf("遷移工單資料庫失敗: %v", err))
		return
	}

	// 2. 偵測本機工具並準備 0600 臨時 rclone.conf
	_, rcloneBin, sevenZipBin, ytdlpBin, chromeBin := DetectTools(ctx, e.cfg)
	var rcloneConfPath string
	if strings.TrimSpace(bundle.RcloneINI) != "" {
		rcloneConfPath = filepath.Join(jobDir, "rclone.conf")
		if err := os.WriteFile(rcloneConfPath, []byte(bundle.RcloneINI), 0o600); err != nil {
			e.reportFatal(taskID, fmt.Sprintf("寫入臨時 rclone 配置失敗: %v", err))
			return
		}
	}

	// 3. 灌入工單設定、密碼提供器、任務與項目快照
	pwProvider, pwIDs := newStaticPasswordProvider(bundle.Passwords)
	if err := e.seedJobDB(db, bundle, pwIDs, ytdlpBin, chromeBin); err != nil {
		e.reportFatal(taskID, fmt.Sprintf("載入工單資料失敗: %v", err))
		return
	}

	// 4. 若為 Telegram 任務，使用工單下發的該節點唯一綁定帳號建立獨立 MTProto Manager
	var tgFetcher telegram.Fetcher
	var ephemeralKey [crypt.KeySize]byte
	_, _ = rand.Read(ephemeralKey[:])
	if bundle.TelegramAccount != nil {
		sessPath := filepath.Join(jobDir, "tg_session.enc")
		if err := telegram.SaveSessionData(
			telegram.NewEncryptedStorage(sessPath, ephemeralKey),
			bundle.TelegramAccount.SessionData,
		); err != nil {
			e.reportFatal(taskID, fmt.Sprintf("建立臨時 Telegram session 失敗: %v", err))
			return
		}
		tgCfg := config.TelegramConfig{
			APIID:       bundle.TelegramAccount.APIID,
			APIHash:     bundle.TelegramAccount.APIHash,
			DeviceModel: "omniarchive-agent",
			LangCode:    "zh-hans",
		}
		mgr, err := telegram.NewManager(tgCfg, sessPath, ephemeralKey, e.log)
		if err != nil {
			e.reportFatal(taskID, fmt.Sprintf("初始化子節點 Telegram Manager 失敗: %v", err))
			return
		}
		tgFetcher = mgr
	}

	// 5. 組裝原生 tasks.Worker 並啟動背景進度同步。
	// 若 keep_local=true，下載與解壓目錄落於子節點持久目錄（避免 defer os.RemoveAll(jobDir) 誤刪保留檔案）；
	// 敏感憑證（job.db、rclone.conf、tg_session.enc）與 tmp 一律置於 jobDir，結束立即粉碎。
	downloadsDir := filepath.Join(jobDir, "downloads")
	extractDir := filepath.Join(jobDir, "extract")
	if bundle.Task.Config.KeepLocal {
		downloadsDir = filepath.Join(e.cfg.DataDir, "downloads")
		extractDir = filepath.Join(e.cfg.DataDir, "extract")
		_ = os.MkdirAll(downloadsDir, 0o755)
		_ = os.MkdirAll(extractDir, 0o755)
	}
	localSvc := tasks.NewService(db)
	uploadCfg := upload.Config{
		Path:             rcloneBin,
		Mode:             upload.ModeUserConfig,
		RcloneConfigPath: rcloneConfPath,
		Transfers:        4,
		Retries:          3,
	}
	worker := tasks.NewWorker(tgFetcher, localSvc, tasks.WorkerOptions{
		DownloadsDir:   downloadsDir,
		TempDir:        filepath.Join(jobDir, "tmp"),
		ExtractDir:     extractDir,
		FilesDir:       e.cfg.FilesDir,
		Threads:        4,
		SevenZipPath:   sevenZipBin,
		MaxExtractSize: 10 << 30,
		MaxFileCount:   20000,
		Passwords:      pwProvider,
		Log:            e.log,
		Upload:         uploadCfg,
		MasterKey:      ephemeralKey,
	})

	syncCtx, stopSync := context.WithCancel(context.Background())
	var (
		syncWG      sync.WaitGroup
		lastEventID int64
		evMu        sync.Mutex
	)
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-syncCtx.Done():
				return
			case <-ticker.C:
				evMu.Lock()
				rep, newLast := collectProgress(db, taskID, lastEventID)
				if rep != nil {
					if err := e.client.ReportProgress(syncCtx, taskID, *rep); err == nil {
						lastEventID = newLast
					}
				}
				evMu.Unlock()
			}
		}
	}()

	// 6. 執行任務管線
	e.log.Info("開始執行工單", "task_id", taskID, "type", bundle.Task.Type, "title", bundle.Task.Title)
	runErr := worker.RunTask(ctx, taskID)
	stopSync()
	syncWG.Wait()

	// 若因 Agent 本機升級／關機中斷且任務 keep_local=false，不上報 paused 阻擋他機接手（中控租約逾時自動回收重派）
	if ctx.Err() != nil && isShuttingDown != nil && isShuttingDown() && !bundle.Task.Config.KeepLocal {
		e.log.Info("Agent 正在重啟／關機，保留任務由中控租約自動回收重派", "task_id", taskID)
		return
	}

	// 7. 彙整最終結果回報中控
	evMu.Lock()
	finalRep := collectComplete(db, taskID, lastEventID, pwProvider.Hits(), runErr, ctx.Err() != nil)
	evMu.Unlock()

	reportCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.client.CompleteJob(reportCtx, taskID, finalRep); err != nil {
		e.log.Error("回報工單終態至中控失敗", "task_id", taskID, "error", err)
	} else {
		e.log.Info("工單執行完成並已回報中控", "task_id", taskID, "final_status", finalRep.FinalStatus)
	}
}

func (e *Executor) reportFatal(taskID int64, msg string) {
	e.log.Warn("工單啟動前失敗", "task_id", taskID, "error", msg)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{"message": msg})
	_ = e.client.CompleteJob(ctx, taskID, nodes.CompleteReport{
		FinalStatus: string(tasks.StatusFailed),
		Error:       msg,
		ErrorCode:   string(errcode.NodeDispatchFailed),
		Events: []nodes.EventReport{{
			Level:   "error",
			Type:    "AGENT_INIT_FAILED",
			Payload: string(payload),
			TS:      time.Now().UnixMilli(),
		}},
	})
}

func (e *Executor) seedJobDB(db *database.DB, bundle *nodes.JobBundle, pwIDs []int64, ytdlpBin, chromeBin string) error {
	now := time.Now().UnixMilli()

	// 灌入設定白名單，並覆寫為子節點本機工具路徑
	settings := make(map[string]string, len(bundle.Settings)+2)
	for k, v := range bundle.Settings {
		settings[k] = v
	}
	if ytdlpBin != "" {
		settings["ytdlp.path"] = ytdlpBin
	}
	if chromeBin != "" {
		settings["mediafire.chrome_path"] = chromeBin
	}
	for k, v := range settings {
		if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			k, v, now); err != nil {
			return err
		}
	}

	// 若工單附帶解壓密碼候選，改寫本地副本的 PasswordMode 為 vault 並填入對應 ID（含手動密碼虛擬 ID）
	cfgCopy := bundle.Task.Config
	cfgCopy.ManualPasswordsEnc = ""
	if len(pwIDs) > 0 {
		cfgCopy.PasswordMode = "vault"
		cfgCopy.PasswordIDs = pwIDs
	}
	cfgJSON, err := json.Marshal(cfgCopy)
	if err != nil {
		return err
	}

	// 插入任務（狀態置 pending，讓 Worker 依項目實際進度自然 Claim 推進階段）
	var accID int64
	if bundle.TelegramAccount != nil {
		accID = bundle.TelegramAccount.AccountID
	}
	if _, err := db.Exec(`INSERT INTO tasks
		(id, type, peer_type, peer_id, title, status, phase, config, fingerprint,
		 total_items, done_items, failed_items, total_bytes, done_bytes, account_id,
		 error, attempts, created_at, started_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'pending', '', ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)`,
		bundle.Task.ID, string(bundle.Task.Type), bundle.Task.PeerType, bundle.Task.PeerID,
		bundle.Task.Title, string(cfgJSON), bundle.Task.Fingerprint,
		bundle.Task.TotalItems, bundle.Task.DoneItems, bundle.Task.FailedItems,
		bundle.Task.TotalBytes, bundle.Task.DoneBytes, accID,
		bundle.Task.Attempts, bundle.Task.CreatedAt, bundle.Task.StartedAt, now); err != nil {
		return err
	}

	for _, it := range bundle.Items {
		mismatch := 0
		if it.FormatMismatch {
			mismatch = 1
		}
		if _, err := db.Exec(`INSERT INTO task_items
			(id, task_id, peer_type, peer_id, message_id, media_type, file_name, file_size,
			 mime_type, media_key, source_url, status, skip_reason, local_path, part_offset,
			 archive_format, format_mismatch, extracted_dir, content_hash, metadata_json,
			 created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, bundle.Task.ID, it.PeerType, it.PeerID, it.MessageID, it.MediaType,
			it.FileName, it.FileSize, it.MimeType, it.MediaKey, it.SourceURL, it.Status,
			it.SkipReason, it.LocalPath, it.PartOffset, it.ArchiveFormat, mismatch,
			it.ExtractedDir, it.ContentHash, it.MetadataJSON, now, now); err != nil {
			return err
		}
	}

	// 為密碼庫候選（id > 0）插入無明文佔位列，避免 extractions.password_id 外鍵約束報錯（絕不寫入密碼明文）
	for _, pid := range pwIDs {
		if pid > 0 {
			_, _ = db.Exec(`INSERT OR IGNORE INTO passwords (id, label, ciphertext, created_at) VALUES (?, '', X'', ?)`, pid, now)
		}
	}

	// 灌入 Telegram 全部相關聊天（含評論討論群）與消息快照。
	// 僅在具備該帳號專屬 AccountAccessHash 時才寫入 account_chats，否則保留空白讓 Worker 自動 ResolveChannelAccessHash，避免 CHANNEL_INVALID。
	for _, c := range bundle.TelegramChats {
		if _, err := db.Exec(`INSERT OR REPLACE INTO chats
			(peer_type, peer_id, title, username, access_hash, chat_kind, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			c.PeerType, c.PeerID, c.Title, c.Username, c.AccessHash, c.ChatKind, now, now); err != nil {
			return err
		}
		if accID > 0 && c.AccountAccessHash != 0 {
			_, _ = db.Exec(`INSERT OR REPLACE INTO account_chats
				(account_id, peer_type, peer_id, access_hash, updated_at)
				VALUES (?, ?, ?, ?, ?)`, accID, c.PeerType, c.PeerID, c.AccountAccessHash, now)
		}
	}
	for _, m := range bundle.TelegramMessages {
		_, _ = db.Exec(`INSERT OR REPLACE INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size,
			 mime_type, media_key, media_group_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.PeerType, m.PeerID, m.MessageID, m.Date, m.Text, m.MediaType,
			m.FileName, m.FileSize, m.MimeType, m.MediaKey, m.MediaGroupID, now)
	}
	return nil
}

func collectProgress(db *database.DB, taskID, lastEventID int64) (*nodes.ProgressReport, int64) {
	var rep nodes.ProgressReport
	err := db.QueryRow(`SELECT status, COALESCE(phase,''), done_items, failed_items, total_bytes, done_bytes, COALESCE(error,''), COALESCE(error_code,'')
		FROM tasks WHERE id = ?`, taskID).
		Scan(&rep.Status, &rep.Phase, &rep.DoneItems, &rep.FailedItems, &rep.TotalBytes, &rep.DoneBytes, &rep.Error, &rep.ErrorCode)
	if err != nil {
		return nil, lastEventID
	}
	rep.Items = readItemReports(db, taskID)
	evs, newLast := readEventsSince(db, taskID, lastEventID)
	rep.Events = evs
	return &rep, newLast
}

func collectComplete(db *database.DB, taskID, lastEventID int64, hits []int64, runErr error, ctxCancelled bool) nodes.CompleteReport {
	var (
		status  string
		errStr  string
		errCode string
	)
	_ = db.QueryRow(`SELECT status, COALESCE(error,''), COALESCE(error_code,'') FROM tasks WHERE id = ?`, taskID).Scan(&status, &errStr, &errCode)

	finalStatus := status
	switch tasks.Status(finalStatus) {
	case tasks.StatusCompleted, tasks.StatusFailed, tasks.StatusPaused, tasks.StatusCancelled:
	default:
		if ctxCancelled || errors.Is(runErr, context.Canceled) {
			finalStatus = string(tasks.StatusPaused)
		} else if runErr != nil {
			finalStatus = string(tasks.StatusFailed)
			if errStr == "" {
				errStr = runErr.Error()
			}
		} else {
			finalStatus = string(tasks.StatusCompleted)
		}
	}
	if errStr == "" && runErr != nil && !ctxCancelled {
		errStr = runErr.Error()
	}
	if errStr != "" && errCode == "" {
		errCode = string(errcode.ClassifyMessage(errStr, ""))
	}

	evs, _ := readEventsSince(db, taskID, lastEventID)
	return nodes.CompleteReport{
		FinalStatus:    finalStatus,
		Error:          errStr,
		ErrorCode:      errCode,
		Items:          readItemReports(db, taskID),
		Uploads:        readUploadReports(db, taskID),
		Files:          readFileReports(db),
		Events:         evs,
		HitPasswordIDs: hits,
	}
}

func readItemReports(db *database.DB, taskID int64) []nodes.ItemReport {
	rows, err := db.Query(`SELECT
		id, COALESCE(peer_type,''), COALESCE(peer_id,0), COALESCE(message_id,0), COALESCE(media_type,''),
		status, COALESCE(skip_reason,''), COALESCE(file_name,''), COALESCE(file_size,0),
		COALESCE(part_offset,0), COALESCE(local_path,''), COALESCE(extracted_dir,''),
		COALESCE(archive_format,''), COALESCE(format_mismatch,0), COALESCE(content_hash,''), COALESCE(error,''), COALESCE(error_code,'')
		FROM task_items WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []nodes.ItemReport
	for rows.Next() {
		var (
			r        nodes.ItemReport
			mismatch int
		)
		if err := rows.Scan(&r.ID, &r.PeerType, &r.PeerID, &r.MessageID, &r.MediaType,
			&r.Status, &r.SkipReason, &r.FileName, &r.FileSize,
			&r.PartOffset, &r.LocalPath, &r.ExtractedDir, &r.ArchiveFormat, &mismatch, &r.ContentHash, &r.Error, &r.ErrorCode); err == nil {
			r.FormatMismatch = mismatch != 0
			out = append(out, r)
		}
	}
	return out
}

func readUploadReports(db *database.DB, taskID int64) []nodes.UploadReport {
	rows, err := db.Query(`SELECT
		COALESCE(task_item_id,0), remote_name, remote_path, status,
		COALESCE(bytes_total,0), COALESCE(bytes_done,0), COALESCE(speed_bps,0), COALESCE(attempts,1), COALESCE(error,''), COALESCE(error_code,''),
		created_at, updated_at
		FROM uploads WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []nodes.UploadReport
	for rows.Next() {
		var u nodes.UploadReport
		if err := rows.Scan(&u.TaskItemID, &u.RemoteName, &u.RemotePath, &u.Status,
			&u.BytesTotal, &u.BytesDone, &u.SpeedBPS, &u.Attempts, &u.Error, &u.ErrorCode, &u.CreatedAt, &u.UpdatedAt); err == nil {
			out = append(out, u)
		}
	}
	return out
}

func readFileReports(db *database.DB) []nodes.FileReport {
	rows, err := db.Query(`SELECT
		media_key, COALESCE(content_hash,''), COALESCE(file_name,''), COALESCE(file_size,0),
		COALESCE(mime_type,''), COALESCE(local_path,''), upload_status,
		COALESCE(remote_name,''), COALESCE(remote_path,'')
		FROM files ORDER BY id ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []nodes.FileReport
	for rows.Next() {
		var f nodes.FileReport
		if err := rows.Scan(&f.MediaKey, &f.ContentHash, &f.FileName, &f.FileSize,
			&f.MimeType, &f.LocalPath, &f.UploadStatus, &f.RemoteName, &f.RemotePath); err == nil {
			out = append(out, f)
		}
	}
	return out
}

func readEventsSince(db *database.DB, taskID, afterID int64) ([]nodes.EventReport, int64) {
	rows, err := db.Query(`SELECT id, ts, level, COALESCE(type,''), COALESCE(payload,'')
		FROM events WHERE task_id = ? AND id > ? ORDER BY id ASC LIMIT 100`, taskID, afterID)
	if err != nil {
		return nil, afterID
	}
	defer rows.Close()
	var (
		out     []nodes.EventReport
		maxSeen = afterID
	)
	for rows.Next() {
		var (
			id int64
			ev nodes.EventReport
		)
		if err := rows.Scan(&id, &ev.TS, &ev.Level, &ev.Type, &ev.Payload); err == nil {
			if id > maxSeen {
				maxSeen = id
			}
			out = append(out, ev)
		}
	}
	return out, maxSeen
}
