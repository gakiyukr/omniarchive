package tasks

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/metadata"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

const (
	// PeerTypeExtracted 標記由壓縮包解壓展開產生的獨立待上傳子項目；
	// 對應的 peer_id 指向父壓縮包項目 ID，message_id 為解壓檔案 1 起算序號。
	PeerTypeExtracted = "extracted"
	// SkipReasonExtractedExpanded 標記父壓縮包項目已完成解壓並展開為獨立上傳子項目，
	// 避免上傳階段重複整包上傳或於總數／容量統計中重複計算。
	SkipReasonExtractedExpanded = "extracted_expanded"
	// SkipReasonMultipartSecondary 標記分卷壓縮包的非第一分卷（如 .part2.rar / .7z.002），
	// 已隨首卷自動合併解壓，略過重複解壓避免報錯。
	SkipReasonMultipartSecondary = "multipart_secondary"
	// MaxExpandedUploadItems 單一壓縮包自動展開為逐檔上傳項目與逐檔入庫的最大檔案數上限；
	// 超過此上限的極端碎檔包維持整包目錄模式，避免過多子進程與 SQLite 寫入開銷。
	MaxExpandedUploadItems = 2000
)

type extractedEntry struct {
	relPath   string // 相對於解壓根目錄的標準斜線路徑
	absPath   string
	size      int64
	mediaType string
	mimeType  string
}

// extractedMediaKey 產生解壓產物單檔在 files 表的唯一識別鍵。
func extractedMediaKey(taskID, parentItemID int64, seq int) string {
	return fmt.Sprintf("extracted:%d:%d:%d", taskID, parentItemID, seq)
}

