package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
)

// ErrCleanupConfirmRequired 表示刪除本地檔案前必須由使用者明確確認。
var ErrCleanupConfirmRequired = errors.New("刪除本地檔案需要明確確認（confirm=true）")

// ErrUnuploadedConfirmRequired 表示刪除未上傳本地檔案需要額外的二次確認，
// 不可只憑一般清理的 confirm=true 就直接刪除。
var ErrUnuploadedConfirmRequired = errors.New("刪除未上傳本地檔案需要額外確認（confirm_unuploaded=true）")

// LocalFileService 提供本地產物列表與「確認上傳完成後」的手動清理。
//
// 安全契約（重要）：
//   - 只有 upload_status='uploaded' 的檔案可被刪除，未上傳 / 上傳中一律保留；
//   - 路徑必須落在允許的資料根目錄內，且是普通檔案（拒絕符號連結、目錄）；
//   - 未帶確認參數時一律拒絕；dry-run 只預覽不動檔案；
//   - 程式絕不自動清理，唯一觸發點是使用者在 Web / CLI 的主動操作。
type LocalFileService struct {
	db       *database.DB
	log      *slog.Logger
	roots    []string
	filesDir string // roots[0]：使用者檔案根目錄，用於推導資料夾名
}

// NewLocalFileService 建立服務；roots 為允許刪除的資料根目錄，
// 第一個必須是 files_dir（其餘為 downloads / extract）。
func NewLocalFileService(db *database.DB, log *slog.Logger, roots ...string) *LocalFileService {
	cleaned := make([]string, 0, len(roots))
	for _, r := range roots {
		if strings.TrimSpace(r) == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		cleaned = append(cleaned, filepath.Clean(abs))
	}
	svc := &LocalFileService{db: db, log: log, roots: cleaned}
	if len(cleaned) > 0 {
		svc.filesDir = cleaned[0]
	}
	return svc
}

// LocalFile 為單一本地產物（媒體檔或解壓目錄）的視圖。
type LocalFile struct {
	ID int64 `json:"id"`
	// Kind 為產物類型："file"（媒體檔）或 "dir"（解壓產物目錄）。
	// 解壓目錄以負 ID（-task_item_id）避免與 files 表主鍵衝突。
	Kind      string `json:"kind,omitempty"`
	MediaKey  string `json:"media_key"`
	FileName  string `json:"file_name"`
	LocalPath string `json:"local_path"`
	// EffectivePath 為實際存在的檔案路徑。dest_name 任務會把去重命中的檔案
	// 複製到 <files_dir>/<名稱>/，但 files.local_path 仍指向首次登記位置；
	// 此時改用 task_items.local_path，否則清理列表會誤判「檔案不存在」。
	EffectivePath string `json:"effective_path"`
	Folder        string `json:"folder"`
	FileSize      int64  `json:"file_size"`
	UploadStatus  string `json:"upload_status"`
	RemoteName    string `json:"remote_name"`
	RemotePath    string `json:"remote_path"`
	Exists        bool   `json:"exists"`
	// Unuploaded 表示此產物存在、安全、未被進行中任務使用且尚未上傳，
	// 只有帶 include_unuploaded+confirm_unuploaded 的明確清理請求才可刪除。
	Unuploaded bool   `json:"unuploaded,omitempty"`
	Deletable  bool   `json:"deletable"`
	Reason     string `json:"reason,omitempty"`
}

// LocalFolderSummary 為單一本地資料夾的彙總統計（供「本地檔案」資料夾視圖展示）。
type LocalFolderSummary struct {
	Name            string `json:"name"`
	TotalCount      int    `json:"total_count"`
	TotalBytes      int64  `json:"total_bytes"`
	ExistingCount   int    `json:"existing_count"`
	ExistingBytes   int64  `json:"existing_bytes"`
	UploadedCount   int    `json:"uploaded_count"`
	UploadedBytes   int64  `json:"uploaded_bytes"`
	UnuploadedCount int    `json:"unuploaded_count"`
	UnuploadedBytes int64  `json:"unuploaded_bytes"`
	DeletableCount  int    `json:"deletable_count"`
	DeletableBytes  int64  `json:"deletable_bytes"`
	UploadingCount  int    `json:"uploading_count"`
	UploadStatus    string `json:"upload_status"` // uploaded | partial | uploading | none
}

// LocalFileList 為列表結果與可清理統計。
type LocalFileList struct {
	Items           []LocalFile          `json:"items"`
	Folders         []string             `json:"folders"`
	FolderSummaries []LocalFolderSummary `json:"folder_summaries"`
	TotalCount      int                  `json:"total_count"`
	TotalBytes      int64                `json:"total_bytes"`
	DeletableCount  int                  `json:"deletable_count"`
	DeletableBytes  int64                `json:"deletable_bytes"`
	UnuploadedCount int                  `json:"unuploaded_count"`
	UnuploadedBytes int64                `json:"unuploaded_bytes"`
}

