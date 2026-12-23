// Package rules 實作自動分類路由規則引擎（FILENAME-REGEX / MESSAGE-REGEX / IS-ALBUM）
// 與檔名模板／衝突策略，讓下載與監聽任務自動歸檔至指定 Rclone Remote 與目錄。
package rules

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
)

const (
	TypeFilenameRegex = "filename_regex"
	TypeMessageRegex  = "message_regex"
	TypeIsAlbum       = "is_album"

	// NewForAlbumToken 為 IS-ALBUM 規則的特殊路徑標記：為整組相冊自動建立專屬子目錄。
	NewForAlbumToken = "NEW-FOR-ALBUM"
)

// Rule 表示一條持久化於 routing_rules 表的自動歸檔規則。
type Rule struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Enabled      bool   `json:"enabled"`
	Priority     int    `json:"priority"`
	RuleType     string `json:"rule_type"`
	Pattern      string `json:"pattern"`
	TargetRemote string `json:"target_remote"`
	TargetPath   string `json:"target_path"`
	Extract      bool   `json:"extract"`
	KeepLocal    bool   `json:"keep_local"`
	Stream       bool   `json:"stream"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// MatchInput 為規則比對的待歸檔項目特徵。
type MatchInput struct {
	FileName           string
	MessageText        string
	IsAlbum            bool
	AlbumGroupName     string // 可選相冊名（用於 NEW-FOR-ALBUM）
}

// MatchResult 為命中規則後的目標覆寫結果。
type MatchResult struct {
	Rule         Rule   `json:"rule"`
	TargetRemote string `json:"target_remote"`
	TargetPath   string `json:"target_path"`
	Extract      bool   `json:"extract"`
	KeepLocal    bool   `json:"keep_local"`
	Stream       bool   `json:"stream"`
}

// Validate 檢查規則欄位合法性（含正則表達式預編譯校驗）。
func Validate(r Rule) error {
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("rules: 規則名稱不可為空")
	}
	p := strings.TrimSpace(r.Pattern)
	if p == "" {
		return errors.New("rules: 匹配條件不可為空")
	}
	switch r.RuleType {
	case TypeFilenameRegex, TypeMessageRegex:
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("rules: 正則表達式無效: %w", err)
		}
	case TypeIsAlbum:
		lp := strings.ToLower(p)
		if lp != "true" && lp != "false" {
			return errors.New("rules: is_album 規則的 pattern 僅接受 'true' 或 'false'")
		}
	default:
		return fmt.Errorf("rules: 不支援的規則類型 %q（支援 filename_regex / message_regex / is_album）", r.RuleType)
	}
	if strings.Contains(r.TargetPath, "..") {
		return errors.New("rules: 目標路徑不可包含 '..'")
	}
	return nil
}

// Evaluate 依序比對規則清單，回傳第一條命中的結果。
func Evaluate(list []Rule, in MatchInput) (*MatchResult, bool) {
	for _, r := range list {
		if !r.Enabled {
			continue
		}
		matched := false
		switch r.RuleType {
		case TypeFilenameRegex:
			if re, err := regexp.Compile(r.Pattern); err == nil && re.MatchString(in.FileName) {
				matched = true
			}
		case TypeMessageRegex:
			if re, err := regexp.Compile(r.Pattern); err == nil && re.MatchString(in.MessageText) {
				matched = true
			}
		case TypeIsAlbum:
			want := strings.EqualFold(strings.TrimSpace(r.Pattern), "true")
			matched = (in.IsAlbum == want)
		}
		if !matched {
			continue
		}
		destPath := strings.Trim(strings.TrimSpace(r.TargetPath), "/")
		if strings.EqualFold(destPath, NewForAlbumToken) {
			album := strings.TrimSpace(in.AlbumGroupName)
			if album == "" {
				album = strings.TrimSuffix(filepath.Base(in.FileName), filepath.Ext(in.FileName))
			}
			destPath = SanitizeSegment(album)
		}
		return &MatchResult{
			Rule:         r,
			TargetRemote: strings.TrimSpace(r.TargetRemote),
			TargetPath:   destPath,
			Extract:      r.Extract,
			KeepLocal:    r.KeepLocal,
			Stream:       r.Stream,
		}, true
	}
	return nil, false
}

// PresetDefinitions 回傳 5 大常用媒體類型的預設分類規則（影片／圖片／音訊／文件／壓縮包）。
func PresetDefinitions(targetRemote, basePath string) []Rule {
	join := func(sub string) string {
		bp := strings.Trim(strings.TrimSpace(basePath), "/")
		if bp == "" {
			return sub
		}
		return path.Join(bp, sub)
	}
	return []Rule{
		{
			Name: "預設-影片", Enabled: true, Priority: 10,
			RuleType: TypeFilenameRegex, Pattern: `(?i)\.(mp4|mkv|ts|avi|flv|mov|webm|wmv|rmvb|m2ts)$`,
			TargetRemote: targetRemote, TargetPath: join("影片"), KeepLocal: true,
		},
		{
			Name: "預設-圖片", Enabled: true, Priority: 20,
			RuleType: TypeFilenameRegex, Pattern: `(?i)\.(jpg|jpeg|png|gif|webp|bmp|avif|heic)$`,
			TargetRemote: targetRemote, TargetPath: join("圖片"), KeepLocal: true,
		},
		{
			Name: "預設-音訊", Enabled: true, Priority: 30,
			RuleType: TypeFilenameRegex, Pattern: `(?i)\.(mp3|flac|wav|aac|m4a|ogg|opus)$`,
			TargetRemote: targetRemote, TargetPath: join("音訊"), KeepLocal: true,
		},
		{
			Name: "預設-文件", Enabled: true, Priority: 40,
			RuleType: TypeFilenameRegex, Pattern: `(?i)\.(pdf|doc|docx|xls|xlsx|ppt|pptx|txt|md|csv|epub|mobi|azw3)$`,
			TargetRemote: targetRemote, TargetPath: join("文件"), KeepLocal: true,
		},
		{
			Name: "預設-壓縮包", Enabled: true, Priority: 50,
			RuleType: TypeFilenameRegex, Pattern: `(?i)\.(zip|rar|7z|tar|gz|bz2|xz)$`,
			TargetRemote: targetRemote, TargetPath: join("壓縮包"), Extract: true, KeepLocal: true,
		},
	}
}

// Service 提供 routing_rules 表的 CRUD 與規則匹配服務。
type Service struct {
	db *database.DB
}

func NewService(db *database.DB) *Service {
	return &Service{db: db}
}

func (s *Service) List(ctx context.Context) ([]Rule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, enabled, priority, rule_type, pattern, target_remote, target_path,
		extract, keep_local, stream, created_at, updated_at
		FROM routing_rules ORDER BY priority ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		var r Rule
		var en, ex, kl, st int
		if err := rows.Scan(&r.ID, &r.Name, &en, &r.Priority, &r.RuleType, &r.Pattern,
			&r.TargetRemote, &r.TargetPath, &ex, &kl, &st, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Enabled = en != 0
		r.Extract = ex != 0
		r.KeepLocal = kl != 0
		r.Stream = st != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) Create(ctx context.Context, r Rule) (Rule, error) {
	if err := Validate(r); err != nil {
		return Rule{}, err
	}
	if r.Priority <= 0 {
		r.Priority = 100
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `INSERT INTO routing_rules
		(name, enabled, priority, rule_type, pattern, target_remote, target_path, extract, keep_local, stream, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(r.Name), boolInt(r.Enabled), r.Priority, r.RuleType, strings.TrimSpace(r.Pattern),
		strings.TrimSpace(r.TargetRemote), strings.TrimSpace(r.TargetPath),
		boolInt(r.Extract), boolInt(r.KeepLocal), boolInt(r.Stream), now, now)
	if err != nil {
		return Rule{}, err
	}
	id, _ := res.LastInsertId()
	r.ID = id
	r.CreatedAt = now
	r.UpdatedAt = now
	return r, nil
}