// ExpandExtractedItems 掃描解壓輸出目錄：
//  1. 為每個實際檔案建立獨立的待上傳子項目（task_items，status='downloaded'）；
//  2. 同步將每個解壓出的實際檔案入庫至 files 表（讓「本地檔案管理」頁與上傳狀態完整追蹤）；
//  3. 將父壓縮包項目結算為 skipped(extracted_expanded)。
//
// 回傳展開的子項目數；若目錄為空或檔案數超過 MaxExpandedUploadItems 則回傳 (0, nil)，
// 由呼叫端退回既有的整包目錄上傳流程。
func (s *Service) ExpandExtractedItems(ctx context.Context, parent Item, extractDir string) (int, error) {
	if strings.TrimSpace(extractDir) == "" {
		return 0, nil
	}
	entries, err := collectExtractedEntries(extractDir, MaxExpandedUploadItems)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}

	now := time.Now().UnixMilli()
	err = s.db.WithTx(func(tx *sql.Tx) error {
		itemStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type,
			 media_key, source_url, status, skip_reason, local_path, archive_format, extracted_dir, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', 'downloaded', '', ?, 'none', '', ?, ?)`)
		if err != nil {
			return err
		}
		defer itemStmt.Close()

		fileStmt, err := tx.PrepareContext(ctx, `INSERT INTO files
			(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, ref_count, created_at, updated_at)
			VALUES (?, '', ?, ?, ?, ?, 'none', 1, ?, ?)
			ON CONFLICT(media_key) DO UPDATE SET
				file_name  = excluded.file_name,
				file_size  = excluded.file_size,
				mime_type  = excluded.mime_type,
				local_path = excluded.local_path,
				updated_at = excluded.updated_at`)
		if err != nil {
			return err
		}
		defer fileStmt.Close()

		for i, ent := range entries {
			mk := extractedMediaKey(parent.TaskID, parent.ID, i+1)
			if _, err := itemStmt.ExecContext(ctx,
				parent.TaskID, PeerTypeExtracted, parent.ID, int64(i+1),
				ent.mediaType, ent.relPath, ent.size, ent.mimeType, mk, ent.absPath, now, now); err != nil {
				return fmt.Errorf("寫入解壓上傳子項目失敗 (%s): %w", ent.relPath, err)
			}
			if _, err := fileStmt.ExecContext(ctx,
				mk, ent.relPath, ent.size, ent.mimeType, ent.absPath, now, now); err != nil {
				return fmt.Errorf("登記解壓本地檔案失敗 (%s): %w", ent.relPath, err)
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE task_items SET
			status = 'skipped',
			skip_reason = ?,
			extracted_dir = ?,
			error = '',
			error_code = '',
			updated_at = ?
			WHERE id = ?`,
			SkipReasonExtractedExpanded, extractDir, now, parent.ID); err != nil {
			return fmt.Errorf("更新父壓縮包項目狀態失敗: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	_ = s.RefreshCounters(ctx, parent.TaskID)
	return len(entries), nil
}

// RegisterExtractedFiles 將純解壓（不自動上傳）或超大規模壓縮包產出的所有實體檔案全數登記入 files 表，
// 使「本地檔案管理」頁能直接檢視、單獨選擇上傳或清理每一個解壓檔案（不設檔案數量上限）。
func (s *Service) RegisterExtractedFiles(ctx context.Context, parent Item, extractDir string) (int, error) {
	if strings.TrimSpace(extractDir) == "" {
		return 0, nil
	}
	entries, err := collectExtractedEntries(extractDir, 0)
	if err != nil || len(entries) == 0 {
		return 0, err
	}
	now := time.Now().UnixMilli()
	err = s.db.WithTx(func(tx *sql.Tx) error {
		fileStmt, err := tx.PrepareContext(ctx, `INSERT INTO files
			(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, ref_count, created_at, updated_at)
			VALUES (?, '', ?, ?, ?, ?, 'none', 1, ?, ?)
			ON CONFLICT(media_key) DO UPDATE SET
				file_name  = excluded.file_name,
				file_size  = excluded.file_size,
				mime_type  = excluded.mime_type,
				local_path = excluded.local_path,
				updated_at = excluded.updated_at`)
		if err != nil {
			return err
		}
		defer fileStmt.Close()

		for i, ent := range entries {
			mk := extractedMediaKey(parent.TaskID, parent.ID, i+1)
			if _, err := fileStmt.ExecContext(ctx,
				mk, ent.relPath, ent.size, ent.mimeType, ent.absPath, now, now); err != nil {
				return fmt.Errorf("登記解壓本地檔案失敗 (%s): %w", ent.relPath, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(entries), nil
}

// collectExtractedEntries 遞迴收集解壓目錄內所有常規檔案並依相對路徑升冪排序；
// 若檔案數超過 maxItems，立即中止並回傳 nil（交由上層退回整包目錄上傳）。
func collectExtractedEntries(extractDir string, maxItems int) ([]extractedEntry, error) {
	var out []extractedEntry
	exceeded := false
	err := filepath.WalkDir(extractDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		// 忽略符號連結與元資料 Sidecar，僅收錄實際內容常規檔案
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), metadata.SidecarSuffix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(extractDir, p)
		if err != nil {
			return err
		}
		cleanRel := cleanExtractedRelPath(filepath.ToSlash(rel))
		if cleanRel == "" {
			return nil
		}
		out = append(out, extractedEntry{
			relPath:   cleanRel,
			absPath:   p,
			size:      info.Size(),
			mediaType: inferMediaTypeFromExt(d.Name()),
			mimeType:  inferMimeTypeFromExt(d.Name()),
		})
		if maxItems > 0 && len(out) > maxItems {
			exceeded = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("掃描解壓產物目錄失敗: %w", err)
	}
	if exceeded {
		return nil, nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].relPath < out[j].relPath })
	return out, nil
}

// cleanExtractedRelPath 規範化相對路徑並阻止任何路徑穿越段，保留壓縮包內的子目錄層級。
func cleanExtractedRelPath(rel string) string {
	s := strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return ""
	}
	parts := strings.Split(cleaned, "/")
	safeParts := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		safeParts = append(safeParts, seg)
	}
	return strings.Join(safeParts, "/")
}

// inferMediaTypeFromExt 依副檔名推斷媒體類別，讓展開後的子項目在介面呈現清楚的類型標籤。
func inferMediaTypeFromExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".bmp", ".heic", ".heif", ".avif", ".tiff", ".tif":
		return string(telegram.MediaPhoto)
	case ".gif":
		return string(telegram.MediaAnimation)
	case ".mp4", ".mkv", ".mov", ".avi", ".webm", ".flv", ".wmv", ".m4v", ".ts", ".mts":
		return string(telegram.MediaVideo)
	case ".mp3", ".flac", ".wav", ".aac", ".ogg", ".m4a", ".opus", ".wma":
		return string(telegram.MediaAudio)
	default:
		return string(telegram.MediaDocument)
	}
}

func inferMimeTypeFromExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".mp4":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	default:
		return "application/octet-stream"
	}
}
