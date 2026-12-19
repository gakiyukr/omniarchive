package service

import (
	"context"
	"database/sql"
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

	"github.com/gakiyukr/tg-archive/internal/database"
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

// LocalFileList 為列表結果與可清理統計。
type LocalFileList struct {
	Items           []LocalFile `json:"items"`
	Folders         []string    `json:"folders"`
	TotalCount      int         `json:"total_count"`
	TotalBytes      int64       `json:"total_bytes"`
	DeletableCount  int         `json:"deletable_count"`
	DeletableBytes  int64       `json:"deletable_bytes"`
	UnuploadedCount int         `json:"unuploaded_count"`
	UnuploadedBytes int64       `json:"unuploaded_bytes"`
}

// List 列出 files 表登記的本地檔案與 task_items.extracted_dir 的解壓
// 產物目錄（含存在性與可否清理）。
// folder 非空時只回傳該資料夾（相對於 files_dir 的第一層目錄名）。
func (s *LocalFileService) List(ctx context.Context, folder string) (*LocalFileList, error) {
	inUsePaths, err := s.activeTaskPaths(ctx)
	if err != nil {
		return nil, err
	}
	out := &LocalFileList{Items: []LocalFile{}}
	folderSet := map[string]bool{}
	registeredDirs := map[string]bool{}
	taskFolderCache := map[int64]string{}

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
		if cached, ok := taskFolderCache[taskID]; ok {
			return cached
		}
		var cfgRaw string
		folderName := "解壓產物"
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
		 ORDER BY ti.updated_at DESC LIMIT 1), 0)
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
			f            LocalFile
			itemPath     sql.NullString
			itemUploaded int
		)
		if err := rows.Scan(&f.ID, &f.MediaKey, &f.FileName, &f.LocalPath,
			&f.FileSize, &f.UploadStatus, &f.RemoteName, &f.RemotePath, &itemPath, &itemUploaded); err != nil {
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
		inUse := f.EffectivePath != "" && inUsePaths[filepath.Clean(f.EffectivePath)]
		switch {
		case inUse:
			f.Reason = "進行中任務正在使用該檔案"
		case f.Exists && safeErr != nil:
			f.Reason = "路徑不安全，拒絕刪除：" + safeErr.Error()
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
	return out, nil
}

// activeTaskPaths 回傳所有進行中任務所引用的本地檔案與解壓目錄路徑集合，
// 避免清理誤刪使用中產物。
func (s *LocalFileService) activeTaskPaths(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(ti.local_path,''), COALESCE(ti.extracted_dir,'')
		FROM task_items ti
		JOIN tasks t ON t.id = ti.task_id
		WHERE t.status IN ('pending','scanning','downloading','extracting','uploading')
		  AND (COALESCE(ti.local_path, '') <> '' OR COALESCE(ti.extracted_dir, '') <> '')`)
	if err != nil {
		return nil, fmt.Errorf("查詢進行中任務檔案失敗: %w", err)
	}
	defer rows.Close()
	paths := make(map[string]bool)
	for rows.Next() {
		var localPath, extractedDir string
		if err := rows.Scan(&localPath, &extractedDir); err != nil {
			return nil, err
		}
		if localPath != "" {
			paths[filepath.Clean(localPath)] = true
		}
		if extractedDir != "" {
			paths[filepath.Clean(extractedDir)] = true
		}
	}
	return paths, rows.Err()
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
			} else {
				if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					res.Errors = append(res.Errors, fmt.Sprintf("檔案 %s 刪除失敗: %v", f.FileName, err))
					continue
				}
				// 解壓入庫單檔清理後若父解壓目錄已空，順手移除空目錄並清空對應父項引用
				if strings.HasPrefix(f.MediaKey, "extracted:") {
					parentDir := filepath.Dir(abs)
					if remErr := os.Remove(parentDir); remErr == nil {
						_, _ = s.db.ExecContext(ctx,
							"UPDATE task_items SET extracted_dir = '', updated_at = ? WHERE extracted_dir = ?",
							time.Now().UnixMilli(), parentDir)
					}
				}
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
	return res, nil
}

// folderOf 由本地路徑推導資料夾名：files_dir 下取第一層目錄，其餘標為「其他」。
func (s *LocalFileService) folderOf(localPath string) string {
	if localPath == "" || s.filesDir == "" {
		return ""
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return "其他"
	}
	rel, err := filepath.Rel(s.filesDir, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "其他"
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) > 1 {
		return parts[0]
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
