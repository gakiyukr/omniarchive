package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/metadata"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/telegraph"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// PasswordCandidate 為解壓密碼候選（明文僅存在於進程內存，不入庫不入日誌）。
type PasswordCandidate struct {
	ID       int64
	Password string
}

// PasswordProvider 提供解壓密碼候選（由 service.PasswordService 實現；
// 以接口解耦，tasks 包不直接依賴 service 包）。
type PasswordProvider interface {
	PasswordCandidates(ctx context.Context, ids []int64) ([]PasswordCandidate, error)
	MarkPasswordSuccess(ctx context.Context, id int64)
}

// AccountPool 為逐任務賬號分流接口（由 service.AccountPool 實現；
// 以接口解耦，tasks 包不直接依賴 database/service）。
// NextFetcher 輪詢返回 (賬號 ID, Fetcher)；無多賬號或全部不可用時
// 回 (0, nil, nil)——Worker 回退默認賬號。
type AccountPool interface {
	NextFetcher(ctx context.Context) (accountID int64, fetcher telegram.Fetcher, err error)
}

// Worker 執行任務的各階段（下載 → 解壓；上傳由 M5 擴充）。
//
// 執行契約（架構 §6.5）：
//   - ctx 取消（暫停 / 取消 / 關機）時，項目停在當前管道位置或 failed_*，
//     已下載的 .part、part_offset、已解壓產物一律保留；
//   - 已到達 downloaded/extracted/done/skipped 的項目絕不重做；
//   - 上傳失敗絕不回頭重新下載（R1 由 Retry 的重排規則保證）。
type Worker struct {
	mgr telegram.Fetcher
	svc *Service

	downloadsDir string // <data_dir>/downloads
	tempDir      string // <data_dir>/tmp（.part 暫存）
	extractDir   string // <data_dir>/extract（解壓產物根目錄）
	filesDir     string // 用戶檔案根目錄（dest_name 任務產物落此）

	threads int
	log     *slog.Logger

	// 解壓階段依賴（archive 任務）；pw 為 nil 表示無密碼庫
	sevenZipPath   string
	maxExtractSize int64
	maxFileCount   int
	pw             PasswordProvider

	// accounts 為多賬號分流池（nil = 單賬號模式，下載一律用 mgr）。
	accounts AccountPool
	// relayProvider 提供中轉頻道與 Helper Bot 加速參數（nil = 停用中轉加速）。
	relayProvider func(ctx context.Context) telegram.RelayOptions

	// 上傳階段依賴（rclone 模板配置；任務 config 提供目標 remote）
	uploadCfg upload.Config

	// masterKey 用於解密 settings 表中的加密密鑰（如 aria2.secret_enc）。
	masterKey [crypt.KeySize]byte

	// minFreeSpace 為下載目錄最低可用空間（位元組；0 = 不檢查）。
	minFreeSpace int64

	// httpc 為 Telegraph 圖片等下載用的 HTTP 客戶端（不經 MTProto）。
	// 設有整體 Timeout，避免異常伺服器用慢串流長時間佔住 worker。
	httpc *http.Client

	// allowedImageHosts 為額外允許的圖片 host（自建 Telegraph 鏡像 / 測試用）。
	// 官方站台由 telegraph.AllowedImageHost 判定，此處僅為補充。
	allowedImageHosts []string

	// finalPathMu 序列化「找空檔名 → 發布檔案」：多個並行任務可能共用同一個
	// dest_name 資料夾，若 stat 與 rename 之間被另一任務插入同名檔，
	// Linux 會靜默覆蓋、Windows 會直接報錯。
	finalPathMu sync.Mutex
}

// WorkerOptions 為 Worker 構建參數。
type WorkerOptions struct {
	DownloadsDir string
	TempDir      string
	ExtractDir   string
	FilesDir     string
	Threads      int
	// 解壓相關（archive 任務）
	SevenZipPath   string
	MaxExtractSize int64
	MaxFileCount   int
	Passwords      PasswordProvider
	Log            *slog.Logger
	// Accounts 為多賬號分流池（nil = 單賬號，全部下載用 mgr）。
	Accounts AccountPool
	// RelayProvider 動態回傳 Helper Bot 中轉加速設定。
	RelayProvider func(ctx context.Context) telegram.RelayOptions
	// 上傳相關（rclone 模板；任務 config.target_remote 提供目標）
	Upload upload.Config
	// MasterKey 用於解密 settings 表中以 AES-256-GCM 儲存的密鑰（例如 aria2.secret_enc）。
	MasterKey [crypt.KeySize]byte
	// MinFreeSpace 為下載目錄最低可用空間（位元組；0 = 不檢查）
	MinFreeSpace int64
	// AllowedImageHosts 為額外允許的 Telegraph 圖片 host（自建鏡像 / 測試用）；
	// 官方 telegra.ph / telegraph.org 永遠允許，不需列在此處。
	AllowedImageHosts []string
}

// NewWorker 建立任務 Worker。
func NewWorker(mgr telegram.Fetcher, svc *Service, opt WorkerOptions) *Worker {
	if opt.Threads <= 0 {
		opt.Threads = 4
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	w := &Worker{
		mgr:               mgr,
		svc:               svc,
		downloadsDir:      opt.DownloadsDir,
		tempDir:           opt.TempDir,
		extractDir:        opt.ExtractDir,
		filesDir:          opt.FilesDir,
		threads:           opt.Threads,
		log:               opt.Log,
		sevenZipPath:      opt.SevenZipPath,
		maxExtractSize:    opt.MaxExtractSize,
		maxFileCount:      opt.MaxFileCount,
		pw:                opt.Passwords,
		accounts:          opt.Accounts,
		relayProvider:     opt.RelayProvider,
		uploadCfg:         opt.Upload,
		masterKey:         opt.MasterKey,
		minFreeSpace:      opt.MinFreeSpace,
		allowedImageHosts: opt.AllowedImageHosts,
	}
	w.httpc = &http.Client{
		// 整體逾時：避免惡意／異常伺服器用極慢串流長時間佔住 worker
		Timeout: 3 * time.Minute,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
		// 跳轉目標必須通過與初始請求相同的 SSRF / 域名檢查，防止 3xx 繞過
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("telegraph: 重新導向次數過多")
			}
			if !w.allowedImageURL(req.URL.String()) {
				return fmt.Errorf("telegraph: 拒絕重新導向至未允許的 URL %q", req.URL.Hostname())
			}
			return nil
		},
	}
	return w
}

// ErrDiskFull 表示磁碟可用空間低於閾值——任務應「暫停」而非「失敗」
// （架構風險 #13：等用戶騰出空間後 resume 續跑）。
var ErrDiskFull = errors.New("tasks: 磁碟可用空間不足")

// RunTask 執行單一任務至當前可完成的所有階段（下載 + 解壓 + 上傳）。
// 呼叫前任務必須為 PENDING；以原子 Claim 領取（多 Worker 競爭安全）。
// 回傳 nil 表示任務進入終態或被 context 取消（進度已持久化）。
func (w *Worker) RunTask(ctx context.Context, taskID int64) error {
	t, err := w.svc.Get(ctx, taskID)
	if err != nil {
		return err
	}

	// 原子領取：規則 R2 推斷起始階段並直接轉移（競爭失敗者直接返回）
	start, claimed, err := w.svc.Claim(ctx, taskID)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}

	// 建立可由 Pause/Cancel 即時中斷的子 context，避免大檔下載、解壓或上傳無法即時停下
	runCtx, cancel := context.WithCancel(ctx)
	cancelToken := w.svc.registerCancel(taskID, cancel)
	defer func() {
		w.svc.unregisterCancel(taskID, cancelToken)
		cancel()
	}()

	// 關閉 Claim 與註冊取消之間的窗口：若 Pause/Cancel 恰在兩者之間生效，
	// cancelActive 當時找不到登記項，必須在此自行發現並停止，避免繼續執行。
	if w.taskStopped(runCtx, taskID) {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}

	// 只有「需要 MTProto 的下載階段」才需要 Fetcher。
	// Telegraph 圖片、純上傳、解壓/上傳階段都不需要——若全域 mgr 為 nil
	// （例如只用賬號卡片憑證，或純 Telegraph 部署），不應因此卡住任務。
	var (
		accountID int64
		fetcher   telegram.Fetcher
	)
	if start == StatusDownloading && !IsNonMTProtoTask(t.Type) {
		accountID, fetcher, err = w.taskFetcher(runCtx, taskID)
		if err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			// 沒有可用連線（可能发生在調度後連線才失效）：回到 PENDING 待命，
			// 而不是標 failed——填入憑證／啟用賬號卡片後即可自動執行。
			now := time.Now().UnixMilli()
			ec := string(errcode.ClassifyMessage(err.Error(), "tg"))
			// 必須帶狀態 CAS：使用者可能剛好在取連線與此 UPDATE 之間 Pause／Cancel，
			// 無條件覆寫會把已暫停／取消的任務拉回 pending 並被重新派發。
			res, uerr := w.svc.db.ExecContext(ctx,
				"UPDATE tasks SET status = 'pending', phase = '', error = ?, error_code = ?, updated_at = ? "+
					"WHERE id = ? AND status = ?",
				err.Error(), ec, now, taskID, string(start))
			if uerr == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					// 狀態已被使用者改變，不再記錄「回到待命」事件，直接結束本次執行
					return nil
				}
			}
			w.svc.recordEvent(ctx, taskID, StatusPending, err.Error(), ec)
			return nil
		}
	}

	switch start {
	case StatusDownloading:
		if err := w.runDownloadPhase(runCtx, taskID, accountID, fetcher); err != nil {
			return err
		}
		if runCtx.Err() != nil {
			return nil
		}
		return w.maybeExtractPhase(runCtx, t)
	case StatusExtracting:
		if err := w.runExtractPhase(runCtx, t); err != nil {
			return err
		}
		if runCtx.Err() != nil {
			return nil
		}
		return w.maybeUploadPhase(runCtx, t)
	case StatusUploading:
		return w.runUploadPhase(runCtx, t)
	case StatusCompleted:
		return nil // Claim 已轉移終態
	default:
		return fmt.Errorf("任務 %d 的起始階段為 %s，無對應執行邏輯", taskID, start)
	}
}

// targetedAccountPool 為選配介面：支援按指定帳號 ID 取得本機 MTProto Fetcher，
// 以及確認系統是否已啟用帳號卡片管理（啟用後禁止回退舊版 session.enc）。
type targetedAccountPool interface {
	FetcherForAccount(ctx context.Context, accountID int64) (telegram.Fetcher, error)
}

type accountPoolGuard interface {
	HasAnyAccount(ctx context.Context) bool
}

// taskFetcher 決定本任務的下載賬號：
//   - 若任務配置指定了 TargetAccountID：向本機池精準取得該帳號（若已綁定遠端節點則直接報錯拒絕）；
//   - 否則由多賬號池輪詢選定並記錄到任務；
//   - 若系統已啟用帳號卡片管理，無本機可用卡時直接報錯，絕不回退舊版單一 session.enc（防與子節點衝突）。
func (w *Worker) taskFetcher(ctx context.Context, taskID int64) (int64, telegram.Fetcher, error) {
	var targetAccountID int64
	if t, err := w.svc.Get(ctx, taskID); err == nil {
		targetAccountID = t.Config.TargetAccountID
		// 子節點模式（無本地帳號池，但已由中控綁定單一專屬帳號並透過 w.mgr 注入）直接沿用該帳號 ID。
		if w.accounts == nil && w.mgr != nil && t.AccountID > 0 {
			return t.AccountID, w.mgr, nil
		}
	}
	if targetAccountID > 0 && w.accounts != nil {
		if tp, ok := w.accounts.(targetedAccountPool); ok {
			f, err := tp.FetcherForAccount(ctx, targetAccountID)
			if err != nil {
				return 0, nil, fmt.Errorf("telegram: 指定的帳號 #%d 不可在本機使用: %w", targetAccountID, err)
			}
			_ = w.svc.SetAccount(ctx, taskID, targetAccountID)
			w.log.Info("任務使用指定帳號", "task_id", taskID, "account_id", targetAccountID)
			return targetAccountID, f, nil
		}
	}
	if w.accounts != nil {
		accID, f, err := w.accounts.NextFetcher(ctx)
		if err == nil && accID > 0 && f != nil {
			if err := w.svc.SetAccount(ctx, taskID, accID); err != nil {
				w.log.Warn("記錄任務賬號失敗", "task_id", taskID, "account_id", accID, "error", err)
			}
			w.log.Info("任務已分流至賬號", "task_id", taskID, "account_id", accID)
			return accID, f, nil
		}
		if err != nil {
			w.log.Warn("賬號分流失敗", "task_id", taskID, "error", err)
		}
		if guard, ok := w.accounts.(accountPoolGuard); ok && guard.HasAnyAccount(ctx) {
			return 0, nil, fmt.Errorf("telegram: 中控本機無可用的啟用帳號（已分配給子節點的帳號不可在中控本機連線）")
		}
	}
	if w.mgr != nil {
		return 0, w.mgr, nil
	}
	return 0, nil, fmt.Errorf("telegram: 無可用下載連線（請設定全域 API 憑證或新增並啟用賬號卡片）")
}

// taskStopped 回報任務是否已被使用者暫停或取消。
// Worker 在項目／階段交界處檢查 DB 狀態，讓 Web / CLI 的 pause、cancel
// 能及時生效——否則 worker 會一路跑到下一個 Transition 才發現狀態已變，
// 並因 paused/cancelled 不在合法轉移表而報錯、任務卡住。
// 讀取失敗時回 false（由既有錯誤路徑處理，不擅自中斷任務）。
func (w *Worker) taskStopped(ctx context.Context, taskID int64) bool {
	t, err := w.svc.Get(ctx, taskID)
	if err != nil {
		return false
	}
	return t.Status == StatusPaused || t.Status == StatusCancelled
}

// transitionTask 包裝 Worker 的階段狀態轉移。若因併發的暫停／取消／終態
// 競爭使目標轉移已不合法，重讀確認任務已停止或已終態時視為乾淨停止，
// 不再把合法的競爭回報為執行錯誤（避免 RunTask 回錯留下無人處理的任務）。
func (w *Worker) transitionTask(ctx context.Context, taskID int64, to Status, errMsg string) error {
	if err := w.svc.Transition(ctx, taskID, to, errMsg); err != nil {
		if errors.Is(err, ErrInvalidTransition) {
			if w.taskStopped(context.Background(), taskID) {
				return nil
			}
			if t, gerr := w.svc.Get(context.Background(), taskID); gerr == nil {
				switch t.Status {
				case StatusCompleted, StatusFailed, StatusCancelled:
					return nil
				}
			}
		}
		return err
	}
	return nil
}