// List 列出 files 表登記的本地檔案與 task_items.extracted_dir 的解壓
// 產物目錄（含存在性與可否清理）。呼叫前會自動執行 SyncDiskFiles，
// 將磁碟上尚未入庫的解壓檔、失敗殘檔與 .part 暫存檔自動補登至 files 表。
// folder 非空時只回傳該資料夾（相對於 files_dir 的第一層目錄名）。
func (s *LocalFileService) List(ctx context.Context, folder string) (*LocalFileList, error) {
	inUsePaths, activeTaskIDs, err := s.activeTaskUsage(ctx)
	if err != nil {
		return nil, err
	}
	// 先將磁碟上已落盤卻未入庫的檔案（含解壓殘留、任務失敗半成品、.part 暫存檔）補登進 files 表，
	// 讓使用者能在「本地檔案」頁完整看見並手動刪除，不再產生無法清理的幽靈磁碟佔用。
	if syncErr := s.syncDiskFiles(ctx, activeTaskIDs); syncErr != nil && s.log != nil {
		s.log.Warn("同步磁碟未入庫檔案失敗（不影響已入庫項目顯示）", "error", syncErr)
	}
	out := &LocalFileList{
		Items:           []LocalFile{},
		Folders:         []string{},
		FolderSummaries: []LocalFolderSummary{},
	}
	folderSet := map[string]bool{}
	folderStats := map[string]*LocalFolderSummary{}
	registeredDirs := map[string]bool{}
	taskFolderCache := map[int64]string{}

	// lookupTaskFolderByID 依任務 ID 推導歸屬資料夾名（dest_name > remote_folder > 預設名稱）。
	lookupTaskFolderByID := func(taskID int64, fallback string) string {
		if taskID <= 0 {
			return fallback
		}
		if cached, ok := taskFolderCache[taskID]; ok {
			return cached
		}
		var cfgRaw string
		folderName := fallback
		if qerr := s.db.QueryRowContext(ctx, "SELECT COALESCE(config,'{}') FROM tasks WHERE id = ?", taskID).Scan(&cfgRaw); qerr == nil {
			var cfg struct {
				DestName     string `json:"dest_name"`
				RemoteFolder string `json:"remote_folder"`
			}
			if json.Unmarshal([]byte(cfgRaw), &cfg) == nil {
				if v := strings.TrimSpace(cfg.DestName); v != "" {
					folderName = v
				} else if v := strings.TrimSpace(cfg.RemoteFolder); v != "" {
					folderName = v
				}
			}
		}
		taskFolderCache[taskID] = folderName
		return folderName
	}

	// lookupTaskFolder 為解壓入庫檔案（media_key = extracted:<taskID>:<parentID>:<seq>）推導歸屬資料夾名，
	// 讓解壓出來的檔案與原壓縮包同屬任務的 dest_name 資料夾，不再全部擠進「其他」。
	lookupTaskFolder := func(mediaKey string) string {
		if !strings.HasPrefix(mediaKey, "extracted:") {
			return ""
		}
		parts := strings.Split(mediaKey, ":")
		if len(parts) < 3 {
			return "解壓產物"
		}
		taskID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || taskID <= 0 {
			return "解壓產物"
		}
		return lookupTaskFolderByID(taskID, "解壓產物")
	}

	// record 統一處理資料夾推導、folder 過濾、未上傳資格與統計。
	record := func(f LocalFile, inUse bool, safeErr error) {
		if f.Kind == "" {
			f.Kind = "file"
		}
		if f.Folder == "" && f.EffectivePath != "" {
			f.Folder = s.folderOf(f.EffectivePath)
		}
		if f.Folder != "" {
			folderSet[f.Folder] = true
		}
		// 以結構化條件取代比對中文 Reason 字串：
		// 若實體檔仍存在，必須通過路徑安全檢查且未被進行中任務引用；
		// 若實體檔已不存在（或先前僅清空過路徑），僅清除資料庫幽靈記錄（不碰磁碟），同樣須未被進行中任務引用。
		canCleanRecord := !inUse && (!f.Exists || safeErr == nil)
		f.Unuploaded = canCleanRecord &&
			f.UploadStatus != "uploaded" && f.UploadStatus != "uploading"

		// 累積所屬資料夾彙總（不受單次查詢 folder 過濾影響，方便首頁與展開視圖共用一致統計）
		fs := folderStats[f.Folder]
		if fs == nil {
			fs = &LocalFolderSummary{Name: f.Folder}
			folderStats[f.Folder] = fs
		}
		fs.TotalCount++
		fs.TotalBytes += f.FileSize
		if f.Exists {
			fs.ExistingCount++
			fs.ExistingBytes += f.FileSize
		}
		switch f.UploadStatus {
		case "uploaded":
			fs.UploadedCount++
			fs.UploadedBytes += f.FileSize
		case "uploading":
			fs.UploadingCount++
		}
		if f.Deletable {
			fs.DeletableCount++
			fs.DeletableBytes += f.FileSize
		} else if f.Unuploaded {
			fs.UnuploadedCount++
			fs.UnuploadedBytes += f.FileSize
		}

		if folder != "" && f.Folder != folder {
			return
		}
		out.Items = append(out.Items, f)
		out.TotalCount++
		out.TotalBytes += f.FileSize
		if f.Deletable {
			out.DeletableCount++
			out.DeletableBytes += f.FileSize
		} else if f.Unuploaded {
			out.UnuploadedCount++
			out.UnuploadedBytes += f.FileSize
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT
			f.id, f.media_key, COALESCE(f.file_name,''), COALESCE(f.local_path,''),
			COALESCE(f.file_size,0), f.upload_status,
			COALESCE(f.remote_name,''), COALESCE(f.remote_path,''),
			(SELECT ti.local_path FROM task_items ti
			 WHERE ti.media_key = f.media_key AND COALESCE(ti.local_path,'') <> ''
			 ORDER BY ti.updated_at DESC LIMIT 1),
			COALESCE((SELECT CASE WHEN EXISTS(
				SELECT 1 FROM uploads u WHERE u.task_item_id = ti.id AND u.status = 'success'
			) THEN 1 ELSE 0 END
			 FROM task_items ti
			 WHERE ti.media_key = f.media_key AND COALESCE(ti.local_path,'') <> ''
			 ORDER BY ti.updated_at DESC LIMIT 1), 0),
			COALESCE((SELECT COUNT(*) FROM files s
			 WHERE COALESCE(s.local_path,'') <> '' AND s.local_path = f.local_path
			   AND s.id <> f.id AND s.upload_status <> 'uploaded'), 0)
			FROM files f ORDER BY f.local_path, f.id`)
	if err != nil {
		return nil, fmt.Errorf("查詢本地檔案失敗: %w", err)
	}
	type pendingFile struct {
		file    LocalFile
		inUse   bool
		safeErr error
	}
	var scanned []pendingFile
	for rows.Next() {
		var (
			f               LocalFile
			itemPath        sql.NullString
			itemUploaded    int
			samePathPending int
		)
		if err := rows.Scan(&f.ID, &f.MediaKey, &f.FileName, &f.LocalPath,
			&f.FileSize, &f.UploadStatus, &f.RemoteName, &f.RemotePath, &itemPath, &itemUploaded,
			&samePathPending); err != nil {
			rows.Close()
			return nil, err
		}
		// 登記路徑優先，失效時改用任務項目的實際產物路徑。
		usedFallback := false
		for idx, candidate := range []string{f.LocalPath, itemPath.String} {
			if candidate == "" {
				continue
			}
			if st, statErr := os.Stat(candidate); statErr == nil && st.Mode().IsRegular() {
				f.EffectivePath = candidate
				f.Exists = true
				f.FileSize = st.Size()
				usedFallback = idx == 1
				break
			}
		}
		// 若原始登記路徑已清空（先前清理過已上傳副本），而後來由另一任務
		// 產生的新副本並無成功上傳紀錄，則不得繼承舊的 uploaded 狀態。
		if usedFallback && f.LocalPath == "" && f.UploadStatus == "uploaded" && itemUploaded == 0 {
			f.UploadStatus = "none"
		}
		_, _, safeErr := s.safeLocalPath(f.EffectivePath)
		inUse := f.EffectivePath != "" && (inUsePaths[filepath.Clean(f.EffectivePath)] || s.isPathUnderActiveTaskRoot(f.EffectivePath, activeTaskIDs))
		switch {
		case inUse:
			f.Reason = "進行中任務正在使用該檔案"
		case f.Exists && safeErr != nil:
			f.Reason = "路徑不安全，拒絕刪除：" + safeErr.Error()
		case samePathPending > 0:
			// 同一實體路徑另有未上傳的登記列（例如覆蓋式重新下載後的新檔）：
			// 刪除實體檔會連它一起毀掉，因此不得視為可清理。
			f.Reason = "同一路徑仍有未上傳的登記（避免覆蓋式重新下載的新檔被誤刪）"
		case f.UploadStatus != "uploaded":
			if f.LocalPath == "" && f.EffectivePath == "" {
				f.Reason = "無本地路徑（僅殘留資料庫記錄，未上傳）"
			} else if !f.Exists {
				f.Reason = "本地檔案不存在（僅殘留資料庫記錄）"
			} else {
				f.Reason = "尚未確認上傳完成"
			}
		default:
			f.Deletable = true
			if f.LocalPath == "" && f.EffectivePath == "" {
				f.FileSize = 0
				f.Reason = "無本地路徑（可清除殘留資料庫記錄）"
			} else if !f.Exists {
				f.FileSize = 0
				f.Reason = "本地檔案不存在（可清除殘留資料庫記錄）"
			}
		}
		if !f.Exists {
			f.FileSize = 0
		}
		scanned = append(scanned, pendingFile{file: f, inUse: inUse, safeErr: safeErr})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	// 單連線 SQLite：先關閉結果集再查 tasks 表推導解壓產物所屬資料夾名，避免連線等待死鎖。
	_ = rows.Close()

	for _, pf := range scanned {
		f := pf.file
		if strings.HasPrefix(f.MediaKey, "extracted:") {
			if f.EffectivePath != "" {
				registeredDirs[filepath.Clean(filepath.Dir(f.EffectivePath))] = true
			}
			if f.LocalPath != "" {
				registeredDirs[filepath.Clean(filepath.Dir(f.LocalPath))] = true
			}
			if f.Folder == "" {
				f.Folder = lookupTaskFolder(f.MediaKey)
			}
		} else if f.Folder == "" && f.EffectivePath != "" {
			if taskID, isExtract := s.extractTaskIDOfPath(f.EffectivePath); isExtract {
				registeredDirs[filepath.Clean(filepath.Dir(f.EffectivePath))] = true
				f.Folder = lookupTaskFolderByID(taskID, "解壓產物")
			}
		}
		record(f, pf.inUse, pf.safeErr)
	}

	// 解壓產物目錄（task_items.extracted_dir）：僅針對尚未逐檔入庫 files 表的舊紀錄
	// 或超大規模未展開目錄提供目錄級檢視與清理，避免與已逐檔入庫的 files 紀錄重複計算容量。
	dirRows, err := s.db.QueryContext(ctx, `SELECT
		ti.id, COALESCE(ti.extracted_dir,''), COALESCE(ti.file_name,''),
		CASE
			WHEN EXISTS(SELECT 1 FROM uploads u WHERE u.task_item_id = ti.id AND u.status = 'success') THEN 1
			WHEN EXISTS(SELECT 1 FROM task_items ch WHERE ch.task_id = ti.task_id AND ch.peer_type = 'extracted' AND ch.peer_id = ti.id)
			 AND NOT EXISTS(SELECT 1 FROM task_items ch WHERE ch.task_id = ti.task_id AND ch.peer_type = 'extracted' AND ch.peer_id = ti.id AND ch.status NOT IN ('done','skipped')) THEN 1
			ELSE 0
		END
		FROM task_items ti WHERE COALESCE(ti.extracted_dir,'') <> ''`)
	if err != nil {
		return nil, fmt.Errorf("查詢解壓產物失敗: %w", err)
	}
	defer dirRows.Close()
	for dirRows.Next() {
		var (
			itemID, uploaded int64
			dirPath, name    string
		)
		if err := dirRows.Scan(&itemID, &dirPath, &name, &uploaded); err != nil {
			return nil, err
		}
		// 該解壓目錄內的檔案已逐檔入庫於 files 表時，不再重複列出整個目錄
		if registeredDirs[filepath.Clean(dirPath)] {
			continue
		}
		f := LocalFile{
			ID:            -itemID,
			Kind:          "dir",
			FileName:      name,
			LocalPath:     dirPath,
			EffectivePath: dirPath,
			Folder:        "解壓產物",
			UploadStatus:  "none",
		}
		if uploaded != 0 {
			f.UploadStatus = "uploaded"
		}
		if f.FileName == "" {
			f.FileName = filepath.Base(dirPath)
		}
		f.FileName += "/"
		inUse := inUsePaths[filepath.Clean(dirPath)]
		if _, statErr := os.Lstat(dirPath); errors.Is(statErr, os.ErrNotExist) {
			if inUse {
				f.Reason = "進行中任務正在使用該目錄"
			} else if f.UploadStatus == "uploaded" {
				f.Deletable = true
				f.Reason = "本地目錄不存在（可清除殘留資料庫記錄）"
			} else {
				f.Reason = "本地目錄不存在（僅殘留資料庫記錄）"
			}
			record(f, inUse, nil)
			continue
		}
		abs, size, safeErr := s.safeLocalDir(dirPath)
		if safeErr != nil {
			f.Reason = "路徑不安全，拒絕刪除：" + safeErr.Error()
			record(f, inUse, safeErr)
			continue
		}
		f.EffectivePath = abs
		f.Exists = true
		f.FileSize = size
		if inUse || inUsePaths[filepath.Clean(abs)] {
			inUse = true
			f.Reason = "進行中任務正在使用該目錄"
		} else if f.UploadStatus != "uploaded" {
			f.Reason = "尚未確認上傳完成"
		} else {
			f.Deletable = true
		}
		record(f, inUse, nil)
	}
	if err := dirRows.Err(); err != nil {
		return nil, err
	}

	for name := range folderSet {
		out.Folders = append(out.Folders, name)
	}
	sort.Strings(out.Folders)

	for _, fs := range folderStats {
		switch {
		case fs.UploadingCount > 0:
			fs.UploadStatus = "uploading"
		case fs.TotalCount > 0 && fs.UploadedCount == fs.TotalCount:
			fs.UploadStatus = "uploaded"
		case fs.UploadedCount > 0:
			fs.UploadStatus = "partial"
		default:
			fs.UploadStatus = "none"
		}
		out.FolderSummaries = append(out.FolderSummaries, *fs)
	}
	sort.Slice(out.FolderSummaries, func(i, j int) bool {
		a, b := out.FolderSummaries[i].Name, out.FolderSummaries[j].Name
		if a == "" && b != "" {
			return false
		}
		if a != "" && b == "" {
			return true
		}
		return a < b
	})
	return out, nil
}

// activeTaskUsage 回傳所有進行中任務所引用的本地檔案／解壓目錄路徑集合，
// 以及進行中任務 ID 集合（用於保護正在下載或解壓中的 tmp/<task_id> 與 extract/<task_id> 目錄）。
func (s *LocalFileService) activeTaskUsage(ctx context.Context) (map[string]bool, map[int64]bool, error) {
	activeIDs := make(map[int64]bool)
	idRows, err := s.db.QueryContext(ctx,
		`SELECT id FROM tasks WHERE status IN ('pending','scanning','downloading','extracting','uploading')`)
	if err != nil {
		return nil, nil, fmt.Errorf("查詢進行中任務失敗: %w", err)
	}
	for idRows.Next() {
		var id int64
		if scanErr := idRows.Scan(&id); scanErr == nil {
			activeIDs[id] = true
		}
	}
	_ = idRows.Close()
	if err := idRows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(ti.local_path,''), COALESCE(ti.extracted_dir,'')
		FROM task_items ti
		JOIN tasks t ON t.id = ti.task_id
		WHERE t.status IN ('pending','scanning','downloading','extracting','uploading')
		  AND (COALESCE(ti.local_path, '') <> '' OR COALESCE(ti.extracted_dir, '') <> '')`)
	if err != nil {
		return nil, nil, fmt.Errorf("查詢進行中任務檔案失敗: %w", err)
	}
	defer rows.Close()
	paths := make(map[string]bool)
	for rows.Next() {
		var localPath, extractedDir string
		if err := rows.Scan(&localPath, &extractedDir); err != nil {
			return nil, nil, err
		}
		if localPath != "" {
			paths[filepath.Clean(localPath)] = true
		}
		if extractedDir != "" {
			paths[filepath.Clean(extractedDir)] = true
		}
	}
	return paths, activeIDs, rows.Err()
}

// isPathUnderActiveTaskRoot 判斷路徑是否位於進行中任務的 tmp/<task_id>/ 或 extract/<task_id>/ 目錄內。
func (s *LocalFileService) isPathUnderActiveTaskRoot(p string, activeTaskIDs map[int64]bool) bool {
	if len(activeTaskIDs) == 0 || strings.TrimSpace(p) == "" {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	for _, root := range s.roots {
		base := strings.ToLower(filepath.Base(root))
		if base != "tmp" && base != "extract" && base != "downloads" {
			continue
		}
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		firstSeg := strings.Split(rel, string(os.PathSeparator))[0]
		if taskID, perr := strconv.ParseInt(firstSeg, 10, 64); perr == nil && activeTaskIDs[taskID] {
			return true
		}
	}
	return false
}

// extractTaskIDOfPath 若路徑位於 extract 根目錄的 <task_id>/... 下，回傳 (taskID, true)。
func (s *LocalFileService) extractTaskIDOfPath(p string) (int64, bool) {
	if strings.TrimSpace(p) == "" {
		return 0, false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return 0, false
	}
	abs = filepath.Clean(abs)
	for _, root := range s.roots {
		if !strings.EqualFold(filepath.Base(root), "extract") {
			continue
		}
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		firstSeg := strings.Split(rel, string(os.PathSeparator))[0]
		taskID, _ := strconv.ParseInt(firstSeg, 10, 64)
		return taskID, true
	}
	return 0, false
}

// syncDiskFiles 掃描全部受管資料根目錄（files / downloads / extract / tmp），
// 將磁碟上實際存在但資料庫 files 表尚未登記的常規檔案（包含解壓後未入庫檔案、
// 下載失敗或中斷殘留的 .part 暫存檔、任務清除後的孤兒檔案等）自動補登進 files 表，
// 使「本地檔案」頁完整呈現並允許手動刪除或再處理。
// 已由 task_items.extracted_dir 以目錄層級追蹤、或正在執行中任務的暫存／解壓檔案會略過不重複登記。
func (s *LocalFileService) syncDiskFiles(ctx context.Context, activeTaskIDs map[int64]bool) error {
	if len(s.roots) == 0 {
		return nil
	}
	knownFiles := make(map[string]bool)
	knownExtractedDirs := make([]string, 0)

	// 1. 收集已知檔案路徑（files.local_path + task_items.local_path）
	if rows, err := s.db.QueryContext(ctx, `SELECT local_path FROM files WHERE COALESCE(local_path,'') <> ''`); err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && p != "" {
				knownFiles[filepath.Clean(p)] = true
			}
		}
		_ = rows.Close()
	}
	if rows, err := s.db.QueryContext(ctx, `SELECT local_path FROM task_items WHERE COALESCE(local_path,'') <> ''`); err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && p != "" {
				knownFiles[filepath.Clean(p)] = true
			}
		}
		_ = rows.Close()
	}
	// 2. 收集目前正由 task_items.extracted_dir 管理的解壓目錄，避免與目錄視圖重複建檔
	if rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT extracted_dir FROM task_items WHERE COALESCE(extracted_dir,'') <> ''`); err == nil {
		for rows.Next() {
			var d string
			if rows.Scan(&d) == nil && d != "" {
				knownExtractedDirs = append(knownExtractedDirs, filepath.Clean(d))
			}
		}
		_ = rows.Close()
	}

	isInsideKnownExtractedDir := func(absPath string) bool {
		for _, dir := range knownExtractedDirs {
			rel, err := filepath.Rel(dir, absPath)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}

	type discovered struct {
		mediaKey string
		fileName string
		fileSize int64
		absPath  string
	}
	var toInsert []discovered
	seenDiscovered := make(map[string]bool)

	for _, root := range s.roots {
		if root == "" {
			continue
		}
		st, err := os.Lstat(root)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			// 拒絕跟隨任何符號連結（目錄與檔案皆略過）
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				// 進行中任務的 tmp/<task_id> 與 extract/<task_id> 暫時略過，等結束／失敗後再入庫
				if p != root && s.isPathUnderActiveTaskRoot(p, activeTaskIDs) {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			// 忽略元資料 Sidecar 與系統內部隱藏鎖檔
			if strings.HasSuffix(strings.ToLower(name), ".meta.json") || strings.HasPrefix(name, ".tg-move-") {
				return nil
			}
			cleanPath := filepath.Clean(p)
			if knownFiles[cleanPath] || seenDiscovered[cleanPath] {
				return nil
			}
			if isInsideKnownExtractedDir(cleanPath) {
				return nil
			}
			if s.isPathUnderActiveTaskRoot(cleanPath, activeTaskIDs) {
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil || !info.Mode().IsRegular() {
				return nil
			}
			sum := sha256.Sum256([]byte(cleanPath))
			mk := "disk:" + hex.EncodeToString(sum[:12])
			seenDiscovered[cleanPath] = true
			toInsert = append(toInsert, discovered{
				mediaKey: mk,
				fileName: name,
				fileSize: info.Size(),
				absPath:  cleanPath,
			})
			return nil
		})
	}

	if len(toInsert) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO files
			(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, ref_count, created_at, updated_at)
			VALUES (?, '', ?, ?, '', ?, 'none', 1, ?, ?)
			ON CONFLICT(media_key) DO UPDATE SET
				file_name  = excluded.file_name,
				file_size  = excluded.file_size,
				local_path = excluded.local_path,
				updated_at = excluded.updated_at`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, item := range toInsert {
			if _, err := stmt.ExecContext(ctx, item.mediaKey, item.fileName, item.fileSize, item.absPath, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// CleanupParams 為清理請求參數。
type CleanupParams struct {
	Folder            string  `json:"folder"`
	IDs               []int64 `json:"ids"`
	Confirm           bool    `json:"confirm"`
	DryRun            bool    `json:"dry_run"`
	IncludeUnuploaded bool    `json:"include_unuploaded"`
	// ConfirmUnuploaded 為刪除未上傳產物的額外二次確認；與 IncludeUnuploaded
	// 同時為 true 才允許刪除未上傳檔案（後端強制，不僅依賴 UI）。
	ConfirmUnuploaded bool `json:"confirm_unuploaded"`
}

// CleanupSkip 記錄被跳過的檔案與原因。
type CleanupSkip struct {
	ID     int64  `json:"id"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// CleanupResult 為清理（或預覽）結果。
type CleanupResult struct {
	DryRun      bool          `json:"dry_run"`
	Deleted     int           `json:"deleted"`
	FreedBytes  int64         `json:"freed_bytes"`
	Candidates  []LocalFile   `json:"candidates"`
	Skipped     []CleanupSkip `json:"skipped"`
	Errors      []string      `json:"errors"`
	ConfirmSent bool          `json:"confirm_sent"`
}

// Cleanup 刪除「已確認上傳成功」的本地檔案。
// DryRun=true 時只回傳將被刪除的清單；否則 Confirm 必須為 true。
func (s *LocalFileService) Cleanup(ctx context.Context, p CleanupParams) (*CleanupResult, error) {
	res := &CleanupResult{
		DryRun: p.DryRun, Candidates: []LocalFile{},
		Skipped: []CleanupSkip{}, Errors: []string{}, ConfirmSent: p.Confirm,
	}
	if !p.DryRun {
		if !p.Confirm {
			return nil, ErrCleanupConfirmRequired
		}
		if p.IncludeUnuploaded && !p.ConfirmUnuploaded {
			return nil, ErrUnuploadedConfirmRequired
		}
	}

	list, err := s.List(ctx, p.Folder)
	if err != nil {
		return nil, err
	}
	wanted := map[int64]bool{}
	for _, id := range p.IDs {
		wanted[id] = true
	}

	for _, f := range list.Items {
		if len(wanted) > 0 && !wanted[f.ID] {
			continue
		}
		shown := f.EffectivePath
		if shown == "" {
			shown = f.LocalPath
		}
		allowUnuploaded := p.IncludeUnuploaded && f.Unuploaded
		if !f.Deletable && !allowUnuploaded {
			res.Skipped = append(res.Skipped, CleanupSkip{ID: f.ID, Path: shown, Reason: f.Reason})
			continue
		}
		if p.DryRun {
			res.Candidates = append(res.Candidates, f)
			res.FreedBytes += f.FileSize
			continue
		}
		var size int64
		if f.Exists {
			var (
				abs     string
				safeErr error
			)
			if f.Kind == "dir" {
				abs, size, safeErr = s.safeLocalDir(f.EffectivePath)
			} else {
				abs, size, safeErr = s.safeLocalPath(f.EffectivePath)
			}
			if safeErr != nil {
				res.Skipped = append(res.Skipped, CleanupSkip{ID: f.ID, Path: shown, Reason: safeErr.Error()})
				continue
			}
			if f.Kind == "dir" {
				if err := os.RemoveAll(abs); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("目錄 %s 刪除失敗: %v", f.FileName, err))
					continue
				}
				s.pruneEmptyParentDirs(filepath.Dir(abs))
			} else {
				if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					res.Errors = append(res.Errors, fmt.Sprintf("檔案 %s 刪除失敗: %v", f.FileName, err))
					continue
				}
				// 同步移除伴隨的 .meta.json Sidecar，避免孤兒元資料檔阻礙空資料夾清理
				_ = os.Remove(abs + ".meta.json")
				// 解壓入庫單檔清理後若父解壓目錄已空，清空對應父項引用；並統一向上清理空子目錄（絕不刪除根目錄）。
				if strings.HasPrefix(f.MediaKey, "extracted:") {
					parentDir := filepath.Dir(abs)
					if remErr := os.Remove(parentDir); remErr == nil {
						_, _ = s.db.ExecContext(ctx,
							"UPDATE task_items SET extracted_dir = '', updated_at = ? WHERE extracted_dir = ?",
							time.Now().UnixMilli(), parentDir)
					}
				}
				s.pruneEmptyParentDirs(filepath.Dir(abs))
			}
			if size == 0 {
				size = f.FileSize
			}
		}
		now := time.Now().UnixMilli()
		if f.Kind == "dir" {
			itemID := -f.ID
			if _, err := s.db.ExecContext(ctx,
				"UPDATE task_items SET extracted_dir = '', updated_at = ? WHERE id = ? AND extracted_dir = ?",
				now, itemID, f.LocalPath); err != nil {
				res.Errors = append(res.Errors,
					fmt.Sprintf("目錄 %s 已刪除但任務項目更新失敗: %v", f.FileName, err))
				continue
			}
			if _, err := s.db.ExecContext(ctx,
				"DELETE FROM extractions WHERE task_item_id = ?", itemID); err != nil {
				res.Errors = append(res.Errors,
					fmt.Sprintf("目錄 %s 已刪除但解壓記錄刪除失敗: %v", f.FileName, err))
				continue
			}
		} else {
			// 同步從資料庫 files 表徹底刪除本記錄及共用同一實體路徑的記錄，
			// 並清空對應 task_items.local_path，不留無本地路徑的幽靈記錄。
			if f.EffectivePath != "" {
				if _, err := s.db.ExecContext(ctx,
					"DELETE FROM files WHERE id = ? OR local_path = ?",
					f.ID, f.EffectivePath); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("檔案 %s 已刪除但資料庫記錄刪除失敗: %v", f.FileName, err))
					continue
				}
				if _, err := s.db.ExecContext(ctx,
					"UPDATE task_items SET local_path = '', updated_at = ? WHERE local_path = ?",
					now, f.EffectivePath); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("檔案 %s 已刪除但任務項目更新失敗: %v", f.FileName, err))
					continue
				}
			} else {
				if _, err := s.db.ExecContext(ctx,
					"DELETE FROM files WHERE id = ?", f.ID); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("檔案 %s 資料庫記錄刪除失敗: %v", f.FileName, err))
					continue
				}
			}
		}
		res.Candidates = append(res.Candidates, f)
		res.Deleted++
		res.FreedBytes += size
	}

	if !p.DryRun && res.Deleted > 0 {
		s.recordCleanupEvent(ctx, res)
	}
	// 非預覽整批清理時，順手掃除受管目錄下已無任何檔案的歷史空資料夾（避開進行中任務目錄）
	if !p.DryRun && len(p.IDs) == 0 {
		if _, activeIDs, aerr := s.activeTaskUsage(ctx); aerr == nil {
			s.pruneAllEmptyDirs(activeIDs)
		}
	}
	return res, nil
}

// pruneAllEmptyDirs 由深到淺掃描受管根目錄下的所有子目錄，安全移除空資料夾（跳過符號連結與進行中任務目錄）。
func (s *LocalFileService) pruneAllEmptyDirs(activeTaskIDs map[int64]bool) {
	for _, root := range s.roots {
		if root == "" {
			continue
		}
		st, err := os.Lstat(root)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		var dirs []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || !d.IsDir() {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return filepath.SkipDir
			}
			if p == root {
				return nil
			}
			if s.isPathUnderActiveTaskRoot(p, activeTaskIDs) {
				return filepath.SkipDir
			}
			dirs = append(dirs, p)
			return nil
		})
		// 由最深層往淺層刪除，非空目錄由 os.Remove 自然略過
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i])
		}
	}
}

// pruneEmptyParentDirs 由指定目錄起向上逐層移除空目錄，直到觸及受管根目錄前停止（絕不移除根目錄本身）。
func (s *LocalFileService) pruneEmptyParentDirs(startDir string) {
	dir := filepath.Clean(startDir)
	for {
		if dir == "" || dir == "." || dir == string(os.PathSeparator) {
			return
		}
		insideRoot := false
		for _, root := range s.roots {
			if dir == root {
				return
			}
			rel, err := filepath.Rel(root, dir)
			if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				insideRoot = true
				break
			}
		}
		if !insideRoot {
			return
		}
		if err := os.Remove(dir); err != nil {
			// 目錄非空或權限限制即停止向上清理
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

// folderOf 由本地路徑推導資料夾名：files_dir 下取第一層目錄，
// tmp 下歸「暫存／未完成檔」，extract 下歸「解壓產物」，downloads 下歸「下載目錄」，其餘標為「其他」。
func (s *LocalFileService) folderOf(localPath string) string {
	if localPath == "" || s.filesDir == "" {
		return ""
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return "其他"
	}
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(s.filesDir, abs)
	if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) > 1 {
			return parts[0]
		}
		return "其他"
	}
	for _, root := range s.roots[1:] {
		rrel, rerr := filepath.Rel(root, abs)
		if rerr != nil || rrel == "." || rrel == ".." || strings.HasPrefix(rrel, ".."+string(os.PathSeparator)) {
			continue
		}
		switch strings.ToLower(filepath.Base(root)) {
		case "tmp":
			return "暫存／未完成檔"
		case "extract":
			return "解壓產物"
		case "downloads":
			return "下載目錄"
		}
	}
	return "其他"
}

// safeLocalPath 驗證路徑位於允許的資料根目錄內，且為普通檔案（非符號連結）。
// 同時對父目錄執行 EvalSymlinks 驗證，防止透過父目錄符號連結逃逸出允許目錄。
func (s *LocalFileService) safeLocalPath(p string) (string, int64, error) {
	if strings.TrimSpace(p) == "" {
		return "", 0, errors.New("空路徑")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", 0, err
	}
	abs = filepath.Clean(abs)
	for _, root := range s.roots {
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil || rel == "." || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		fi, statErr := os.Lstat(abs)
		if statErr != nil {
			return "", 0, statErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", 0, errors.New("拒絕符號連結")
		}
		if !fi.Mode().IsRegular() {
			return "", 0, errors.New("非普通檔案")
		}
		// 解析父目錄真實路徑，杜絕中間目錄為 symlink 指向允許目錄外部
		realParent, evalErr := filepath.EvalSymlinks(filepath.Dir(abs))
		if evalErr != nil {
			return "", 0, fmt.Errorf("解析父目錄失敗: %w", evalErr)
		}
		realRoot, rootErr := filepath.EvalSymlinks(root)
		if rootErr != nil {
			realRoot = root
		}
		parentRel, parentRelErr := filepath.Rel(realRoot, realParent)
		if parentRelErr != nil || parentRel == ".." ||
			strings.HasPrefix(parentRel, ".."+string(os.PathSeparator)) {
			return "", 0, errors.New("父目錄經符號連結逃逸出允許目錄")
		}
		return abs, fi.Size(), nil
	}
	return "", 0, errors.New("路徑不在允許的資料目錄內")
}

// safeLocalDir 驗證解壓產物目錄位於允許資料根目錄內、本身非符號連結，
// 並統計其內普通檔案總大小（walk 不跟隨符號連結）。父目錄同樣做
// EvalSymlinks 檢查，防止經父目錄符號連結逃逸。
func (s *LocalFileService) safeLocalDir(p string) (string, int64, error) {
	if strings.TrimSpace(p) == "" {
		return "", 0, errors.New("空路徑")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", 0, err
	}
	abs = filepath.Clean(abs)
	for _, root := range s.roots {
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil || rel == "." || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		fi, statErr := os.Lstat(abs)
		if statErr != nil {
			return "", 0, statErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", 0, errors.New("拒絕符號連結")
		}
		if !fi.IsDir() {
			return "", 0, errors.New("非目錄")
		}
		realParent, evalErr := filepath.EvalSymlinks(filepath.Dir(abs))
		if evalErr != nil {
			return "", 0, fmt.Errorf("解析父目錄失敗: %w", evalErr)
		}
		realRoot, rootErr := filepath.EvalSymlinks(root)
		if rootErr != nil {
			realRoot = root
		}
		parentRel, parentRelErr := filepath.Rel(realRoot, realParent)
		if parentRelErr != nil || parentRel == ".." ||
			strings.HasPrefix(parentRel, ".."+string(os.PathSeparator)) {
			return "", 0, errors.New("父目錄經符號連結逃逸出允許目錄")
		}
		var size int64
		walkErr := filepath.WalkDir(abs, func(_ string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() {
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil {
				return infoErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if info.Mode().IsRegular() {
				size += info.Size()
			}
			return nil
		})
		if walkErr != nil {
			return "", 0, fmt.Errorf("統計目錄大小失敗: %w", walkErr)
		}
		return abs, size, nil
	}
	return "", 0, errors.New("路徑不在允許的資料目錄內")
}

// recordCleanupEvent 寫入事件流，供日誌頁追蹤（payload 不含檔案內容）。
func (s *LocalFileService) recordCleanupEvent(ctx context.Context, res *CleanupResult) {
	payload, err := json.Marshal(map[string]any{
		"deleted": res.Deleted, "freed_bytes": res.FreedBytes,
	})
	if err != nil {
		return
	}
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO events (ts, level, type, payload) VALUES (?, 'info', 'local_cleanup', ?)",
		time.Now().UnixMilli(), string(payload)); err != nil && s.log != nil {
		s.log.Warn("記錄本地清理事件失敗", "error", err)
	}
}