func (s *Service) Update(ctx context.Context, id int64, r Rule) (Rule, error) {
	if err := Validate(r); err != nil {
		return Rule{}, err
	}
	if r.Priority <= 0 {
		r.Priority = 100
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `UPDATE routing_rules SET
		name=?, enabled=?, priority=?, rule_type=?, pattern=?, target_remote=?, target_path=?,
		extract=?, keep_local=?, stream=?, updated_at=? WHERE id=?`,
		strings.TrimSpace(r.Name), boolInt(r.Enabled), r.Priority, r.RuleType, strings.TrimSpace(r.Pattern),
		strings.TrimSpace(r.TargetRemote), strings.TrimSpace(r.TargetPath),
		boolInt(r.Extract), boolInt(r.KeepLocal), boolInt(r.Stream), now, id)
	if err != nil {
		return Rule{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Rule{}, sql.ErrNoRows
	}
	r.ID = id
	r.UpdatedAt = now
	return r, nil
}

func (s *Service) Toggle(ctx context.Context, id int64, enabled bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE routing_rules SET enabled=?, updated_at=? WHERE id=?`,
		boolInt(enabled), time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Service) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM routing_rules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ImportPresets 批次匯入預設 5 類媒體歸檔規則（單一事務原子寫入）。
func (s *Service) ImportPresets(ctx context.Context, targetRemote, basePath string) ([]Rule, error) {
	presets := PresetDefinitions(targetRemote, basePath)
	now := time.Now().UnixMilli()
	out := make([]Rule, 0, len(presets))
	err := s.db.WithTx(func(tx *sql.Tx) error {
		for _, r := range presets {
			res, err := tx.ExecContext(ctx, `INSERT INTO routing_rules
				(name, enabled, priority, rule_type, pattern, target_remote, target_path, extract, keep_local, stream, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.Name, boolInt(r.Enabled), r.Priority, r.RuleType, r.Pattern,
				strings.TrimSpace(r.TargetRemote), strings.TrimSpace(r.TargetPath),
				boolInt(r.Extract), boolInt(r.KeepLocal), boolInt(r.Stream), now, now)
			if err != nil {
				return err
			}
			r.ID, _ = res.LastInsertId()
			r.CreatedAt = now
			r.UpdatedAt = now
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// Match 從資料庫載入啟用規則並執行比對。
func (s *Service) Match(ctx context.Context, in MatchInput) (*MatchResult, bool, error) {
	list, err := s.List(ctx)
	if err != nil {
		return nil, false, err
	}
	res, ok := Evaluate(list, in)
	return res, ok, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