// runDownloadPhase 執行下載階段（逐項處理，單項失敗不中斷）。
func (w *Worker) runDownloadPhase(ctx context.Context, taskID, accountID int64, fetcher telegram.Fetcher) error {
	t, err := w.svc.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if t.Config.RetryItemID > 0 {
		return nil // 單項上傳重試不重跑下載階段
	}
	// Telegraph 圖片為一般 HTTP 下載，不經 MTProto（無 peer / file_reference）
	if t.Type == TypeTelegraph {
		return w.runTelegraphDownloadPhase(ctx, t)
	}
	// 外部下載源（yt-dlp / HTTP 直鏈 / Aria2）不經 MTProto
	if t.Type == TypeYtdlp || t.Type == TypeDirectLink || t.Type == TypeAria2 || t.Type == TypeMediaFire {
		return w.runExternalDownloadPhase(ctx, t)
	}
	items, err := w.svc.Items(ctx, taskID, "")
	if err != nil {
		return err
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil // 進度已由各步驟持久化
		}
		if w.taskStopped(ctx, taskID) {
			return nil // 使用者暫停／取消：乾淨停止，保留已入庫進度
		}

		// 已到達位置或終態的項目：絕不重做（R1）
		switch item.Status {
		case ItemDone, ItemSkipped, ItemDownloaded, ItemExtracted:
			continue
		case ItemFailedEX, ItemExtracting, ItemFailedUP, ItemUploading:
			continue
		}

		if err := w.downloadItemWithAccount(ctx, accountID, item, t.Config.DestName, t.Config.AutoUpload, t.Type == TypeArchive && t.Config.Extract, fetcher); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			// 磁碟空間不足：任務暫停（非失敗），等用戶騰出空間後 resume
			if errors.Is(err, ErrDiskFull) {
				w.log.Warn("磁碟空間不足，任務暫停", "task_id", taskID, "error", err)
				return w.transitionTask(ctx, taskID, StatusPaused, err.Error())
			}
			w.log.Warn("任務項目下載失敗",
				"task_id", taskID, "item_id", item.ID, "message_id", item.MessageID, "error", err)
			if uerr := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
				Status: ItemFailedDL,
				Error:  err.Error(),
			}); uerr != nil {
				return uerr
			}
		}
		_ = w.svc.RefreshCounters(ctx, taskID)
	}

	// 下載階段完成：終態交由 finalizeTask 統一判定（避免雙重標記）
	_ = w.svc.RefreshCounters(ctx, taskID)
	return nil
}

// ── Telegraph 圖片下載 ──

// runTelegraphDownloadPhase 執行 Telegraph 圖片下載（HTTP，逐項處理）。
// 狀態語意與 Telegram 下載一致：失敗標 failed_dl（retry 只重試失敗項）、
// 磁碟不足則暫停任務、已到達位置（downloaded/done/skipped）絕不重做。
func (w *Worker) runTelegraphDownloadPhase(ctx context.Context, t *Task) error {
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if w.taskStopped(ctx, t.ID) {
			return nil // 使用者暫停／取消
		}
		switch item.Status {
		case ItemDone, ItemSkipped, ItemDownloaded, ItemExtracted:
			continue
		case ItemFailedEX, ItemExtracting, ItemFailedUP, ItemUploading:
			continue
		}

		if err := w.downloadTelegraphItem(ctx, t, item); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			if errors.Is(err, ErrDiskFull) {
				w.log.Warn("磁碟空間不足，任務暫停", "task_id", t.ID, "error", err)
				return w.transitionTask(ctx, t.ID, StatusPaused, err.Error())
			}
			w.log.Warn("Telegraph 圖片下載失敗",
				"task_id", t.ID, "item_id", item.ID, "url", item.SourceURL, "error", err)
			if uerr := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
				Status: ItemFailedDL,
				Error:  err.Error(),
			}); uerr != nil {
				return uerr
			}
		}
		_ = w.svc.RefreshCounters(ctx, t.ID)
	}
	_ = w.svc.RefreshCounters(ctx, t.ID)
	return nil
}

// downloadTelegraphItem 下載單張圖片：.part 續傳 → rename → SHA-256 → 登記。
// 產物落 <files_dir>/<dest_name>/（與 Telegram 任務同一套資料夾規則），
// 因此後續上傳階段、本地檔案管理都能直接沿用。
func (w *Worker) downloadTelegraphItem(ctx context.Context, t *Task, item Item) error {
	if item.SourceURL == "" {
		return fmt.Errorf("項目缺少圖片 URL")
	}
	if w.minFreeSpace > 0 {
		free, ferr := FreeSpace(w.downloadsDir)
		if ferr == nil && free < w.minFreeSpace {
			return fmt.Errorf("%w：下載目錄可用空間 %d 位元組，低於閾值 %d",
				ErrDiskFull, free, w.minFreeSpace)
		}
	}

	if item.Status != ItemDownloading {
		if err := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading}); err != nil {
			return err
		}
	}

	partPath := filepath.Join(w.partDir(t.ID), fmt.Sprintf("%d.part", item.ID))
	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return fmt.Errorf("建立暫存目錄失敗: %w", err)
	}
	partOffset := item.PartOffset
	if st, statErr := os.Stat(partPath); statErr == nil {
		partOffset = st.Size() // crash 殘留以實際檔案大小為準
	} else {
		// .part 不存在（已 rename 發布、被清理或從未寫入）時絕不能沿用
		// DB 的 part_offset 續傳：以空檔 + 全檔 offset 續傳會產出幾乎全 0
		// 的空洞檔案（或 Telegraph 對 416 永遠重試）。從頭重新下載。
		partOffset = 0
	}

	size, contentType, err := w.fetchToPart(ctx, t.Config, item, partPath, partOffset)
	if err != nil {
		return fmt.Errorf("下載失敗: %w", err)
	}
	if size == 0 {
		return fmt.Errorf("下載內容為空（HTTP 回應 0 位元組）")
	}

	fileName := item.FileName
	if fileName == "" {
		fileName = telegraph.FileNameFromURL(item.SourceURL)
	}
	// URL 沒有副檔名時（如 /image/png）依 Content-Type 補上，避免產出無類型檔案
	if filepath.Ext(fileName) == "" {
		if ext := extForContentType(contentType); ext != "" {
			fileName += ext
		}
	}
	finalPath, err := w.finalizeAndRename(partPath, t.ID, t.Config.DestName, fileName)
	if err != nil {
		return err
	}

	hash, err := sha256File(finalPath)
	if err != nil {
		return fmt.Errorf("計算 SHA-256 失敗: %w", err)
	}
	key := item.MediaKey
	if key == "" {
		key = telegraphMediaKey(item.SourceURL)
	}
	info := telegram.MediaInfo{
		Key:      key,
		Kind:     telegram.MediaPhoto,
		FileName: fileName,
		Size:     size,
		MimeType: telegraph.MimeType(fileName),
	}
	dupPath, err := w.findContentDup(ctx, hash, key)
	if err != nil {
		return err
	}
	if dupPath != "" && t.Config.DestName == "" {
		// 無資料夾名（防禦路徑）：沿用既有檔案，不重複佔磁碟。
		// 仍為此 media_key 登記 alias 列指向共用實體檔，供上傳標記／
		// 後續身份去重與引用追蹤使用。
		if err := os.Remove(finalPath); err != nil {
			return fmt.Errorf("移除重複檔案失敗: %w", err)
		}
		if err := w.registerFile(ctx, info, dupPath, hash); err != nil {
			return err
		}
		return w.settleItem(ctx, item, ItemUpdate{
			Status:      ItemSkipped,
			SkipReason:  "duplicate_content",
			ContentHash: hash,
		})
	}

	if err := w.registerFile(ctx, info, finalPath, hash); err != nil {
		return err
	}
	// 回填大小與最終檔名（可能因 Content-Type 補了副檔名）：任務統計與 UI
	// 才會顯示正確位元組數與實際落地檔名
	if _, err := w.svc.db.ExecContext(ctx,
		"UPDATE task_items SET file_size = ?, file_name = ? WHERE id = ?",
		size, fileName, item.ID); err != nil {
		return err
	}

	next := ItemDone
	if w.taskHasUpload(ctx, t.ID) {
		next = ItemDownloaded // 上傳階段接手
	}
	return w.settleItem(ctx, item, ItemUpdate{
		Status:      next,
		LocalPath:   finalPath,
		ContentHash: hash,
	})
}

// maxTelegraphImageBytes 為單張 Telegraph 圖片的下載上限（防磁碟 DoS）。
const maxTelegraphImageBytes = 32 << 20

// allowedImageURL 判定來源 URL 是否可下載：官方 Telegraph 站台永遠允許，
// WorkerOptions.AllowedImageHosts 可補充自建鏡像／測試用的 host。
func (w *Worker) allowedImageURL(raw string) bool {
	if telegraph.AllowedImageHost(raw) {
		return true
	}
	if len(w.allowedImageHosts) == 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range w.allowedImageHosts {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		if allowed != "" && (host == allowed || strings.HasSuffix(host, "."+allowed)) {
			return true
		}
	}
	return false
}

// fetchToPart 以 HTTP GET 下載到 .part 檔（offset > 0 時用 Range 續傳），
// 回傳檔案最終位元組數與 Content-Type。每 200ms 落一次 part_offset，
// 暫停/斷線後可續傳。
func (w *Worker) fetchToPart(ctx context.Context, cfg Config, item Item, partPath string, offset int64) (int64, string, error) {
	// 防禦舊資料：source_url 可能是在加上白名單之前寫入的任意 URL。
	if !w.allowedImageURL(item.SourceURL) {
		return 0, "", fmt.Errorf("圖片 URL 不在允許的 Telegraph 站台：%s", item.SourceURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, item.SourceURL, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", "omniarchive/1.0 (telegraph image archiver)")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	httpClient := w.telegraphHTTPClient(ctx, cfg)
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	// 416：只有 Content-Range 的總長度與本地 .part 完全一致才算「已完成」，
	// 否則（資源已變更、.part 過時或過長）必須截斷重下，不能直接沿用。
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		_ = resp.Body.Close()
		total, ok := external.ParseTotalFrom416(resp.Header.Get("Content-Range"))
		if ok && total == offset {
			if st, statErr := os.Stat(partPath); statErr == nil && st.Size() == offset {
				return st.Size(), resp.Header.Get("Content-Type"), nil
			}
		}
		_ = os.Remove(partPath)
		offset = 0
		req2, rerr := http.NewRequestWithContext(ctx, http.MethodGet, item.SourceURL, nil)
		if rerr != nil {
			return 0, "", rerr
		}
		req2.Header.Set("User-Agent", "omniarchive/1.0 (telegraph image archiver)")
		resp, err = httpClient.Do(req2)
		if err != nil {
			return 0, "", err
		}
	}
	defer resp.Body.Close()
	contentType := resp.Header.Get("Content-Type")
	// 206：校驗 Content-Range 起始位移確實等於 offset，錯位則截斷重下，
	// 避免把新資源的中段接到舊內容後方拼出損壞檔（並被永久入庫）。
	if resp.StatusCode == http.StatusPartialContent && offset > 0 {
		if start, ok := external.ParseStartFrom206(resp.Header.Get("Content-Range")); ok && start != offset {
			_ = resp.Body.Close()
			_ = os.Remove(partPath)
			offset = 0
			req3, rerr := http.NewRequestWithContext(ctx, http.MethodGet, item.SourceURL, nil)
			if rerr != nil {
				return 0, "", rerr
			}
			req3.Header.Set("User-Agent", "omniarchive/1.0 (telegraph image archiver)")
			resp, err = httpClient.Do(req3)
			if err != nil {
				return 0, "", err
			}
			defer resp.Body.Close()
			contentType = resp.Header.Get("Content-Type")
		}
	}
	if resp.ContentLength > maxTelegraphImageBytes {
		return 0, contentType, fmt.Errorf("圖片過大（%d > %d 位元組）",
			resp.ContentLength, maxTelegraphImageBytes)
	}

	mode := os.O_CREATE | os.O_WRONLY
	switch {
	case offset > 0 && resp.StatusCode == http.StatusPartialContent:
		mode |= os.O_APPEND
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		// .part 已完整（或超出伺服器檔案）：直接沿用現有內容
		if st, statErr := os.Stat(partPath); statErr == nil {
			if st.Size() > maxTelegraphImageBytes {
				return 0, contentType, fmt.Errorf("暫存檔超過 %d 位元組上限", maxTelegraphImageBytes)
			}
			return st.Size(), contentType, nil
		}
		return 0, contentType, fmt.Errorf("HTTP %d", resp.StatusCode)
	case resp.StatusCode == http.StatusOK:
		// 新檔，或伺服器不支援 Range：一律從頭寫，避免拼接出損壞檔
		offset = 0
		mode |= os.O_TRUNC
	default:
		return 0, contentType, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	f, err := os.OpenFile(partPath, mode, 0o640)
	if err != nil {
		return 0, contentType, err
	}
	defer f.Close()

	// 有些伺服器不送 Content-Length：仍以 LimitReader 限制累積總大小
	// （含已續傳 offset，多讀 1 byte 用來偵測超長，避免多次續傳繞過 32 MiB 上限）。
	remaining := int64(maxTelegraphImageBytes) - offset
	if remaining < 0 {
		return offset, contentType, fmt.Errorf("圖片超過 %d 位元組上限", maxTelegraphImageBytes)
	}
	body := io.LimitReader(resp.Body, remaining+1)
	buf := make([]byte, 64*1024)
	done := offset
	last := time.Now()
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return done, contentType, werr
			}
			done += int64(n)
			if time.Since(last) >= 200*time.Millisecond {
				_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
					Status:        ItemDownloading,
					PartOffset:    done,
					HasPartOffset: true,
				})
				last = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return done, contentType, rerr
		}
	}
	if done > maxTelegraphImageBytes {
		return done, contentType, fmt.Errorf("圖片超過 %d 位元組上限", maxTelegraphImageBytes)
	}
	if err := f.Sync(); err != nil {
		return done, contentType, err
	}
	_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
		Status:        ItemDownloading,
		PartOffset:    done,
		HasPartOffset: true,
	})
	return done, contentType, nil
}

// extForContentType 依 Content-Type 推導副檔名（僅接受圖片/常見媒體類型），
// 用於 URL 本身沒有副檔名的情況；無法判斷時回傳空字串。
func extForContentType(ct string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	if base == "" {
		return ""
	}
	if exts, err := mime.ExtensionsByType(base); err == nil && len(exts) > 0 {
		return exts[0]
	}
	switch base {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	}
	return ""
}

// shouldExtractTask 判斷任務是否應執行解壓階段（支援 archive、外部下載源與本地解壓上傳任務）。
func shouldExtractTask(taskType TaskType, cfg Config) bool {
	if !cfg.Extract {
		return false
	}
	switch taskType {
	case TypeArchive, TypeYtdlp, TypeDirectLink, TypeAria2, TypeMediaFire, TypeLocalProcess:
		return true
	default:
		return false
	}
}

// multipartGroupState 彙總同任務中同一分卷壓縮包組的狀態。
type multipartGroupState struct {
	missingVolumes []string // 尚未下載完成（pending/downloading/failed_dl）的成員檔名
	hasPrimary     bool     // 同任務中是否存在該分卷組的入口首卷
	members        []Item   // 屬於該分卷組的全部項目
}

// multipartPlan 彙總整個任務的分卷狀態與下載完成門檻：
// 只要任務內含分卷壓縮包，必須等全任務下載階段全部完成（無任何 pending/downloading/failed_dl），
// 才由主卷統一執行解壓，主卷成功後再一次性將同組續卷結算為 skipped(multipart_secondary)。
type multipartPlan struct {
	hasIncompleteDownloads  bool
	incompleteDownloadNames []string
	groups                  map[string]*multipartGroupState
}

