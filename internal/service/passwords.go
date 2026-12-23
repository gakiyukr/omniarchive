package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/tasks"
)

// ErrPasswordNotFound 表示密碼記錄不存在。
var ErrPasswordNotFound = errors.New("密碼記錄不存在")

// PasswordService 管理壓縮包密碼庫。
//
// 落庫一律以 AES-256-GCM 靜態加密（master.key 派生）；已認證管理介面列表查詢會
// 即時解密回傳明文密碼，方便使用者辨識與選用各條壓縮包密碼。
type PasswordService struct {
	db  *database.DB
	key [crypt.KeySize]byte
	log *slog.Logger
}

// NewPasswordService 建立密碼庫服務。
func NewPasswordService(db *database.DB, key [crypt.KeySize]byte, log *slog.Logger) *PasswordService {
	return &PasswordService{db: db, key: key, log: log}
}

// PasswordRow 為密碼庫列表項（含已認證管理員可見之明文密碼）。
type PasswordRow struct {
	ID           int64  `json:"id"`
	Label        string `json:"label"`
	Password     string `json:"password"`
	LastUsedAt   int64  `json:"last_used_at"`
	SuccessCount int    `json:"success_count"`
	CreatedAt    int64  `json:"created_at"`
}

// Add 新增密碼（明文即刻加密入庫，不落日誌）。
func (s *PasswordService) Add(ctx context.Context, label, password string) (int64, error) {
	if password == "" {
		return 0, errors.New("密碼不可為空")
	}
	if label == "" {
		label = time.Now().Format("2006-01-02 15:04")
	}
	sealed, err := crypt.Encrypt(s.key, []byte(password))
	if err != nil {
		return 0, fmt.Errorf("密碼加密失敗: %w", err)
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `INSERT INTO passwords
		(label, ciphertext, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		label, sealed, now, now)
	if err != nil {
		return 0, fmt.Errorf("寫入密碼庫失敗: %w", err)
	}
	return res.LastInsertId()
}

// List 列出密碼庫（即時解密回傳明文供管理介面辨識與選用；資料庫仍維持 AES-GCM 靜態加密）。
func (s *PasswordService) List(ctx context.Context) ([]PasswordRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, label, ciphertext, COALESCE(last_used_at,0), success_count, created_at
		FROM passwords ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查詢密碼庫失敗: %w", err)
	}
	defer rows.Close()

	var result []PasswordRow
	for rows.Next() {
		var r PasswordRow
		var sealed []byte
		if err := rows.Scan(&r.ID, &r.Label, &sealed, &r.LastUsedAt, &r.SuccessCount, &r.CreatedAt); err != nil {
			return nil, err
		}
		if len(sealed) > 0 {
			plain, derr := crypt.Decrypt(s.key, sealed)
			if derr != nil {
				if s.log != nil {
					s.log.Warn("解密密碼庫條目失敗", "password_id", r.ID, "error", derr)
				}
			} else {
				r.Password = string(plain)
			}
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// Delete 移除密碼記錄。
func (s *PasswordService) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM passwords WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("刪除密碼失敗: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrPasswordNotFound
	}
	return nil
}

// PasswordCandidates 依 id 清單依序取回解密後的密碼（解壓密碼候選迭代用）；
// 記錄不存在時跳過。實現 tasks.PasswordProvider 接口。
func (s *PasswordService) PasswordCandidates(ctx context.Context, ids []int64) ([]tasks.PasswordCandidate, error) {
	var out []tasks.PasswordCandidate
	for _, id := range ids {
		var (
			sealed []byte
			label  string
		)
		err := s.db.QueryRowContext(ctx,
			"SELECT label, ciphertext FROM passwords WHERE id = ?", id).Scan(&label, &sealed)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("讀取密碼記錄 %d 失敗: %w", id, err)
		}
		plain, err := crypt.Decrypt(s.key, sealed)
		if err != nil {
			return nil, fmt.Errorf("解密密碼記錄 %d 失敗（master.key 是否一致？）: %w", id, err)
		}
		out = append(out, tasks.PasswordCandidate{ID: id, Password: string(plain)})
	}
	return out, nil
}

// MarkPasswordSuccess 記錄密碼使用成功（僅統計與時間戳，不涉及明文）。
func (s *PasswordService) MarkPasswordSuccess(ctx context.Context, id int64) {
	_, err := s.db.ExecContext(ctx, `UPDATE passwords SET
		last_used_at = ?, success_count = success_count + 1, updated_at = ? WHERE id = ?`,
		time.Now().UnixMilli(), time.Now().UnixMilli(), id)
	if err != nil {
		s.log.Warn("更新密碼使用統計失敗", "password_id", id, "error", err)
	}
}
