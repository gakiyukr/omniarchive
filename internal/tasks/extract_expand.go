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

	"github.com/gakiyukr/tg-archive/internal/metadata"
	"github.com/gakiyukr/tg-archive/internal/telegram"
)

const (
	// PeerTypeExtracted 標記由壓縮包解壓展開產生的獨立待上傳子項目；
	// 對應的 peer_id 指向父壓縮包項目 ID，message_id 為解壓檔案 1 起算序號。
	PeerTypeExtracted = "extracted"
	// SkipReasonExtractedExpanded 標記父壓縮包項目已完成解壓並展開為獨立上傳子項目，
	// 避免上傳階段重複整包上傳或於總數／容量統計中重複計算。
	SkipReasonExtractedExpanded = "extracted_expanded"
	// MaxExpandedUploadItems 單一壓縮包自動展開為逐檔上傳項目的檔案數上限；
	// 超過此上限的極端碎檔包維持整包目錄上傳，避免過多 rclone 子進程開銷。
	MaxExpandedUploadItems = 2000
)

type extractedEntry struct {
	relPath   string // 相對於解壓根目錄的標準斜線路徑（保留子目錄結構）
	absPath   string
	size      int64
	mediaType string
}

// ExpandExtractedItems 掃描解壓輸出目錄，為每個實際檔案建立獨立的待上傳子項目，
// 並將父壓縮包項目結算為 skipped(extracted_expanded)。
//
// 設計目的：讓任務詳情頁與上傳進度即時呈現壓縮包內每個檔案的上傳狀態（downloaded → uploading → done/failed_up），
// 並支援單檔失敗重試與斷點續傳，不再整包卡在「1 項上傳中」。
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
		stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type,
			 media_key, source_url, status, skip_reason, local_path, archive_format, extracted_dir, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, '', '', '', 'downloaded', '', ?, 'none', '', ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for i, ent := range entries {
			if _, err := stmt.ExecContext(ctx,
				parent.TaskID, PeerTypeExtracted, parent.ID, int64(i+1),
				ent.mediaType, ent.relPath, ent.size, ent.absPath, now, now); err != nil {
				return fmt.Errorf("寫入解壓上傳子項目失敗 (%s): %w", ent.relPath, err)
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