// itemVolumeCheckName 推導項目的分卷比對檔名：
// 依序取 FileName（排除尚未下載落盤的 item_NNN 佔位名）> LocalPath 基名 > SourceURL 路徑檔名。
func itemVolumeCheckName(it Item) string {
	if name := strings.TrimSpace(it.FileName); name != "" && !strings.HasPrefix(name, "item_") {
		return name
	}
	if it.LocalPath != "" {
		return filepath.Base(it.LocalPath)
	}
	if rawURL := strings.TrimSpace(it.SourceURL); rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
			segs := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(segs) > 0 {
				cand := segs[len(segs)-1]
				if strings.EqualFold(cand, "file") && len(segs) >= 2 {
					cand = segs[len(segs)-2]
				}
				if strings.Contains(strings.ToLower(u.Hostname()), "mediafire.com") {
					cand = strings.ReplaceAll(cand, "+", " ")
				}
				if unesc, uerr := url.PathUnescape(cand); uerr == nil {
					cand = unesc
				}
				if clean := strings.TrimSpace(path.Base(cand)); clean != "" {
					return clean
				}
			}
		}
	}
	return strings.TrimSpace(it.FileName)
}

// buildMultipartPlan 掃描任務全量項目，建立分卷組索引與全任務未完成下載標記。
func buildMultipartPlan(items []Item) *multipartPlan {
	plan := &multipartPlan{
		groups: make(map[string]*multipartGroupState),
	}
	for _, it := range items {
		name := itemVolumeCheckName(it)
		switch it.Status {
		case ItemPending, ItemDownloading, ItemFailedDL:
			plan.hasIncompleteDownloads = true
			plan.incompleteDownloadNames = append(plan.incompleteDownloadNames, name)
		}
		gk, isPrimary, _ := archive.VolumeGroupKeyForFile(name)
		if gk == "" {
			continue
		}
		st := plan.groups[gk]
		if st == nil {
			st = &multipartGroupState{}
			plan.groups[gk] = st
		}
		st.members = append(st.members, it)
		if isPrimary {
			st.hasPrimary = true
		}
		switch it.Status {
		case ItemPending, ItemDownloading, ItemFailedDL:
			st.missingVolumes = append(st.missingVolumes, name)
		}
	}
	return plan
}

// isMultipartItem 判斷項目是否為分卷壓縮包成員（明確分卷格式，或同任務含 ≥2 個成員的舊式 .rar+.r00 / .zip+.z01）。
func (p *multipartPlan) isMultipartItem(it Item) bool {
	if p == nil {
		return false
	}
	name := itemVolumeCheckName(it)
	if archive.IsMultipartVolume(name) {
		return true
	}
	gk, _, _ := archive.VolumeGroupKeyForFile(name)
	if gk == "" {
		return false
	}
	st := p.groups[gk]
	return st != nil && len(st.members) > 1
}

// isWaitingForAllDownloads 回報分卷項目是否必須等待任務內所有下載項目全部完成後才能解壓。
func (p *multipartPlan) isWaitingForAllDownloads(it Item) (bool, []string) {
	if p == nil || !p.isMultipartItem(it) {
		return false, nil
	}
	if p.hasIncompleteDownloads {
		return true, p.incompleteDownloadNames
	}
	return false, nil
}

// hasGroupPrimary 回報同任務內是否存在與該項目同分卷組的入口主卷。
func (p *multipartPlan) hasGroupPrimary(it Item) bool {
	if p == nil {
		return false
	}
	gk, _, _ := archive.VolumeGroupKeyForFile(itemVolumeCheckName(it))
	if gk == "" {
		return false
	}
	st := p.groups[gk]
	return st != nil && st.hasPrimary
}

// shouldDeferRawMultipartUpload 在啟用解壓的任務中，任何分卷原檔（不論主卷或續卷）皆不得在未解壓狀態下被直接上傳。
func (p *multipartPlan) shouldDeferRawMultipartUpload(t *Task, it Item) bool {
	if p == nil || t == nil || it.Status != ItemDownloaded || it.ArchiveFormat == "none" {
		return false
	}
	if !shouldExtractTask(t.Type, t.Config) {
		return false
	}
	return p.isMultipartItem(it)
}

// maybeExtractPhase 下載階段結束後：允許解壓的任務且存在待解壓項目時進入解壓階段。
func (w *Worker) maybeExtractPhase(ctx context.Context, t *Task) error {
	if w.taskStopped(ctx, t.ID) {
		return nil
	}
	if !shouldExtractTask(t.Type, t.Config) {
		// 純下載任務：無解壓階段，續查上傳階段
		return w.maybeUploadPhase(ctx, t)
	}

	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}
	plan := buildMultipartPlan(items)
	forceExtract := shouldExtractTask(t.Type, t.Config)
	hasExtractWork := false
	for _, it := range items {
		// archive 候選（或強制解壓模式下尚未判定為非壓縮包的項目）且已下載／解壓中／失敗 → 需解壓
		if (forceExtract || it.MediaType == string(telegram.MediaArchive)) &&
			it.ArchiveFormat != "none" &&
			(it.Status == ItemDownloaded || it.Status == ItemFailedEX || it.Status == ItemExtracting) {
			if waiting, _ := plan.isWaitingForAllDownloads(it); waiting {
				continue
			}
			// 有對應主卷的續卷只隨主卷一起結算，不單獨觸發解壓階段
			if archive.IsSecondaryVolume(itemVolumeCheckName(it)) && plan.hasGroupPrimary(it) {
				continue
			}
			hasExtractWork = true
		}
	}
	if !hasExtractWork {
		return w.maybeUploadPhase(ctx, t)
	}

	if err := w.transitionTask(ctx, t.ID, StatusExtracting, ""); err != nil {
		return err
	}
	if err := w.runExtractPhase(ctx, t); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	return w.maybeUploadPhase(ctx, t)
}

// runExtractPhase 執行解壓階段（逐項：magic bytes 驗證 → 預檢 → 密碼候選 → 記錄）。
// 分卷規則：全任務有任一未完成下載時暫緩全部分卷解壓；全部下載完成後僅解主卷，
// 主卷解壓成功時一併結算同組續卷為 skipped(multipart_secondary)。
func (w *Worker) runExtractPhase(ctx context.Context, t *Task) error {
	if w.taskStopped(ctx, t.ID) {
		return nil
	}
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}
	plan := buildMultipartPlan(items)

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if w.taskStopped(ctx, t.ID) {
			return nil // 使用者暫停／取消
		}
		// 僅處理已下載的壓縮包候選與解壓失敗重試項
		switch item.Status {
		case ItemDownloaded, ItemFailedEX, ItemExtracting:
			if item.ArchiveFormat == "none" {
				continue
			}
			if !shouldExtractTask(t.Type, t.Config) && item.MediaType != string(telegram.MediaArchive) {
				continue
			}
		default:
			continue
		}

		// 鐵律 1：只要偵測到是分卷壓縮包且任務內仍有未完成下載項目，一律等待全部下載完成後再解壓主卷。
		if waiting, pendingNames := plan.isWaitingForAllDownloads(item); waiting {
			w.log.Info("任務尚有未完成下載項目，分卷壓縮包等待全部下載完成後再解壓主卷",
				"task_id", t.ID, "item_id", item.ID, "file_name", itemVolumeCheckName(item),
				"pending_downloads", strings.Join(pendingNames, ", "))
			continue
		}

		// 鐵律 2：有對應主卷的續卷絕不單獨進入解壓流程，待主卷解壓成功後統一結算。
		if archive.IsSecondaryVolume(itemVolumeCheckName(item)) && plan.hasGroupPrimary(item) {
			continue
		}

		if err := w.extractItem(ctx, t, item, plan); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			w.log.Warn("任務項目解壓失敗",
				"task_id", t.ID, "item_id", item.ID, "message_id", item.MessageID, "error", err)
			if uerr := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
				Status: ItemFailedEX,
				Error:  err.Error(),
			}); uerr != nil {
				return uerr
			}
		}
		_ = w.svc.RefreshCounters(ctx, t.ID)
	}
	return nil
}

// maybeUploadPhase 解壓階段結束後：任務配置 auto_upload 且存在待上傳項目時
// 進入上傳階段（downloaded=單檔、extracted=目錄、failed_up=重試）。
func (w *Worker) maybeUploadPhase(ctx context.Context, t *Task) error {
	if w.taskStopped(ctx, t.ID) {
		return nil
	}
	if !t.Config.AutoUpload || t.Config.TargetRemote == "" {
		// 無上傳配置：全部到位即完成
		return w.finalizeTask(ctx, t.ID)
	}
	if w.effectiveUploadConfig(ctx).Path == "" {
		return w.transitionTask(ctx, t.ID, StatusFailed,
			"任務配置上傳但 rclone 未配置（upload.rclone_path）")
	}

	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}
	plan := buildMultipartPlan(items)
	hasUploadWork := false
	for _, it := range items {
		switch it.Status {
		case ItemDownloaded:
			// 鐵律 3：解壓任務中的分卷原檔（主卷或續卷）永不直接上傳，須等解壓完成後上傳解壓產物
			if plan.shouldDeferRawMultipartUpload(t, it) {
				continue
			}
			hasUploadWork = true
		case ItemExtracted, ItemFailedUP, ItemUploading:
			hasUploadWork = true
		}
	}
	if !hasUploadWork {
		return w.finalizeTask(ctx, t.ID)
	}

	if err := w.transitionTask(ctx, t.ID, StatusUploading, ""); err != nil {
		return err
	}
	return w.runUploadPhase(ctx, t)
}

// remoteDestination 組裝 rclone 目標：remote:<path>/<資料夾>/<檔名>。
// 資料夾名與本機產物目錄同名（或任務指定）；若 remote 路徑末段已是同名
// 資料夾則不重複建立。純上傳任務不再產生 <task_id>/ 這類自動層級。
func remoteDestination(remote, remotePath, folder, fileName string, isDir bool) string {
	base := strings.Trim(remotePath, "/")
	f := ""
	// 空資料夾名代表「不要這一層」；但非空輸入經 sanitize 退化成 unnamed 時
	// （全為符號／控制字元）必須保留該層，否則檔案會被平鋪到遠端路徑根目錄，
	// 繞過「不得靜默平鋪」的防呆。本機產物同樣落在 unnamed/，兩邊結構一致。
	if strings.TrimSpace(folder) != "" {
		f = sanitizeFileName(folder)
	}
	if f != "" && base != "" && path.Base(base) == f {
		f = ""
	}
	parts := make([]string, 0, 3)
	if base != "" {
		parts = append(parts, base)
	}
	if f != "" {
		parts = append(parts, f)
	}
	if !isDir && fileName != "" {
		parts = append(parts, fileName)
	}
	p := strings.Join(parts, "/")
	if p == "" {
		return remote + ":"
	}
	if isDir {
		return remote + ":" + p + "/"
	}
	return remote + ":" + p
}

// uploadFolder 決定雲端資料夾名，順序為：任務指定的 remote_folder >
// dest_name（本機產物資料夾）> 本機路徑的父目錄名。純數字目錄名是
// <downloads>/<task_id>/ 這類自動目錄，不作為雲端資料夾（使用者明確要求
// 不要任務號層級）。回傳空值代表 caller 必須先要求使用者指定名字，
// 不能在建立任務時靜默把檔案平鋪到目標根目錄。
func uploadFolder(cfg Config, localPath string) string {
	if f := strings.TrimSpace(cfg.RemoteFolder); f != "" {
		return f
	}
	if f := strings.TrimSpace(cfg.DestName); f != "" {
		return f
	}
	if localPath != "" {
		name := filepath.Base(filepath.Dir(localPath))
		if name != "" && !isNumericName(name) {
			return name
		}
	}
	return ""
}

// hasUploadSource 判斷項目是否有可上傳的本地產物；uploadItem 會自行決定
// 用 copyto（單檔）或 copy（目錄），此處只需確認至少一個來源存在。
func hasUploadSource(item Item) bool {
	return item.LocalPath != "" || item.ExtractedDir != ""
}

