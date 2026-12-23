package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// HelperBotRow 為回傳給前端的 Helper Bot 視圖（絕不回傳明文 Token）。
type HelperBotRow struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Username   string `json:"username"`
	Enabled    bool   `json:"enabled"`
	LastUsedAt int64  `json:"last_used_at"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// HelperBotService 管理中轉加速用 Helper Bot 池（Token 以 master.key AES-GCM 加密落庫）。
type HelperBotService struct {
	db   *database.DB
	key  [crypt.KeySize]byte
	http *http.Client
}

func NewHelperBotService(db *database.DB, key [crypt.KeySize]byte) *HelperBotService {
	return &HelperBotService{
		db:   db,
		key:  key,
		http: &http.Client{Timeout: 12 * time.Second},
	}
}

func (s *HelperBotService) List(ctx context.Context) ([]HelperBotRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, username, enabled, last_used_at, created_at, updated_at
		FROM helper_bots ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HelperBotRow{}
	for rows.Next() {
		var r HelperBotRow
		var en int
		if err := rows.Scan(&r.ID, &r.Name, &r.Username, &en, &r.LastUsedAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Enabled = en != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// Create 加密儲存新的 Helper Bot，並可選即時驗證 Bot Token 取得 username。
func (s *HelperBotService) Create(ctx context.Context, name, token string, verify bool) (HelperBotRow, error) {
	name = strings.TrimSpace(name)
	token = strings.TrimSpace(token)
	if token == "" || !strings.Contains(token, ":") {
		return HelperBotRow{}, errors.New("請輸入有效的 Telegram Bot Token（格式：<id>:<secret>）")
	}
	var username string
	if verify {
		u, err := s.verifyToken(ctx, token)
		if err != nil {
			return HelperBotRow{}, err
		}
		username = u
	}
	if name == "" {
		if username != "" {
			name = "@" + username
		} else {
			name = "HelperBot"
		}
	}
	enc, err := crypt.Encrypt(s.key, []byte(token))
	if err != nil {
		return HelperBotRow{}, err
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `INSERT INTO helper_bots
		(name, token_enc, username, enabled, last_used_at, created_at, updated_at)
		VALUES (?, ?, ?, 1, 0, ?, ?)`,
		name, enc, username, now, now)
	if err != nil {
		return HelperBotRow{}, err
	}
	id, _ := res.LastInsertId()
	return HelperBotRow{
		ID: id, Name: name, Username: username, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *HelperBotService) Toggle(ctx context.Context, id int64, enabled bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE helper_bots SET enabled=?, updated_at=? WHERE id=?`,
		boolInt(enabled), time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *HelperBotService) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM helper_bots WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Test 呼叫 Telegram Bot API getMe 驗證指定 Helper Bot 是否有效並回填 username。
func (s *HelperBotService) Test(ctx context.Context, id int64) (string, error) {
	var enc []byte
	if err := s.db.QueryRowContext(ctx, `SELECT token_enc FROM helper_bots WHERE id=?`, id).Scan(&enc); err != nil {
		return "", err
	}
	plain, err := crypt.Decrypt(s.key, enc)
	if err != nil {
		return "", err
	}
	username, err := s.verifyToken(ctx, string(plain))
	if err != nil {
		return "", err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE helper_bots SET username=?, updated_at=? WHERE id=?`,
		username, time.Now().UnixMilli(), id)
	return username, nil
}

func (s *HelperBotService) verifyToken(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://api.telegram.org/bot%s/getMe", token), nil)
	if err != nil {
		return "", err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("連線 Telegram Bot API 失敗: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if !body.OK {
		return "", fmt.Errorf("Bot Token 無效：%s", body.Description)
	}
	return body.Result.Username, nil
}

// RelayOptions 從 settings 表與 helper_bots 表組裝最新的中轉加速參數（免重啟生效）。
func (s *HelperBotService) RelayOptions(ctx context.Context) telegram.RelayOptions {
	readStr := func(key string) string {
		var raw string
		if err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
			return ""
		}
		var str string
		if json.Unmarshal([]byte(raw), &str) == nil {
			return strings.TrimSpace(str)
		}
		return strings.TrimSpace(raw)
	}
	var opt telegram.RelayOptions
	if chStr := readStr("relay.channel_id"); chStr != "" {
		// 容許使用者輸入 -1001234567890 或純 1234567890
		chStr = strings.TrimPrefix(chStr, "-100")
		chStr = strings.TrimPrefix(chStr, "channel:")
		if id, err := strconv.ParseInt(chStr, 10, 64); err == nil && id > 0 {
			opt.ChannelID = id
		}
	}
	if minStr := readStr("relay.min_size_mb"); minStr != "" {
		if mb, err := strconv.ParseInt(minStr, 10, 64); err == nil && mb > 0 {
			opt.MinSizeBytes = mb << 20
		}
	}
	if strings.EqualFold(readStr("relay.keep_messages"), "true") {
		opt.KeepMessages = true
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, name, token_enc FROM helper_bots WHERE enabled=1 ORDER BY id ASC`)
	if err != nil {
		return opt
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		var enc []byte
		if err := rows.Scan(&id, &name, &enc); err != nil {
			continue
		}
		plain, err := crypt.Decrypt(s.key, enc)
		if err != nil {
			continue
		}
		opt.Bots = append(opt.Bots, telegram.RelayBotSpec{
			ID: id, Name: name, Token: string(plain),
		})
	}
	return opt
}