// runUploadPhase 執行上傳階段：rclone copyto（單檔）/ copy（解壓目錄）。
// 上傳失敗僅重試上傳（item 保留 downloaded/extracted 產物，R1 保證不重下載）。
func (w *Worker) runUploadPhase(ctx context.Context, t *Task) error {
	if t.Type == TypeTransfer {
		return w.runTransferPhase(ctx, t)
	}
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return err
	}

	// 先篩選本階段要處理的項目，再以固定併發數分派。
	// 上傳來源必須存在：downloaded 用 local_path、extracted 用 extracted_dir，
	// failed_up（僅重跑上傳階段）兩者任一即可。舊邏輯對 failed_up 要求兩個
	// 路徑同時存在，會把單檔重試項目整批跳過。
	plan := buildMultipartPlan(items)
	pending := make([]Item, 0, len(items))
	for _, item := range items {
		switch item.Status {
		case ItemDownloaded:
			// 鐵律 3：解壓任務中的分卷原檔絕不偷跑當普通單檔上傳
			if plan.shouldDeferRawMultipartUpload(t, item) {
				continue
			}
		case ItemExtracted, ItemFailedUP, ItemUploading:
		default:
			continue
		}
		// 單筆上傳重試：只處理使用者點的那一項，其餘 failed_up 保持原狀
		if t.Config.RetryItemID > 0 && item.ID != t.Config.RetryItemID {
			continue
		}
		if !hasUploadSource(item) {
			continue
		}
		pending = append(pending, item)
	}
	if len(pending) == 0 {
		return w.finalizeTask(ctx, t.ID)
	}

	baseCfg := w.effectiveUploadConfig(ctx)
	if p := w.effectiveConflictPolicy(ctx, t.Config); p != "" {
		baseCfg.ConflictPolicy = p
	}
	sources := make([]upload.UploadSource, 0, len(pending))
	for _, item := range pending {
		if item.ExtractedDir != "" && item.Status != ItemDownloaded {
			sources = append(sources, upload.UploadSource{
				Path:         item.ExtractedDir,
				IsDir:        true,
				FallbackSize: item.FileSize,
			})
		} else if item.LocalPath != "" {
			sources = append(sources, upload.UploadSource{
				Path:         item.LocalPath,
				IsDir:        false,
				FallbackSize: item.FileSize,
			})
		}
	}
	workload := upload.InspectUploadWorkload(sources)
	adaptedCfg, profile := upload.AdaptConfig(baseCfg, workload)
	concurrency := profile.Concurrency

	w.log.Info("上傳階段開始（自動適配 rclone 參數）",
		"task_id", t.ID,
		"items", len(pending),
		"profile", profile.Name,
		"files", workload.FileCount,
		"total_bytes", workload.TotalBytes,
		"max_file_bytes", workload.MaxFileBytes,
		"concurrency", concurrency,
		"transfers", adaptedCfg.Transfers,
		"checkers", adaptedCfg.Checkers,
		"buffer_size", adaptedCfg.BufferSize,
		"multi_thread_streams", adaptedCfg.MultiThreadStreams,
		"no_traverse", adaptedCfg.NoTraverse,
	)
	w.recordUploadAdaptiveEvent(ctx, t.ID, profile, adaptedCfg)

	// 目標遠端存在性預檢：整批任務僅查詢一次 rclone listremotes，避免每個項目重複啟動子進程；
	// 僅在至少有一筆項目能決定雲端資料夾名時才預檢，保留「空資料夾名不依賴 rclone 即刻報錯」的防呆順序。
	hasValidFolder := false
	for _, item := range pending {
		if w.resolveUploadFolder(ctx, t.Config, item) != "" {
			hasValidFolder = true
			break
		}
	}
	if hasValidFolder {
		remote, remotePath, splitErr := upload.SplitRemotePath(t.Config.TargetRemote)
		var (
			precheckErr error
			preClient   *upload.Client
		)
		if splitErr != nil {
			precheckErr = splitErr
		} else if c, cerr := upload.NewClient(adaptedCfg); cerr != nil {
			precheckErr = cerr
		} else {
			preClient = c
			ok, herr := preClient.HasRemote(ctx, remote)
			if herr != nil {
				precheckErr = fmt.Errorf("查詢 rclone remote 失敗: %w", herr)
			} else if !ok {
				precheckErr = fmt.Errorf("remote %q 不存在於當前 rclone 配置模式（%s）", remote, adaptedCfg.Mode)
			}
		}
		if precheckErr != nil {
			for _, item := range pending {
				_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
					Status: ItemFailedUP,
					Error:  precheckErr.Error(),
				})
			}
			_ = w.svc.RefreshCounters(ctx, t.ID)
			return w.finalizeTask(ctx, t.ID)
		}
		// 併發上傳前先以單進程串行預建所有遠端目標目錄：
		// PikPak / Google Drive 等 ID 型網盤允許同層存在同名資料夾，若直接同時啟動多個
		// rclone copyto 子進程往尚未存在的目錄寫入，會因競態建出兩個同名資料夾導致檔案分散。
		if preClient != nil {
			w.ensureRemoteDirs(ctx, t, preClient, remote, remotePath, pending)
		}
	}

	sem := make(chan struct{}, concurrency)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)

	for _, item := range pending {
		if ctx.Err() != nil {
			break
		}
		if w.taskStopped(ctx, t.ID) {
			break // 使用者暫停／取消：不再派發新的上傳
		}
		wg.Add(1)
		go func(item Item) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			// 取得併發槽位後再次檢查：派發時尚在執行，但等待槽位期間
			// 使用者可能已暫停／取消；絕不開始新的上傳。
			if ctx.Err() != nil || w.taskStopped(ctx, t.ID) {
				return
			}
			if err := w.uploadItem(ctx, t, item, adaptedCfg); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return
				}
				w.log.Warn("任務項目上傳失敗",
					"task_id", t.ID, "item_id", item.ID, "message_id", item.MessageID, "error", err)
				if uerr := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
					Status: ItemFailedUP,
					Error:  err.Error(),
				}); uerr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = uerr
					}
					mu.Unlock()
				}
			}
			_ = w.svc.RefreshCounters(ctx, t.ID)
		}(item)
	}
	wg.Wait()

	// Pause／Cancel 會讓在途 uploadItem 以 context 取消返回，而取消路徑不會呼叫
	// finishUpload，該筆 uploads 會永遠停在 'uploading'（唯一清理點是重啟時的
	// RecoverForRestart）。此處就地收尾本任務的所有殘留 uploading 記錄。
	if ctx.Err() != nil || w.taskStopped(ctx, t.ID) {
		_, _ = w.svc.db.ExecContext(context.WithoutCancel(ctx), `UPDATE uploads SET
			status = 'failed', error = '上傳隨任務取消而中止', error_code = ?, updated_at = ?
			WHERE task_id = ? AND status = 'uploading'`,
			string(errcode.ClassifyMessage("上傳隨任務取消而中止", "upload")), time.Now().UnixMilli(), t.ID)
	}

	if ctx.Err() != nil {
		return nil
	}
	if w.taskStopped(ctx, t.ID) {
		return nil // 暫停／取消：已完成的上傳已入庫，交由 resume 接手
	}
	if firstErr != nil {
		return firstErr
	}
	w.cleanupExpandedArchives(ctx, t, adaptedCfg)
	return w.finalizeTask(ctx, t.ID)
}

// cleanupExpandedArchives 在所有解壓展開子項目上傳完成後，執行父壓縮包對應的收尾工作：
// 1. 若原壓縮包帶有 .meta.json Sidecar，補傳至目標資料夾；
// 2. keep_local=false 時刪除已清空的解壓目錄，並按 delete_archive_after_extract 清理原壓縮包。
// 只要該父項下仍有任何未完成或失敗的子項目，即完全保留現場以便後續重試。
func (w *Worker) cleanupExpandedArchives(ctx context.Context, t *Task, adaptedCfg upload.Config) {
	items, err := w.svc.Items(ctx, t.ID, "")
	if err != nil {
		return
	}
	for _, parent := range items {
		if parent.SkipReason != SkipReasonExtractedExpanded || parent.ExtractedDir == "" {
			continue
		}
		var totalChildren, unfinishedChildren int
		if err := w.svc.db.QueryRowContext(ctx, `SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status NOT IN ('done','skipped') THEN 1 ELSE 0 END), 0)
			FROM task_items
			WHERE task_id = ? AND peer_type = ? AND peer_id = ?`,
			t.ID, PeerTypeExtracted, parent.ID).Scan(&totalChildren, &unfinishedChildren); err != nil {
			continue
		}
		if totalChildren == 0 || unfinishedChildren > 0 {
			continue
		}

		// 若原壓縮包伴隨 .meta.json，補傳至與解壓檔相同的遠端資料夾
		if parent.LocalPath != "" {
			sidecar := parent.LocalPath + metadata.SidecarSuffix
			if _, statErr := os.Stat(sidecar); statErr == nil {
				if folder := w.resolveUploadFolder(ctx, t.Config, parent); folder != "" {
					if remote, remotePath, serr := upload.SplitRemotePath(t.Config.TargetRemote); serr == nil {
						if client, cerr := upload.NewClient(adaptedCfg); cerr == nil {
							sideDst := remoteDestination(remote, remotePath, folder, filepath.Base(parent.LocalPath)+metadata.SidecarSuffix, false)
							_, _ = client.CopyTo(ctx, sidecar, sideDst, nil)
						}
					}
				}
			}
		}

		if !t.Config.KeepLocal {
			if err := os.RemoveAll(parent.ExtractedDir); err == nil {
				_, _ = w.svc.db.ExecContext(ctx,
					"UPDATE task_items SET extracted_dir = '', updated_at = ? WHERE id = ?",
					time.Now().UnixMilli(), parent.ID)
				w.pruneEmptyParentDirs(filepath.Dir(parent.ExtractedDir))
			}
			if t.Config.DeleteArchiveAfterExtract && parent.LocalPath != "" {
				w.removeArchiveAndSecondaryVolumes(ctx, t.ID, parent, items)
			}
		}
	}
}

// resolveUploadFolder 推導雲端資料夾名：對解壓展開子項目（peer_type='extracted'）若 config 未填資料夾名，
// 自動回溯父壓縮包項目的本機路徑或檔名推導，避免子項目落於數字目錄下而無法決定雲端資料夾。
func (w *Worker) resolveUploadFolder(ctx context.Context, cfg Config, item Item) string {
	if f := uploadFolder(cfg, item.LocalPath); f != "" {
		return f
	}
	if item.PeerType == PeerTypeExtracted && item.PeerID > 0 && w.svc != nil && w.svc.db != nil {
		var parentLocal, parentName string
		if err := w.svc.db.QueryRowContext(ctx,
			"SELECT COALESCE(local_path,''), COALESCE(file_name,'') FROM task_items WHERE id = ?",
			item.PeerID).Scan(&parentLocal, &parentName); err == nil {
			if f := uploadFolder(cfg, parentLocal); f != "" {
				return f
			}
			if base := archive.TrimArchiveStem(parentName); base != "" && !isNumericName(base) {
				return base
			}
		}
	}
	return ""
}

// remoteMkdirMu 串行化跨任務與單任務的遠端目標目錄預建，
// 防止多任務同時建立相同上級目錄（如 pikpak-new:gakiyukr/NSFW/Z-Zzyuri）觸發同層同名資料夾競態。
var remoteMkdirMu sync.Mutex

// ensureRemoteDirs 收集本次批次待上傳項目的所有不重複遠端目標目錄，以單進程串行執行 rclone mkdir。
// 若遇不支援或禁止 mkdir 的後端僅記錄警告並交由後續 copyto 自行處理，不阻斷任務。
func (w *Worker) ensureRemoteDirs(ctx context.Context, t *Task, client *upload.Client, remote, remotePath string, items []Item) {
	seen := make(map[string]bool)
	dirs := make([]string, 0, 2)
	addDir := func(d string) {
		trimmed := strings.TrimRight(strings.TrimSpace(d), "/")
		if trimmed == "" || strings.HasSuffix(trimmed, ":") || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		dirs = append(dirs, trimmed)
	}
	for _, item := range items {
		folder := w.resolveUploadFolder(ctx, t.Config, item)
		if folder == "" {
			continue
		}
		dirDst := remoteDestination(remote, remotePath, folder, "", true)
		// 若為未扁平化的相對子路徑（如 sub/001.jpg），連同子目錄一併預建
		if item.PeerType == PeerTypeExtracted {
			if rel := cleanExtractedRelPath(item.FileName); rel != "" && strings.Contains(rel, "/") {
				subDir := path.Dir(rel)
				if subDir != "" && subDir != "." {
					addDir(strings.TrimRight(dirDst, "/") + "/" + subDir)
					continue
				}
			}
		}
		addDir(dirDst)
	}
	if len(dirs) == 0 {
		return
	}
	remoteMkdirMu.Lock()
	defer remoteMkdirMu.Unlock()
	for _, d := range dirs {
		if ctx.Err() != nil {
			return
		}
		if err := client.Mkdir(ctx, d); err != nil {
			w.log.Warn("預先建立遠端目標目錄失敗（將由上傳階段繼續嘗試）",
				"task_id", t.ID, "remote_dir", d, "error", err)
		}
	}
}

// uploadConcurrency 決定同時進行的上傳數：沿用 rclone transfers 設定
// （可由設定頁熱更新），限制 1–16，避免同時開過多 rclone 進程。
func (w *Worker) uploadConcurrency(ctx context.Context) int {
	n := w.uploadCfg.Transfers
	if cfg := w.effectiveUploadConfig(ctx); cfg.Transfers > 0 {
		n = cfg.Transfers
	}
	if n < 1 {
		n = 1
	}
	if n > 16 {
		n = 16
	}
	return n
}

// effectiveUploadConfig 以啟動配置為底，套用 settings 表的執行期覆寫。
// Web「設定」頁保存的 rclone 參數因此不必重啟服務即生效；上傳目標本身
// 仍由任務 config 決定，不受此處影響。讀取失敗一律沿用啟動值（保守）。
func (w *Worker) effectiveUploadConfig(ctx context.Context) upload.Config {
	cfg := w.uploadCfg
	if w.svc == nil || w.svc.db == nil {
		return cfg
	}
	read := func(key string) (string, bool) {
		var raw string
		if err := w.svc.db.QueryRowContext(ctx,
			"SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
			return "", false
		}
		var v string
		if err := json.Unmarshal([]byte(raw), &v); err == nil {
			return v, true
		}
		return strings.Trim(raw, `"`), true
	}
	if v, ok := read("upload.rclone_path"); ok && strings.TrimSpace(v) != "" {
		cfg.Path = strings.TrimSpace(v)
	}
	if eff, ok := external.ResolveEffectiveToolPath(external.ToolRclone, w.effectiveDataDir(), cfg.Path); ok {
		cfg.Path = eff
	}
	if v, ok := read("upload.config_mode"); ok && v != "" {
		cfg.Mode = v
	}
	if v, ok := read("upload.bwlimit"); ok {
		cfg.BWLimit = v // 允許以空值取消限速
	}
	if v, ok := read("upload.transfers"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Transfers = n
		}
	}
	if v, ok := read("upload.retries"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Retries = n
		}
	}
	if v, ok := read("archive.conflict_policy"); ok && v != "" {
		cfg.ConflictPolicy = v
	}
	return cfg
}

// effectiveDataDir 由暫存或下載目錄推導資料根目錄（供解析託管工具模組路徑）。
func (w *Worker) effectiveDataDir() string {
	if strings.TrimSpace(w.tempDir) != "" {
		return filepath.Dir(filepath.Clean(w.tempDir))
	}
	if strings.TrimSpace(w.downloadsDir) != "" {
		return filepath.Dir(filepath.Clean(w.downloadsDir))
	}
	if strings.TrimSpace(w.extractDir) != "" {
		return filepath.Dir(filepath.Clean(w.extractDir))
	}
	return ""
}

// effectiveSevenZipPath 以 settings["extract.sevenzip_path"] 為主，並自動回退程式託管 7z 與系統 PATH。
func (w *Worker) effectiveSevenZipPath(ctx context.Context) string {
	bin := strings.TrimSpace(w.sevenZipPath)
	if w.svc != nil && w.svc.db != nil {
		var raw string
		if err := w.svc.db.QueryRowContext(ctx,
			"SELECT value FROM settings WHERE key = 'extract.sevenzip_path'").Scan(&raw); err == nil {
			var v string
			if err := json.Unmarshal([]byte(raw), &v); err == nil {
				if strings.TrimSpace(v) != "" {
					bin = strings.TrimSpace(v)
				}
			} else if s := strings.TrimSpace(strings.Trim(raw, `"`)); s != "" {
				bin = s
			}
		}
	}
	if eff, ok := external.ResolveEffectiveToolPath(external.Tool7z, w.effectiveDataDir(), bin); ok {
		return eff
	}
	return bin
}

// recordUploadAdaptiveEvent 將本次任務自動選用的 rclone 上傳參數寫入 events 表供日誌檢視。
func (w *Worker) recordUploadAdaptiveEvent(ctx context.Context, taskID int64, p upload.AdaptiveProfile, cfg upload.Config) {
	if w.svc == nil || w.svc.db == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"profile":              p.Name,
		"label":                p.Label,
		"files":                p.Workload.FileCount,
		"total_bytes":          p.Workload.TotalBytes,
		"concurrency":          p.Concurrency,
		"transfers":            cfg.Transfers,
		"checkers":             cfg.Checkers,
		"buffer_size":          cfg.BufferSize,
		"multi_thread_streams": cfg.MultiThreadStreams,
	})
	_, _ = w.svc.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'info', ?, 'upload_adaptive', ?)`,
		time.Now().UnixMilli(), taskID, string(payload))
}

// uploadItem 執行單項上傳：依任務級自適應參數呼叫 rclone copyto/copy →
// uploads 表記錄 → files 狀態更新 → 按配置清理本地。
func (w *Worker) uploadItem(ctx context.Context, t *Task, item Item, taskCfg upload.Config) error {
	// 資料夾名檢查前置（不依賴 rclone）：無法決定雲端資料夾名時直接失敗，
	// 與 Web 端「自動上傳必填資料夾名」同一契約——絕不靜默平鋪到目標根目錄
	// （CLI 建立的任務可能沒有 dest_name，而本機產物落在純數字的
	// <downloads>/<task_id>/ 目錄）。
	folder := w.resolveUploadFolder(ctx, t.Config, item)
	if folder == "" {
		return fmt.Errorf(
			"無法決定雲端資料夾名：任務未指定 dest_name / remote_folder，" +
				"且本機產物位於自動生成的數字目錄——請為任務補上資料夾名（retry 前修改 config）後重試")
	}

	// 來源與目標語意：downloaded=單檔 copyto；extracted=目錄 copy。
	// 雲端目錄與本機產物資料夾同名（或用戶指定），不再自動加任務號層級。
	var (
		src        string
		fileName   string
		useCopyDir bool
	)
	switch {
	case item.ExtractedDir != "" && item.Status != ItemDownloaded:
		// 解壓產物（目錄）優先上傳
		src = item.ExtractedDir
		useCopyDir = true
	case item.LocalPath != "":
		src = item.LocalPath
		fileName = filepath.Base(item.LocalPath)
		// 解壓展開後的子項目保留相對於解壓根目錄的子資料夾結構（例如 sub/001.jpg）
		if item.PeerType == PeerTypeExtracted {
			if rel := cleanExtractedRelPath(item.FileName); rel != "" {
				fileName = rel
			}
		}
	default:
		return fmt.Errorf("項目無可上傳產物（local_path 與 extracted_dir 均為空）")
	}

	// 單檔 copyto 進一步依該單檔實際大小微調（例如大檔任務裡夾帶的數 KB 小檔不開多線程與大緩衝）；
	// 目錄 copy（解壓產物）則完整沿用任務級自適應後的 Transfers / Checkers / BufferSize。
	itemCfg := taskCfg
	if !useCopyDir {
		sz := item.FileSize
		if st, serr := os.Stat(src); serr == nil && st.Mode().IsRegular() {
			sz = st.Size()
		}
		itemCfg = upload.TuneForSingleFile(taskCfg, sz)
	}
	client, err := upload.NewClient(itemCfg)
	if err != nil {
		return err
	}

	remote, remotePath, err := upload.SplitRemotePath(t.Config.TargetRemote)
	if err != nil {
		return err
	}
	dst := remoteDestination(remote, remotePath, folder, fileName, useCopyDir)

	// 標記進入上傳中 + 建立 uploads 記錄
	if item.Status != ItemUploading {
		if err := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemUploading}); err != nil {
			return err
		}
	}
	uploadID, err := w.insertUpload(ctx, t.ID, item.ID, remote, dst, item.FileSize)
	if err != nil {
		return err
	}

	// 上傳（NDJSON 進度節流落庫）；單檔用 copyto、解壓目錄用 copy
	uploadedBytes := int64(0)
	progressFn := func(done, total int64, speed float64) {
		uploadedBytes = done
		_ = w.updateUploadProgress(ctx, uploadID, done, total, speed)
	}
	var result *upload.UploadResult
	var uerr error
	if useCopyDir {
		result, uerr = client.Copy(ctx, src, dst, progressFn)
	} else {
		result, uerr = client.CopyTo(ctx, src, dst, progressFn)
	}

	if uerr != nil {
		_ = w.finishUpload(context.WithoutCancel(ctx), uploadID, "failed", uploadedBytes, 0, uerr.Error())
		return fmt.Errorf("上傳失敗: %w", uerr)
	}
	_ = w.finishUpload(ctx, uploadID, "success", result.Bytes, int64(result.SpeedBps), "")

	// 先上傳伴隨的 .meta.json 元資料檔，再進行本地清理，避免 KeepLocal=false 先刪掉檔案導致漏傳
	if !useCopyDir {
		w.uploadMetadataSidecarIfPresent(ctx, client, src, dst)
	} else if item.LocalPath != "" {
		sidecar := item.LocalPath + metadata.SidecarSuffix
		if _, statErr := os.Stat(sidecar); statErr == nil {
			sideDst := strings.TrimRight(dst, "/") + "/" + filepath.Base(item.LocalPath) + metadata.SidecarSuffix
			_, _ = client.CopyTo(ctx, sidecar, sideDst, nil)
		}
	}

	// files 表更新：只有「上傳的正是 media_key 所屬的原始檔案」時才能標為
	// uploaded。解壓目錄上傳（useCopyDir）時原始壓縮包並未被上傳；若照樣標記，
	// 「本機檔案」頁會把它列為可清理，使用者確認後刪掉的是從未上傳的原檔。
	if item.MediaKey != "" && !useCopyDir {
		_ = w.markFileUploaded(ctx, item.MediaKey, remote, dst)
	}

	// 本地清理：僅在確認上傳成功後（架構 §7.5；keep_local=false 時刪除）
	if !t.Config.KeepLocal {
		if item.ExtractedDir != "" && item.Status != ItemDownloaded {
			// 先刪解壓產物、成功後才刪原始壓縮包：若產物目錄刪不掉（檔案佔用、IO 錯誤）
			// 而原檔已被刪，資料就只剩雲端片段，本地無從補救。
			if err := os.RemoveAll(item.ExtractedDir); err == nil {
				// 清空 DB 引用，避免 CreateUpload / 本地檔案列表指向已刪目錄
				_, _ = w.svc.db.ExecContext(ctx,
					"UPDATE task_items SET extracted_dir = '', updated_at = ? WHERE id = ?",
					time.Now().UnixMilli(), item.ID)
				w.pruneEmptyParentDirs(filepath.Dir(item.ExtractedDir))
				if t.Config.DeleteArchiveAfterExtract && item.LocalPath != "" {
					w.removeArchiveAndSecondaryVolumes(ctx, t.ID, item, nil)
				}
			}
		}
		if item.LocalPath != "" && item.ExtractedDir == "" {
			if item.PeerType == PeerTypeExtracted {
				// 解壓展開的單檔：上傳完且 keep_local=false 時刪除實體檔並同步清理 files 表紀錄，
				// 不在「本地檔案」頁遺留不存在的幽靈紀錄；若 keep_local=true 則完整保留於 files 表。
				_ = os.Remove(item.LocalPath)
				_ = os.Remove(item.LocalPath + metadata.SidecarSuffix)
				w.pruneEmptyParentDirs(filepath.Dir(item.LocalPath))
				if item.MediaKey != "" {
					_, _ = w.svc.db.ExecContext(ctx, "DELETE FROM files WHERE media_key = ?", item.MediaKey)
				}
			} else {
				w.removeLocalIfUnshared(ctx, item.LocalPath, item.MediaKey)
			}
		}
	}

	return w.settleItem(ctx, item, ItemUpdate{Status: ItemDone})
}

// insertUpload 建立 uploads 記錄並回傳 id。
func (w *Worker) insertUpload(ctx context.Context, taskID, itemID int64, remote, dst string, bytesTotal int64) (int64, error) {
	now := time.Now().UnixMilli()
	res, err := w.svc.db.ExecContext(ctx, `INSERT INTO uploads
		(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'uploading', ?, 1, ?, ?)`,
		taskID, itemID, remote, dst, bytesTotal, now, now)
	if err != nil {
		return 0, fmt.Errorf("寫入上傳記錄失敗: %w", err)
	}
	return res.LastInsertId()
}

// updateUploadProgress 節流更新上傳進度（避免 SQLITE_BUSY）。
func (w *Worker) updateUploadProgress(ctx context.Context, uploadID int64, done, total int64, speed float64) error {
	_, err := w.svc.db.ExecContext(ctx,
		"UPDATE uploads SET bytes_done = ?, bytes_total = CASE WHEN ? > 0 THEN ? ELSE bytes_total END, speed_bps = ?, updated_at = ? WHERE id = ?",
		done, total, total, speed, time.Now().UnixMilli(), uploadID)
	return err
}

// finishUpload 結束上傳記錄（success/failed；有錯誤時自動寫入標準 TGA 錯誤碼）。
func (w *Worker) finishUpload(ctx context.Context, uploadID int64, status string, bytesDone int64, speed int64, errText string) error {
	var errCode string
	if errText != "" {
		errCode = string(errcode.ClassifyMessage(errText, "upload"))
	}
	_, err := w.svc.db.ExecContext(ctx,
		`UPDATE uploads SET
			status = ?, bytes_done = ?, speed_bps = ?,
			error = CASE WHEN ? <> '' THEN ? ELSE error END,
			error_code = CASE WHEN ? <> '' THEN ? WHEN ? = 'success' THEN '' ELSE error_code END,
			updated_at = ?
		WHERE id = ?`,
		status, bytesDone, speed, errText, errText, errCode, errCode, status, time.Now().UnixMilli(), uploadID)
	return err
}

// markFileUploaded 更新 files 表的上傳狀態與目標：以 media_key 定位，
// 並同步更新共用同一實體路徑（內容去重 alias）的其他登記列。
func (w *Worker) markFileUploaded(ctx context.Context, mediaKey, remote, dst string) error {
	if mediaKey == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	_, err := w.svc.db.ExecContext(ctx, `UPDATE files SET
		upload_status = 'uploaded', remote_name = ?, remote_path = ?, updated_at = ?
		WHERE media_key = ?
		   OR (COALESCE(local_path,'') <> '' AND local_path = (
		       SELECT local_path FROM files WHERE media_key = ? AND COALESCE(local_path,'') <> ''))`,
		remote, dst, now, mediaKey, mediaKey)
	return err
}
func (w *Worker) finalizeTask(ctx context.Context, taskID int64) error {
	if ctx.Err() != nil || w.taskStopped(ctx, taskID) {
		return nil // 絕不把已取消／暫停的任務標為 completed
	}
	_ = w.svc.RefreshCounters(ctx, taskID)
	items, err := w.svc.Items(ctx, taskID, "")
	if err != nil {
		return err
	}
	var failed, unfinished int
	for _, it := range items {
		switch it.Status {
		case ItemFailedDL, ItemFailedEX, ItemFailedUP:
			failed++
		case ItemPending, ItemDownloading, ItemExtracting, ItemUploading:
			unfinished++
		}
	}
	// 若尚有未完成項目（例如早退或外部中斷），絕不可誤標為已完成
	if unfinished > 0 {
		return nil
	}
	if failed > 0 {
		return w.transitionTask(ctx, taskID, StatusFailed,
			fmt.Sprintf("%d 個項目失敗（可 retry 僅重試失敗項）", failed))
	}
	// 任務完全結束時順手清理已變空的任務暫存／解壓子目錄（非空時 os.Remove 會安全略過）
	w.pruneEmptyParentDirs(w.partDir(taskID))
	if w.extractDir != "" {
		w.pruneEmptyParentDirs(filepath.Join(w.extractDir, fmt.Sprintf("%d", taskID)))
	}
	return w.transitionTask(ctx, taskID, StatusCompleted, "")
}

// extractItem 執行單項解壓：magic bytes 驗證 → ZipSlip/限額預檢 → 密碼候選迭代 → 記錄。
func (w *Worker) extractItem(ctx context.Context, t *Task, item Item, plan *multipartPlan) error {
	// 1. crash 殘留清理：曾解壓到一半的產物目錄一律清空重來。
	// 不能只在 DB 已有 extracted_dir 時才清：解壓成功但 FlattenDir 搬移途中崩潰時，
	// extracted_dir 尚未寫入，殘留的改名副本會與重解檔案並存而造成重複上傳。
	extractDir := item.ExtractedDir
	if extractDir == "" {
		extractDir = filepath.Join(w.extractDir, fmt.Sprintf("%d", t.ID), fmt.Sprintf("%d", item.ID))
	}
	if item.Status != ItemExtracted {
		if err := archive.ClearDir(extractDir); err != nil {
			return err
		}
	}
	// 1.5 解壓空間預檢：解壓產物可能遠大於原壓縮包，磁碟不足時應暫停（可 resume）
	// 而非讓 7z 中途失敗、收斂成 failed_ex 逼使用者手動 retry。
	if w.minFreeSpace > 0 && w.extractDir != "" {
		if free, ferr := FreeSpace(w.extractDir); ferr == nil && free < w.minFreeSpace {
			return fmt.Errorf("%w：目錄 %s 可用空間 %d 位元組，低於閾值 %d",
				ErrDiskFull, w.extractDir, free, w.minFreeSpace)
		}
	}
	if item.LocalPath == "" {
		return fmt.Errorf("項目缺少下載產物（local_path 為空），無法解壓")
	}

	// 1.5 分卷壓縮包非首卷（例如 .part2.rar / .7z.002 / .r00 / .z01 / .002）：
	// 正常情況由 runExtractPhase 跳過並在主卷解壓成功時一併結算；
	// 僅在同任務中根本沒有首卷時會進入此處，直接回報 TGA-ARC-7002（缺少第一分卷），絕不靜默標為已完成。
	checkName := itemVolumeCheckName(item)
	if archive.IsSecondaryVolume(checkName) {
		if !plan.hasGroupPrimary(item) {
			if archive.HasPrimaryVolumeOnDisk(item.LocalPath) {
				return fmt.Errorf("archive: 所選項目僅包含分卷續卷 %s，未納入第一分卷（missing volume）；請改選首卷發起解壓", checkName)
			}
			return fmt.Errorf("archive: 缺少第一分卷（missing volume），無法單獨解壓續卷 %s；請補齊首卷後再試", checkName)
		}
		return nil
	}

	// 2. Magic Bytes 驗證（架構 §7.6：副檔名僅作候選，此處為最終判定）
	format, err := archive.DetectFormat(item.LocalPath)
	if err != nil {
		return fmt.Errorf("格式識別失敗: %w", err)
	}
	if format == "" {
		// 非壓縮包：不誤解壓；曾標 archive 候選則記錄 format_mismatch 並 skip；
		// 強制解壓模式下的非 archive 媒體（如照片/影片）正常完成或交由上傳階段處理。
		// 若此項目因純數字後綴（如 .001）被視為分卷首卷，同步釋放同組續卷（.002 等）為非壓縮包，避免卡死。
		_ = w.svc.UpdateArchiveInfo(item.ID, "none", item.MediaType == string(telegram.MediaArchive))
		w.releaseNonArchiveSecondaryVolumes(ctx, t, item, plan)
		if item.MediaType != string(telegram.MediaArchive) {
			if t.Config.AutoUpload && t.Config.TargetRemote != "" {
				// 退回 downloaded（特別是在 failed_ex 重試由 extracting 進來時），避免卡死於 extracting
				if item.Status != ItemDownloaded {
					return w.settleItem(ctx, item, ItemUpdate{Status: ItemDownloaded})
				}
				return nil
			}
			return w.settleItem(ctx, item, ItemUpdate{Status: ItemDone})
		}
		return w.settleItem(ctx, item, ItemUpdate{
			Status:     ItemSkipped,
			SkipReason: "not_an_archive",
		})
	}
	_ = w.svc.UpdateArchiveInfo(item.ID, format.String(), false)

	// 3. 標記進入解壓中（crash 恢復依據）
	if item.Status != ItemExtracting {
		if err := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemExtracting}); err != nil {
			return err
		}
	}

	// 4. 密碼候選迭代：首輪無密碼 → wrong_password 時逐候選；其他錯誤終止（保守策略）
	extractor := &archive.Extractor{
		SevenZipPath:   w.effectiveSevenZipPath(ctx),
		MaxExtractSize: w.maxExtractSize,
		MaxFileCount:   w.maxFileCount,
	}
	if t.Config.MaxExtractSize > 0 {
		extractor.MaxExtractSize = t.Config.MaxExtractSize
	}
	if t.Config.MaxFileCount > 0 {
		extractor.MaxFileCount = t.Config.MaxFileCount
	}

	type pwAttempt struct {
		id   int64
		pass string
	}
	attempts := []pwAttempt{{id: 0, pass: ""}} // 首輪：無密碼
	seenPass := map[string]bool{"": true}
	// 第二輪：使用者手動輸入的密碼（優先嘗試，可與密碼庫併用）
	if strings.TrimSpace(t.Config.ManualPasswordsEnc) != "" {
		manualList, derr := DecryptManualPasswords(w.masterKey, t.Config.ManualPasswordsEnc)
		if derr != nil {
			return fmt.Errorf("解密手動解壓密碼失敗: %w", derr)
		}
		for _, p := range manualList {
			if seenPass[p] {
				continue
			}
			seenPass[p] = true
			attempts = append(attempts, pwAttempt{id: 0, pass: p})
		}
	}
	// 第三輪：密碼庫勾選候選（同時相容舊版 PasswordMode=="vault" 與新版混合模式）
	if w.pw != nil && (len(t.Config.PasswordIDs) > 0 || t.Config.PasswordMode == "vault" || t.Config.PasswordMode == "mixed") {
		cands, err := w.pw.PasswordCandidates(ctx, t.Config.PasswordIDs)
		if err != nil {
			return err
		}
		for _, c := range cands {
			if seenPass[c.Password] {
				continue
			}
			seenPass[c.Password] = true
			attempts = append(attempts, pwAttempt{id: c.ID, pass: c.Password})
		}
	}

	var lastFailure *archive.ExtractError
	for _, a := range attempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := extractor.Extract(ctx, item.LocalPath, extractDir, a.pass)
		// 取消／逾時須先於一般失敗傳遞：7zz 被 CommandContext 終止不是密碼
		// 錯誤也不是損毀，回傳 context 錯誤讓上層乾淨停止。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == nil {
			// 解壓後立即扁平化目錄結構：將壓縮包內任意層級的子資料夾檔案拉平至根目錄並清掉空資料夾與系統垃圾檔，
			// 讓圖片／影片直接上傳到使用者指定的「保存資料夾」，不再出現壓縮包嵌套子資料夾。
			if flatCount, ferr := archive.FlattenDir(extractDir); ferr != nil {
				w.log.Warn("扁平化解壓目錄失敗，沿用原始解壓結構",
					"task_id", t.ID, "item_id", item.ID, "error", ferr)
			} else if result != nil {
				result.FileCount = flatCount
			}
			w.recordExtraction(ctx, t.ID, item.ID, format.String(), result, nil, a.id)
			// 成功：密碼使用統計 + 結算同組續卷 + 項目結算
			if a.id > 0 && w.pw != nil {
				w.pw.MarkPasswordSuccess(ctx, a.id)
			}
			// 主卷解壓成功後，將同分卷組的所有續卷一次性結算為 skipped(multipart_secondary)
			w.settleSecondaryVolumes(ctx, t.ID, item, plan)
			// 若配置自動上傳：立即將解壓出的所有實體檔案展開為獨立待上傳子項目，
			// 讓任務詳情與進度條即時呈現逐檔上傳明細，並支援單檔失敗重試。
			if t.Config.AutoUpload && strings.TrimSpace(t.Config.TargetRemote) != "" {
				if expanded, eerr := w.svc.ExpandExtractedItems(ctx, item, extractDir); eerr != nil {
					w.log.Warn("展開解壓上傳子項目失敗，回退整包目錄上傳",
						"task_id", t.ID, "item_id", item.ID, "error", eerr)
				} else if expanded > 0 {
					w.log.Info("壓縮包解壓完成，已展開逐檔上傳子項目",
						"task_id", t.ID, "parent_item_id", item.ID, "expanded_files", expanded)
					return nil
				}
			}
			if t.Config.DeleteArchiveAfterExtract {
				// 上傳確認前不刪原始檔（M5 接手嚴格語意）；此處僅在無上傳配置時可刪
				if !t.Config.AutoUpload {
					w.removeArchiveAndSecondaryVolumes(ctx, t.ID, item, nil)
				}
			}
			// 純解壓（不自動上傳）或超大規模壓縮包回退路徑：將解壓出的實際檔案入庫 files 表，
			// 使「本地檔案管理」頁能直接檢視、單獨上傳或清理每一個解壓檔案。
			if regCount, rerr := w.svc.RegisterExtractedFiles(ctx, item, extractDir); rerr != nil {
				w.log.Warn("登記解壓本地檔案至 files 表失敗",
					"task_id", t.ID, "item_id", item.ID, "error", rerr)
			} else if regCount > 0 {
				w.log.Info("純解壓完成，已將解壓產物入庫本地檔案",
					"task_id", t.ID, "item_id", item.ID, "registered_files", regCount)
			}
			return w.settleItem(ctx, item, ItemUpdate{
				Status:       ItemExtracted,
				ExtractedDir: extractDir,
			})
		}
		w.recordExtraction(ctx, t.ID, item.ID, format.String(), result, err, a.id)
		var ee *archive.ExtractError
		if !errors.As(err, &ee) {
			return fmt.Errorf("解壓異常: %w", err)
		}
		lastFailure = ee
		if ee.Kind == archive.ErrKindWrongPassword {
			// 清理本輪失敗可能殘留的部分解壓檔案，避免污染下一候選密碼的輸出目錄
			_ = archive.ClearDir(extractDir)
			continue // 明確密碼錯誤：嘗試下一候選
		}
		// 無法確定原因（一般解壓錯誤）：終止迭代、人工介入（架構 §7.6）
		return fmt.Errorf("解壓失敗: %w", ee)
	}

	// 5. 全部候選耗盡且均為明確密碼錯誤 → failed_ex（非 skipped）。
	// 標為 skipped 會讓 finalizeTask 把任務當「已完成」且無法再 Retry；
	// 標為 failed_ex 可讓任務顯示失敗並由 Retry 重新執行解壓階段。
	if lastFailure != nil && lastFailure.Kind == archive.ErrKindWrongPassword {
		return w.settleItem(ctx, item, ItemUpdate{
			Status: ItemFailedEX,
			Error:  fmt.Sprintf("密碼候選已全部嘗試完畢：%v", lastFailure),
		})
	}
	return fmt.Errorf("解壓失敗: %w", lastFailure)
}

// settleSecondaryVolumes 在主卷成功解壓後，將同分卷組的所有續卷項目統一結算為 skipped(multipart_secondary)。
func (w *Worker) settleSecondaryVolumes(ctx context.Context, taskID int64, primary Item, plan *multipartPlan) {
	if plan == nil {
		return
	}
	gk, _, _ := archive.VolumeGroupKeyForFile(itemVolumeCheckName(primary))
	if gk == "" {
		return
	}
	st := plan.groups[gk]
	if st == nil {
		return
	}
	for _, member := range st.members {
		if member.ID == primary.ID {
			continue
		}
		if !archive.IsSecondaryVolume(itemVolumeCheckName(member)) {
			continue
		}
		if member.Status == ItemSkipped && member.SkipReason == SkipReasonMultipartSecondary {
			continue
		}
		if w.log != nil {
			w.log.Info("主卷已解壓完成，自動結算分卷續卷",
				"task_id", taskID, "primary_item_id", primary.ID,
				"secondary_item_id", member.ID, "file_name", itemVolumeCheckName(member))
		}
		_ = w.settleItem(ctx, member, ItemUpdate{
			Status:     ItemSkipped,
			SkipReason: SkipReasonMultipartSecondary,
		})
	}
}

// releaseNonArchiveSecondaryVolumes 當被當作分卷首卷的檔案（例如純數字 .001）經 Magic Bytes
// 證實並非壓縮包時，將同分卷組的續卷（.002 等）同步標記為 archive_format='none'，
// 讓後續上傳階段正常當普通檔案放行（或於無上傳時直接結算為 done），避免永久卡死。
func (w *Worker) releaseNonArchiveSecondaryVolumes(ctx context.Context, t *Task, primary Item, plan *multipartPlan) {
	if plan == nil || w.svc == nil {
		return
	}
	gk, _, _ := archive.VolumeGroupKeyForFile(itemVolumeCheckName(primary))
	if gk == "" {
		return
	}
	st := plan.groups[gk]
	if st == nil {
		return
	}
	hasUpload := t != nil && t.Config.AutoUpload && strings.TrimSpace(t.Config.TargetRemote) != ""
	for _, member := range st.members {
		if member.ID == primary.ID {
			continue
		}
		if !archive.IsSecondaryVolume(itemVolumeCheckName(member)) {
			continue
		}
		_ = w.svc.UpdateArchiveInfo(member.ID, "none", member.MediaType == string(telegram.MediaArchive))
		if member.MediaType != string(telegram.MediaArchive) && !hasUpload && member.Status == ItemDownloaded {
			_ = w.settleItem(ctx, member, ItemUpdate{Status: ItemDone})
		}
	}
}

// recordExtraction 寫入 extractions 表（每次嘗試一條；error 永不含密碼內容）。
func (w *Worker) recordExtraction(ctx context.Context, taskID, itemID int64, format string, result *archive.Result, err error, passwordID int64) {
	now := time.Now().UnixMilli()
	status := "success"
	var (
		extractedDir string
		fileCount    int
		totalSize    int64
		errorText    string
	)
	if result != nil {
		extractedDir = result.ExtractedDir
		fileCount = result.FileCount
		totalSize = result.TotalSize
	}
	if err != nil {
		status = "failed"
		errorText = err.Error()
		var ee *archive.ExtractError
		if errors.As(err, &ee) && ee.Kind == archive.ErrKindWrongPassword {
			status = "wrong_password"
		}
	}
	_, dbErr := w.svc.db.ExecContext(ctx, `INSERT INTO extractions
		(task_item_id, archive_format, status, password_id, extracted_dir, file_count, total_size, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		itemID, format, status, nullIfZero(passwordID), extractedDir, fileCount, totalSize, errorText, now, now)
	if dbErr != nil {
		w.log.Warn("寫入解壓記錄失敗", "task_id", taskID, "item_id", itemID, "error", dbErr)
	}
}

// settleItem 結算項目（寫入終態並統計任務聚合）。
func (w *Worker) settleItem(ctx context.Context, item Item, u ItemUpdate) error {
	if err := w.svc.UpdateItem(ctx, item.ID, u); err != nil {
		return err
	}
	return w.svc.RefreshCounters(ctx, item.TaskID)
}

// downloadItem 執行單一下載項（單帳號模式兼容入口）。
func (w *Worker) downloadItem(ctx context.Context, item Item, destName string, autoUpload, forceExtract bool, fetcher telegram.Fetcher) error {
	return w.downloadItemWithAccount(ctx, 0, item, destName, autoUpload, forceExtract, fetcher)
}

// downloadItemWithAccount 執行單一下載項（fetch → 去重 → .part 續傳 → rename → 內容去重 → 登記）。
// accountID > 0 時優先讀取該帳號專屬的 access_hash，避免多帳號共用全域 hash 導致 CHANNEL_INVALID。
func (w *Worker) downloadItemWithAccount(ctx context.Context, accountID int64, item Item, destName string, autoUpload, forceExtract bool, fetcher telegram.Fetcher) error {
	peer := telegram.PeerRef{
		Type: telegram.PeerType(item.PeerType),
		ID:   item.PeerID,
	}
	if peer.Type == telegram.PeerChannel || peer.Type == telegram.PeerUser {
		// 取得「所選賬號」的 access_hash（多賬號模式缺失時以該賬號反查
		// 頻道並回寫 account_chats，絕不混用其他賬號或全域值）
		hash, ok, err := w.chatAccessHashForAccount(ctx, accountID, peer, fetcher)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("peer %s 缺少此賬號的 access_hash（請重新同步該賬號聊天列表）", peer.Ref())
		}
		peer.AccessHash = hash
		peer.HasAccessHash = true
	}

	// 1. 磁碟空間預估（架構風險 #13：不足即暫停，等騰出空間後 resume）。
	// stream 直傳（零落盤）不寫本機磁碟，磁碟緊張正是它最有價值的場景，不應被擋下；
	// 判定條件與 tryStreamDownloadUpload 的入口閘門保持一致（此時尚未取得 task 物件，
	// 先讀出任務列）。
	streamMode := false
	if taskRow, terr := w.svc.Get(ctx, item.TaskID); terr == nil {
		streamMode = w.streamEligible(taskRow)
	}
	if w.minFreeSpace > 0 && !streamMode {
		for _, dir := range w.spaceCheckDirs(destName) {
			free, ferr := FreeSpace(dir)
			if ferr == nil && free < w.minFreeSpace {
				return fmt.Errorf("%w：目錄 %s 可用空間 %d 位元組，低於閾值 %d",
					ErrDiskFull, dir, free, w.minFreeSpace)
			}
		}
	}

	// 2. 標記進入下載中（crash 時重啟恢復邏輯依賴此狀態）
	if item.Status != ItemDownloading {
		if err := w.svc.UpdateItem(ctx, item.ID, ItemUpdate{Status: ItemDownloading}); err != nil {
			return err
		}
	}

	// 2. 重新取回原消息刷新 file_reference 並提取媒體（架構風險 #2 對策：不入庫）
	info, err := fetcher.FetchMedia(ctx, peer, item.MessageID)
	if err != nil {
		// 掃描時有媒體、現在沒有（消息被編輯/媒體被刪）
		if errors.Is(err, telegram.ErrNoMedia) {
			return w.settleItem(ctx, item, ItemUpdate{
				Status:     ItemSkipped,
				SkipReason: "media_removed",
			})
		}
		return fmt.Errorf("取回消息失敗: %w", err)
	}

	// 3. 身份級去重（防併發重複：建立任務後、下載前檔案可能已被其他任務登記）
	existingPath, err := w.findRegisteredFile(ctx, info.Key)
	if err != nil {
		return err
	}
	if existingPath != "" {
		nextStatus := ItemDone
		if forceExtract || autoUpload {
			nextStatus = ItemDownloaded
		}
		// 1) dest_name 模式：複製既有檔案到目標資料夾（用戶明確要文件在此）；
		// 2) 解壓任務中的分卷／壓縮包：即使未填 dest_name，若既有檔案不在本次任務的目標目錄，
		//    亦須複製到本次任務目錄，避免 part1 與 part2 散落在不同資料夾導致 7z 報 Missing volume。
		needSameTaskDir := forceExtract &&
			(archive.IsMultipartVolume(info.FileName) || info.Kind == telegram.MediaArchive) &&
			filepath.Clean(filepath.Dir(existingPath)) != filepath.Clean(w.finalDir(item.TaskID, destName))
		if destName != "" || needSameTaskDir {
			return w.copyRegisteredToDestWithStatus(ctx, item, existingPath, destName, nextStatus)
		}
		// 上傳任務或強制解壓任務：引用既有檔案（標 downloaded 供後續階段處理——
		// 內容已在手，避免重複下載仍能完成解壓/上傳語意）；同時遞增 ref_count 防止
		// 本任務 keep_local=false 上傳完成時誤刪其他任務保留的實體檔。
		if autoUpload || forceExtract {
			_, _ = w.svc.db.ExecContext(ctx,
				"UPDATE files SET ref_count = ref_count + 1 WHERE media_key = ?", info.Key)
			hash, _ := w.fileHashByKey(ctx, info.Key)
			return w.settleItem(ctx, item, ItemUpdate{
				Status:      ItemDownloaded,
				LocalPath:   existingPath,
				ContentHash: hash,
			})
		}
		return w.settleItem(ctx, item, ItemUpdate{
			Status:     ItemSkipped,
			SkipReason: "duplicate",
		})
	}

	// 3.5 取得任務設定：預檢 skip 衝突策略與流式直傳模式，避免白白下載已存在的目標檔
	effectiveName := info.FileName
	policy := "rename"
	taskObj, taskErr := w.svc.Get(ctx, item.TaskID)
	if taskErr == nil {
		effectiveName = w.resolveEffectiveFileName(ctx, taskObj, item, info.FileName)
		policy = w.effectiveConflictPolicy(ctx, taskObj.Config)
		if handled, serr := w.tryStreamDownloadUpload(ctx, fetcher, taskObj, item, info); handled {
			return serr
		}
		if strings.EqualFold(policy, "skip") {
			candidate := filepath.Join(w.finalDir(item.TaskID, destName), sanitizeFileName(effectiveName))
			if st, statErr := os.Stat(candidate); statErr == nil && st.Mode().IsRegular() {
				// 任務配置了解壓或自動上傳時，既有檔案須標記為 downloaded 供後續解壓／上傳接手，
				// 絕不可標成 conflict_skip 導致分卷壓縮包或檔案被直接略過不解壓。
				if forceExtract || autoUpload {
					return w.settleItem(ctx, item, ItemUpdate{
						Status:    ItemDownloaded,
						LocalPath: candidate,
					})
				}
				return w.settleItem(ctx, item, ItemUpdate{
					Status:     ItemSkipped,
					SkipReason: "conflict_skip",
					LocalPath:  candidate,
				})
			}
		}
	}

	// 4. .part 續傳：只信任與 .part 同目錄的連續前綴檢查點。gotd 多執行緒
	//    寫入可能亂序使檔案大小超前於實際連續前綴；無檢查點（例如舊版殘留）
	//    時必須從頭下載，絕不可沿用 DB part_offset 或 st.Size()。
	partPath := filepath.Join(w.partDir(item.TaskID), fmt.Sprintf("%d.part", item.ID))
	partOffset := int64(0)
	if st, statErr := os.Stat(partPath); statErr == nil && st.Mode().IsRegular() {
		if saved, ok := telegram.LoadPartCheckpoint(partPath); ok && saved <= st.Size() {
			partOffset = saved
		}
	}

	// 5. 下載（支援 Helper Bot 中轉多路加速 + gotd 斷點續傳 + 進度節流落庫）
	progFn := func(done, total int64) {
		_ = w.svc.UpdateItem(ctx, item.ID, ItemUpdate{
			Status:        ItemDownloading,
			PartOffset:    done,
			HasPartOffset: true,
		})
	}
	if rf, ok := fetcher.(relayFetcher); ok && w.relayProvider != nil {
		relayOpt := w.relayProvider(ctx)
		err = rf.DownloadMediaWithRelay(ctx, peer, item.MessageID, info, partPath, partOffset, w.threads, relayOpt, progFn)
	} else {
		err = fetcher.DownloadMedia(ctx, info, partPath, partOffset, w.threads, progFn)
	}
	if err != nil {
		return fmt.Errorf("下載失敗: %w", err)
	}

	// 6. 下載完成：套用自訂檔名模板並依衝突策略（rename / overwrite / skip）落地
	finalPath, skippedConflict, err := w.finalizeAndRenameWithPolicy(partPath, item.TaskID, destName, effectiveName, policy)
	if err != nil {
		return err
	}
	if skippedConflict {
		if forceExtract || autoUpload {
			return w.settleItem(ctx, item, ItemUpdate{
				Status:    ItemDownloaded,
				LocalPath: finalPath,
			})
		}
		return w.settleItem(ctx, item, ItemUpdate{
			Status:     ItemSkipped,
			SkipReason: "conflict_skip",
			LocalPath:  finalPath,
		})
	}

	// 7. SHA-256 內容去重（架構 §5.3 第二階段）
	hash, err := sha256File(finalPath)
	if err != nil {
		return fmt.Errorf("計算 SHA-256 失敗: %w", err)
	}
	dupPath, err := w.findContentDup(ctx, hash, info.Key)
	if err != nil {
		return err
	}
	if dupPath != "" {
		nextStatus := ItemDone
		if forceExtract || autoUpload {
			nextStatus = ItemDownloaded
		}
		needSameTaskDir := forceExtract &&
			(archive.IsMultipartVolume(info.FileName) || info.Kind == telegram.MediaArchive) &&
			filepath.Clean(filepath.Dir(dupPath)) != filepath.Clean(filepath.Dir(finalPath))
		if destName != "" || needSameTaskDir {
			// dest_name 模式或解壓任務分卷跨目錄去重：保留新下載檔於本次任務目錄，
			// 確保全部分卷在同一資料夾內，並為此 media_key 建立獨立登記。
			if err := w.registerFile(ctx, info, finalPath, hash); err != nil {
				return err
			}
			return w.settleItem(ctx, item, ItemUpdate{
				Status:      nextStatus,
				LocalPath:   finalPath,
				ContentHash: hash,
			})
		}
		// 無 dest_name：刪新檔、沿用既有實體檔；仍登記此 media_key 的
		// alias 列指向共用檔案，上傳標記與後續身份去重才能追蹤。
		if err := os.Remove(finalPath); err != nil {
			return fmt.Errorf("移除重複檔案失敗: %w", err)
		}
		if err := w.registerFile(ctx, info, dupPath, hash); err != nil {
			return err
		}
		if autoUpload || forceExtract {
			return w.settleItem(ctx, item, ItemUpdate{
				Status:      ItemDownloaded,
				LocalPath:   dupPath,
				ContentHash: hash,
			})
		}
		return w.settleItem(ctx, item, ItemUpdate{
			Status:      ItemSkipped,
			SkipReason:  "duplicate_content",
			ContentHash: hash,
		})
	}

	// 8. 登記 files 表（身份鍵唯一；衝突視為併發重複）
	if err := w.registerFile(ctx, info, finalPath, hash); err != nil {
		return err
	}
	if taskObj, gerr := w.svc.Get(ctx, item.TaskID); gerr == nil {
		w.maybeWriteMetadataSidecar(ctx, taskObj, item, finalPath, filepath.Base(finalPath), info.Size, hash)
	}

	// 9. 項目結算：有後續階段（解壓/上傳）→ downloaded；否則 done
	nextStatus := ItemDone
	if info.Kind == telegram.MediaArchive || forceExtract {
		nextStatus = ItemDownloaded // archive 候選或強制解壓：等待解壓階段
	} else if t := w.taskHasUpload(ctx, item.TaskID); t {
		nextStatus = ItemDownloaded // 上傳階段（M5）接手
	}
	return w.settleItem(ctx, item, ItemUpdate{
		Status:      nextStatus,
		LocalPath:   finalPath,
		ContentHash: hash,
	})
}

// taskHasUpload 查詢任務是否配置了後續上傳（M5 使用）。
func (w *Worker) taskHasUpload(ctx context.Context, taskID int64) bool {
	t, err := w.svc.Get(ctx, taskID)
	if err != nil {
		return false
	}
	return t.Config.AutoUpload && t.Config.TargetRemote != ""
}

// spaceCheckDirs 回傳本次下載需檢查可用空間的目錄列表（下載暫存區與最終落盤目錄）。
func (w *Worker) spaceCheckDirs(destName string) []string {
	dirs := []string{}
	if w.downloadsDir != "" {
		dirs = append(dirs, w.downloadsDir)
	}
	if destName != "" && w.filesDir != "" && w.filesDir != w.downloadsDir {
		dirs = append(dirs, w.filesDir)
	}
	return dirs
}

// channelAccessHashResolver 為按帳號反查頻道 access_hash 的能力（*telegram.Manager
// 實作；測試 stub 可選擇實作）。access_hash 綁定個別帳號授權，不可跨賬號沿用。
type channelAccessHashResolver interface {
	ResolveChannelAccessHash(ctx context.Context, channelID int64) (int64, error)
}

// chatAccessHashForAccount 取得「該下載賬號」的 access_hash：
//   - accountID > 0：優先讀 account_chats；缺失時若 fetcher 具備解析能力，
//     以該賬號反查頻道 hash 並寫回 account_chats。絕不回退其他帳號/全域值
//     （會導致 CHANNEL_INVALID）；無法解析時回傳明確錯誤。
//   - accountID == 0：舊單賬號模式，讀全域 chats 表。
func (w *Worker) chatAccessHashForAccount(ctx context.Context, accountID int64, peer telegram.PeerRef, fetcher telegram.Fetcher) (int64, bool, error) {
	if accountID > 0 {
		var hash sql.NullInt64
		err := w.svc.db.QueryRowContext(ctx,
			"SELECT access_hash FROM account_chats WHERE account_id = ? AND peer_type = ? AND peer_id = ?",
			accountID, string(peer.Type), peer.ID).Scan(&hash)
		if err == nil && hash.Valid && hash.Int64 != 0 {
			return hash.Int64, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		if peer.Type == telegram.PeerChannel {
			if resolver, ok := fetcher.(channelAccessHashResolver); ok {
				hash, rerr := resolver.ResolveChannelAccessHash(ctx, peer.ID)
				if rerr != nil {
					return 0, false, fmt.Errorf("無法以賬號 #%d 解析頻道 %s 的 access_hash: %w",
						accountID, peer.Ref(), rerr)
				}
				now := time.Now().UnixMilli()
				if _, serr := w.svc.db.ExecContext(ctx, `INSERT INTO account_chats
					(account_id, peer_type, peer_id, access_hash, updated_at)
					VALUES (?, ?, ?, ?, ?)
					ON CONFLICT(account_id, peer_type, peer_id) DO UPDATE SET
						access_hash = excluded.access_hash,
						updated_at = excluded.updated_at`,
					accountID, string(peer.Type), peer.ID, hash, now); serr != nil {
					w.log.Warn("寫入賬號 access_hash 失敗", "account_id", accountID, "peer", peer.Ref(), "error", serr)
				}
				return hash, true, nil
			}
		}
		return 0, false, fmt.Errorf("peer %s 缺少賬號 #%d 的 access_hash（請先同步該賬號聊天列表）",
			peer.Ref(), accountID)
	}
	return w.chatAccessHash(ctx, peer)
}

// chatAccessHash 從 chats 表讀取 access_hash；NULL 回傳 ok=false。
func (w *Worker) chatAccessHash(ctx context.Context, peer telegram.PeerRef) (int64, bool, error) {
	var hash sql.NullInt64
	err := w.svc.db.QueryRowContext(ctx,
		"SELECT access_hash FROM chats WHERE peer_type = ? AND peer_id = ?",
		string(peer.Type), peer.ID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("peer %s 不在聊天列表中（請先執行 chats sync）", peer.Ref())
	}
	if err != nil {
		return 0, false, err
	}
	return hash.Int64, hash.Valid, nil
}

// findRegisteredFile 查詢 media_key 已登記且本地檔案有效的紀錄。
func (w *Worker) findRegisteredFile(ctx context.Context, mediaKey string) (string, error) {
	var localPath sql.NullString
	err := w.svc.db.QueryRowContext(ctx,
		"SELECT local_path FROM files WHERE media_key = ?", mediaKey).Scan(&localPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if localPath.Valid && localPath.String != "" {
		if _, err := os.Stat(localPath.String); err == nil {
			return localPath.String, nil
		}
	}
	return "", nil
}

// findContentDup 以 SHA-256 查內容級重複（排除自身 media_key 的既有紀錄）。
// 逐列檢查直到找到本地檔案仍然存在的紀錄，避免任意取到已清理的幽靈列。
func (w *Worker) findContentDup(ctx context.Context, hash, selfKey string) (string, error) {
	rows, err := w.svc.db.QueryContext(ctx,
		"SELECT local_path FROM files WHERE content_hash = ? AND media_key <> ? AND COALESCE(local_path,'') <> '' ORDER BY id",
		hash, selfKey)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var localPath sql.NullString
		if err := rows.Scan(&localPath); err != nil {
			return "", err
		}
		if localPath.Valid && localPath.String != "" {
			if st, statErr := os.Stat(localPath.String); statErr == nil && st.Mode().IsRegular() {
				return localPath.String, nil
			}
		}
	}
	return "", rows.Err()
}

// registerFile 以 media_key 為身份鍵登記檔案；同鍵重複（併發）僅累加引用。
func (w *Worker) registerFile(ctx context.Context, info telegram.MediaInfo, path, hash string) error {
	now := time.Now().UnixMilli()
	_, err := w.svc.db.ExecContext(ctx, `INSERT INTO files
		(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, ref_count, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'none', 1, ?, ?)
		ON CONFLICT(media_key) DO UPDATE SET
			content_hash = excluded.content_hash,
			local_path   = excluded.local_path,
			ref_count    = ref_count + 1,
			updated_at   = excluded.updated_at`,
		info.Key, hash, info.FileName, info.Size, info.MimeType, path, now, now)
	return err
}

// partDir 回傳任務的 .part 暫存目錄（<data_dir>/tmp/<task_id>）。
func (w *Worker) partDir(taskID int64) string {
	return filepath.Join(w.tempDir, fmt.Sprintf("%d", taskID))
}

// finalizeAndRename 在鎖內完成「選空檔名 → rename」，杜絕並行任務在
// stat 與 rename 之間選到同一檔名而互相覆蓋（Windows 還會直接報錯）。
// 當 tmp 與 files_dir 位於不同磁碟／掛載點導致 rename 報跨裝置錯誤時，
// 自動回退為同目錄暫存檔複製 + 原子替換，避免 EXDEV 中斷任務。
func (w *Worker) finalizeAndRename(partPath string, taskID int64, destName, fileName string) (string, error) {
	finalPath, _, err := w.finalizeAndRenameWithPolicy(partPath, taskID, destName, fileName, "rename")
	return finalPath, err
}

// finalizeAndRenameWithPolicy 依衝突策略（rename | overwrite | skip）發布暫存檔至目標目錄。
// 若策略為 skip 且目標已存在，會刪除暫存檔並回傳 (既有路徑, true, nil)。
func (w *Worker) finalizeAndRenameWithPolicy(partPath string, taskID int64, destName, fileName, policy string) (string, bool, error) {
	w.finalPathMu.Lock()
	defer w.finalPathMu.Unlock()

	dir := w.finalDir(taskID, destName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", false, fmt.Errorf("建立下載目錄失敗: %w", err)
	}
	base := sanitizeFileName(fileName)
	candidate := filepath.Join(dir, base)

	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "skip":
		if _, err := os.Stat(candidate); err == nil {
			_ = os.Remove(partPath)
			w.pruneEmptyParentDirs(filepath.Dir(partPath))
			return candidate, true, nil
		}
	case "overwrite":
		// Windows 上 os.Rename 目標已存在會失敗，因此先移除舊檔再搬移
		_ = os.Remove(candidate)
	default:
		// rename：一般檔案沿用 _1 / _2 序號避開衝突；
		// 但明確分卷壓縮包（如 .part2.rar / .7z.002）若被改成 .part2_1.rar 會直接破壞 7z 分卷關聯，
		// 因此改採原地覆蓋保留原始分卷檔名。
		if archive.IsMultipartVolume(base) {
			if _, statErr := os.Stat(candidate); statErr == nil {
				w.log.Info("分卷壓縮包重名衝突，保留原分卷檔名覆蓋落盤以維持分卷關聯",
					"task_id", taskID, "file_name", base, "path", candidate)
				_ = os.Remove(candidate)
			}
		} else {
			var err error
			candidate, err = w.finalizePath(taskID, destName, fileName)
			if err != nil {
				return "", false, err
			}
		}
	}

	if err := os.Rename(partPath, candidate); err != nil {
		if merr := moveFileCrossDevice(partPath, candidate); merr != nil {
			return "", false, fmt.Errorf("發布檔案失敗: %w（跨裝置搬移回退亦失敗: %v）", err, merr)
		}
	}
	w.pruneEmptyParentDirs(filepath.Dir(partPath))
	return candidate, false, nil
}

// moveFileCrossDevice 以「複製到目標同目錄暫存檔 → Sync → 原子 rename → 移除來源」
// 實作跨檔案系統搬移，確保失敗時不會在目標路徑留下半成品。
func moveFileCrossDevice(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".tg-move-*")
	if err != nil {
		_ = src.Close()
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		_ = src.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = src.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = src.Close()
		return err
	}
	if err := src.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanupTmp = false
	_ = os.Remove(srcPath)
	return nil
}

// finalizePath 生成最終檔案路徑。
// 任務 config.dest_name 非空：<files_dir>/<dest_name>/<sanitized>（用戶命名
// 資料夾，清洗後拒絕路徑穿越）；空：<downloads>/<task_id>/<sanitized>（舊行為）。
// 同名衝突以 _1/_2 序號避開（絕不覆蓋既有檔案）。
func (w *Worker) finalizePath(taskID int64, destName, fileName string) (string, error) {
	dir := w.finalDir(taskID, destName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("建立下載目錄失敗: %w", err)
	}
	base := sanitizeFileName(fileName)
	candidate := filepath.Join(dir, base)
	for i := 1; ; i++ {
		if _, err := os.Stat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		}
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		candidate = filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, i, ext))
	}
}

// finalDir 依 dest_name 決定產物資料夾；名稱經清洗（防路徑穿越）。
func (w *Worker) finalDir(taskID int64, destName string) string {
	name := sanitizeFileName(strings.TrimSpace(destName))
	if name == "" || name == "unnamed" {
		return filepath.Join(w.downloadsDir, fmt.Sprintf("%d", taskID))
	}
	return filepath.Join(w.filesDir, name)
}

// sanitizeFileName 清理檔名：剝離路徑分隔符、控制字元與 Windows 保留字元；
// 清理後僅剩符號（無任何文字內容）時回退 unnamed。
func sanitizeFileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\' || r == ':':
			b.WriteRune('_')
		case r < 0x20 || r == 0x7f:
			// 控制字元直接移除
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if strings.Trim(out, "_") == "" {
		out = "unnamed"
	}
	return out
}

// sha256File 計算檔案 SHA-256 hex。
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// nullIfZero 將 0 轉為 SQL NULL（password_id 未使用密碼時存 NULL）。
func nullIfZero(v int64) sql.NullInt64 {
	return sql.NullInt64{Int64: v, Valid: v > 0}
}

// copyRegisteredToDest 複製既有（已去重命中）檔案到 dest_name 資料夾，
// 並結算 item 為 done（不重新下載——復用已驗證內容）。
func (w *Worker) copyRegisteredToDest(ctx context.Context, item Item, existingPath, destName string) error {
	return w.copyRegisteredToDestWithStatus(ctx, item, existingPath, destName, ItemDone)
}

func (w *Worker) copyRegisteredToDestWithStatus(ctx context.Context, item Item, existingPath, destName string, nextStatus ItemStatus) error {
	finalDir := w.finalDir(item.TaskID, destName)
	base := w.copyFileName(ctx, item, existingPath)
	if err := os.MkdirAll(finalDir, 0o750); err != nil {
		return err
	}
	// 與 finalizeAndRename 共用鎖：避免並行任務在 stat 與 copy 之間
	// 選到同一目標檔名而互相覆蓋。DB 查詢放在鎖外，縮小臨界區。
	target, copyErr := func() (string, error) {
		w.finalPathMu.Lock()
		defer w.finalPathMu.Unlock()
		target := filepath.Join(finalDir, base)
		if archive.IsMultipartVolume(base) {
			// 分卷壓縮包維持原始檔名，不追加 _1 序號以免破壞 7z 分卷關聯。
			// 覆蓋既有同名分卷時必須原子替換：先複製到同目錄暫存檔再 rename，
			// 中途失敗（磁碟滿、來源被清）舊分卷仍在，不會兩頭落空。
			return target, replaceFileAtomically(existingPath, target)
		}
		// 同名衝突：_n 序號（絕不覆蓋）
		for i := 1; ; i++ {
			if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
				break
			}
			ext := filepath.Ext(base)
			stem := strings.TrimSuffix(base, ext)
			target = filepath.Join(finalDir, fmt.Sprintf("%s_%d%s", stem, i, ext))
		}
		return target, copyFile(existingPath, target)
	}()
	if copyErr != nil {
		return fmt.Errorf("複製檔案到目標資料夾失敗: %w", copyErr)
	}
	// 內容 hash 來自既有登記（findRegisteredFile 場景無 hash——從 files 表取）
	hash, _ := w.fileHashByKey(ctx, item.MediaKey)
	// 副本必須建立自己的 files 登記：只 settleItem 會讓目標資料夾的實體檔
	// 成為 files 表看不見的孤兒（本地檔案頁看不到、清理永不觸及）。
	if err := w.registerAliasFile(ctx, target, item.MediaKey, hash); err != nil {
		return err
	}
	if taskObj, gerr := w.svc.Get(ctx, item.TaskID); gerr == nil {
		var sz int64
		if st, serr := os.Stat(target); serr == nil {
			sz = st.Size()
		}
		w.maybeWriteMetadataSidecar(ctx, taskObj, item, target, filepath.Base(target), sz, hash)
	}
	return w.settleItem(ctx, item, ItemUpdate{
		Status:      nextStatus,
		LocalPath:   target,
		ContentHash: hash,
	})
}

// registerAliasFile 為「複製到目標資料夾的副本」建立獨立的 files 登記列。
// media_key 必須唯一，因此附加目標路徑雜湊作為後綴，避免與來源列衝突；
// 同鍵重複（重試）則僅更新路徑與大小，不重複累加引用。
func (w *Worker) registerAliasFile(ctx context.Context, path, srcKey, hash string) error {
	if path == "" || srcKey == "" || w.svc == nil || w.svc.db == nil {
		return nil
	}
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	key := srcKey + "@" + hex.EncodeToString(sum[:6])
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("登記目標副本失敗: %w", err)
	}
	now := time.Now().UnixMilli()
	_, err = w.svc.db.ExecContext(ctx, `INSERT INTO files
		(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, ref_count, created_at, updated_at)
		VALUES (?, ?, ?, ?, '', ?, 'none', 1, ?, ?)
		ON CONFLICT(media_key) DO UPDATE SET
			content_hash = CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE files.content_hash END,
			file_name = excluded.file_name,
			file_size = excluded.file_size,
			local_path = excluded.local_path,
			updated_at = excluded.updated_at`,
		key, hash, filepath.Base(path), st.Size(), path, now, now)
	if err != nil {
		return fmt.Errorf("登記目標副本失敗: %w", err)
	}
	return nil
}

// removeLocalIfUnshared 在安全前提下刪除本地檔案：
// 以 mediaKey（可選）定位呼叫方對應的 files 列；該列 ref_count > 1 時僅
// 遞減；否則清空該列 local_path，並在所有共用同一路徑的列都不再引用後
// 才刪除實體檔案，避免內容去重 alias 共用同一路徑時誤刪或留下幽靈路徑。
func (w *Worker) removeLocalIfUnshared(ctx context.Context, localPath string, mediaKeys ...string) {
	if localPath == "" {
		return
	}
	if w.svc == nil || w.svc.db == nil {
		_ = os.Remove(localPath)
		_ = os.Remove(localPath + metadata.SidecarSuffix)
		w.pruneEmptyParentDirs(filepath.Dir(localPath))
		return
	}
	var preferredKey string
	if len(mediaKeys) > 0 {
		preferredKey = mediaKeys[0]
	}
	type fileRef struct {
		id   int64
		key  string
		refs int64
	}
	rows, err := w.svc.db.QueryContext(ctx,
		"SELECT id, media_key, ref_count FROM files WHERE local_path = ? ORDER BY id", localPath)
	if err != nil {
		_ = os.Remove(localPath)
		return
	}
	var refs []fileRef
	for rows.Next() {
		var r fileRef
		if scanErr := rows.Scan(&r.id, &r.key, &r.refs); scanErr == nil {
			refs = append(refs, r)
		}
	}
	_ = rows.Close()
	if len(refs) == 0 {
		_ = os.Remove(localPath)
		_ = os.Remove(localPath + metadata.SidecarSuffix)
		w.pruneEmptyParentDirs(filepath.Dir(localPath))
		return
	}
	target := refs[0]
	if preferredKey != "" {
		for _, r := range refs {
			if r.key == preferredKey {
				target = r
				break
			}
		}
	}
	now := time.Now().UnixMilli()
	if target.refs > 1 {
		_, _ = w.svc.db.ExecContext(ctx,
			"UPDATE files SET ref_count = ref_count - 1, updated_at = ? WHERE id = ?",
			now, target.id)
		return
	}
	// 移除本列對該路徑的引用
	_, _ = w.svc.db.ExecContext(ctx,
		"UPDATE files SET local_path = '', updated_at = ? WHERE id = ?", now, target.id)
	var remaining int
	if err := w.svc.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM files WHERE local_path = ? AND id <> ?", localPath, target.id).Scan(&remaining); err != nil {
		return
	}
	if remaining == 0 {
		_ = os.Remove(localPath)
		_ = os.Remove(localPath + metadata.SidecarSuffix)
		w.pruneEmptyParentDirs(filepath.Dir(localPath))
	}
}

// pruneEmptyParentDirs 由指定目錄起向上逐層移除空子目錄，直到觸及受管根目錄前停止
// （絕不刪除 filesDir / downloadsDir / extractDir / tempDir 根目錄本身，非空目錄安全保留）。
func (w *Worker) pruneEmptyParentDirs(startDir string) {
	if strings.TrimSpace(startDir) == "" {
		return
	}
	roots := make([]string, 0, 4)
	for _, r := range []string{w.filesDir, w.downloadsDir, w.extractDir, w.tempDir} {
		if strings.TrimSpace(r) == "" {
			continue
		}
		if abs, err := filepath.Abs(r); err == nil {
			roots = append(roots, filepath.Clean(abs))
		}
	}
	if len(roots) == 0 {
		return
	}
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return
	}
	dir = filepath.Clean(dir)
	for {
		if dir == "" || dir == "." || dir == string(os.PathSeparator) {
			return
		}
		insideRoot := false
		for _, root := range roots {
			if dir == root {
				return
			}
			rel, rerr := filepath.Rel(root, dir)
			if rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				insideRoot = true
				break
			}
		}
		if !insideRoot {
			return
		}
		if err := os.Remove(dir); err != nil {
			// 目錄非空或權限限制即停止向上移除
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

// removeArchiveAndSecondaryVolumes 刪除主壓縮包並同步清理同分卷組的所有續卷（part2/part3、.7z.002、.r00、.z01 等），
// 同時涵蓋同任務中的續卷項目與磁碟同目錄的同組續卷檔案，防止分卷壓縮包在解壓上傳後於磁碟永久殘留。
func (w *Worker) removeArchiveAndSecondaryVolumes(ctx context.Context, taskID int64, primary Item, taskItems []Item) {
	cleaned := make(map[string]bool)
	markAndRemove := func(p string, mediaKeys ...string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		norm := strings.ToLower(filepath.Clean(p))
		if cleaned[norm] {
			return
		}
		cleaned[norm] = true
		w.removeLocalIfUnshared(ctx, p, mediaKeys...)
	}

	markAndRemove(primary.LocalPath, primary.MediaKey)

	gk, _, _ := archive.VolumeGroupKeyForFile(itemVolumeCheckName(primary))
	if gk == "" && primary.LocalPath != "" {
		gk, _, _ = archive.VolumeGroupKeyForFile(filepath.Base(primary.LocalPath))
	}
	if gk == "" {
		return
	}

	// 1. 優先清理同任務內已登記的同組續卷項目（帶 media_key 以精準維護 files 表引用計數）
	if len(taskItems) == 0 && w.svc != nil && taskID > 0 {
		if loaded, err := w.svc.Items(ctx, taskID, ""); err == nil {
			taskItems = loaded
		}
	}
	for _, it := range taskItems {
		if it.ID == primary.ID || it.LocalPath == "" {
			continue
		}
		ik, _, isSecondary := archive.VolumeGroupKeyForFile(itemVolumeCheckName(it))
		if !isSecondary && it.LocalPath != "" {
			ik, _, isSecondary = archive.VolumeGroupKeyForFile(filepath.Base(it.LocalPath))
		}
		if isSecondary && ik == gk {
			markAndRemove(it.LocalPath, it.MediaKey)
		}
	}

	// 2. 再補掃主卷所在磁碟目錄中的同組續卷（涵蓋本地檔案管理頁僅勾選首卷解壓的情境）
	for _, sibling := range archive.SiblingVolumePaths(primary.LocalPath) {
		markAndRemove(sibling)
	}
}

// copyFileName 決定去重複製後的檔名，優先順序：
// files 表登記名（首次下載時的正確命名）> 任務項目名 > 既有檔案名 > unnamed。
// 過去僅用 item.FileName，該欄為空時會退化為序號名或無副檔名的 "unnamed"。
func (w *Worker) copyFileName(ctx context.Context, item Item, existingPath string) string {
	var name string
	if w.svc != nil && w.svc.db != nil && item.MediaKey != "" {
		var registered sql.NullString
		if err := w.svc.db.QueryRowContext(ctx,
			"SELECT file_name FROM files WHERE media_key = ?", item.MediaKey).Scan(&registered); err == nil {
			name = registered.String
		}
	}
	if name == "" {
		name = item.FileName
	}
	if name == "" {
		name = filepath.Base(existingPath)
	}
	return sanitizeFileName(name)
}

// fileHashByKey 查既有登記的 content hash。
func (w *Worker) fileHashByKey(ctx context.Context, key string) (string, error) {
	var h sql.NullString
	err := w.svc.db.QueryRowContext(ctx,
		"SELECT content_hash FROM files WHERE media_key = ?", key).Scan(&h)
	return h.String, err
}

// copyFile 複製檔案（保留內容；權限 0600）。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// replaceFileAtomically 以原子替換方式把 src 複製到 dst：先寫同目錄暫存檔，
// fsync 後 rename 覆蓋。失敗時清除暫存檔並保留 dst 原內容。
func replaceFileAtomically(src, dst string) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath) // rename 成功後此檔已不存在，Remove 為 no-op
	}()
	in, err := os.Open(src)
	if err != nil {
		tmp.Close()
		return err
	}
	defer in.Close()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

// streamEligible 回報此任務是否會走零落盤的 stream 直傳：
// 與 tryStreamDownloadUpload 的入口條件一致（同一組設定開關）。
func (w *Worker) streamEligible(t *Task) bool {
	if t == nil || !t.Config.Stream || t.Config.KeepLocal || t.Config.Extract || !t.Config.AutoUpload {
		return false
	}
	return strings.TrimSpace(t.Config.TargetRemote) != ""
}
