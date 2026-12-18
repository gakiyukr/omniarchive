package service

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/tg-archive/internal/config"
	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/database"
	"github.com/gakiyukr/tg-archive/internal/telegram"
)

// ErrAccountNotFound 表示賬號卡片不存在。
var ErrAccountNotFound = errors.New("賬號不存在")

// Account 為賬號卡片視圖（session 檔路徑不對外暴露）。
type Account struct {
	ID       int64  `json:"id"`
	Label    string `json:"label"`
	Phone    string `json:"phone,omitempty"`
	UserID   int64  `json:"tg_user_id"`
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
	Enabled  bool   `json:"enabled"`
	// HasOwnCredentials 表示賬號單獨設置了 API ID/Hash（否則共用全局憑證）。
	HasOwnCredentials bool  `json:"has_own_credentials"`
	LastUsedAt        int64 `json:"last_used_at"`
	CreatedAt         int64 `json:"created_at"`
}

// accountRow 為含 session 路徑的內部記錄。
type accountRow struct {
	Account
	SessionPath string
	APIID       sql.NullInt64
	APIHashEnc  sql.NullString
}

// CreateAccountParams 為建卡參數（登入/匯入成功後由呼叫方提供 session 資料）。
type CreateAccountParams struct {
	Data     session.Data // gotd session（auth key + DC + UserID）
	Phone    string
	Name     string
	Username string
}

// AccountService 管理多個 Telegram 賬號卡片：
// 每張卡對應一份獨立加密 session（<sessions_dir>/<id>.enc），可單獨配置
// API 憑證、啟停與移除；啟用賬號組成下載分流的輪詢池。
type AccountService struct {
	db          *database.DB
	key         [crypt.KeySize]byte
	sessionsDir string // <data_dir>/sessions
	creds       *CredentialStore
	baseCfg     config.TelegramConfig // Device 設定來源（API 憑證按賬號解析）
	log         *slog.Logger
}

// NewAccountService 建立賬號服務。sessionsDir 為 session 檔根目錄
// （由 cfg.Paths.AccountSessions 派生）；creds 為全局憑證（賬號未單獨設置時回退）。
func NewAccountService(db *database.DB, key [crypt.KeySize]byte, sessionsDir string,
	creds *CredentialStore, tgCfg config.TelegramConfig, log *slog.Logger) *AccountService {
	return &AccountService{
		db: db, key: key, sessionsDir: sessionsDir,
		creds: creds, baseCfg: tgCfg, log: log,
	}
}

// MigrateLegacySession 將舊單賬號的 session.enc 遷移為第一張賬號卡片。
// 冪等：accounts 已有記錄或 legacy session 不存在時不做任何事；
// 原檔保留（不刪除），作為回退。
func (s *AccountService) MigrateLegacySession(ctx context.Context, legacyPath string) error {
	var migrated string
	if err := s.db.QueryRowContext(ctx,
		"SELECT value FROM settings WHERE key = 'legacy_session_migrated'").Scan(&migrated); err == nil && migrated != "" {
		return nil // 曾執行過遷移（即使原卡已刪除亦不復活殭屍卡）
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&n); err != nil {
		return fmt.Errorf("檢查賬號表失敗: %w", err)
	}
	if n > 0 {
		return nil // 已有卡片：無需遷移
	}
	if _, err := os.Stat(legacyPath); err != nil {
		return nil // 無舊 session：未登入過，正常
	}
	data, err := telegram.LoadSessionData(telegram.NewEncryptedStorage(legacyPath, s.key))
	if err != nil {
		return fmt.Errorf("讀取舊 session 失敗: %w", err)
	}
	acc, err := s.create(ctx, CreateAccountParams{Data: data}, true)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES ('legacy_session_migrated', '1', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		now)
	s.log.Info("舊 session 已遷移為賬號卡片", "account_id", acc.ID, "user_id", acc.UserID)
	return nil
}

// Create 建立賬號卡片：先插行取得 ID，再將 session 寫入
// <sessions_dir>/<id>.enc（寫檔失敗即刪行回滾）。
func (s *AccountService) Create(ctx context.Context, p CreateAccountParams) (*Account, error) {
	return s.create(ctx, p, false)
}

func (s *AccountService) create(ctx context.Context, p CreateAccountParams, allowZeroUserID bool) (*Account, error) {
	if len(p.Data.AuthKey) == 0 {
		return nil, errors.New("session 資料缺少 AuthKey，無法建卡")
	}
	userID := p.Data.UserID
	if !allowZeroUserID && userID == 0 {
		return nil, errors.New("session 資料缺少 UserID，無法建卡")
	}
	if err := os.MkdirAll(s.sessionsDir, 0o700); err != nil {
		return nil, fmt.Errorf("建立 sessions 目錄失敗: %w", err)
	}

	label := strings.TrimSpace(p.Name)
	if label == "" {
		label = strings.TrimSpace(p.Phone)
	}
	if label == "" {
		if userID != 0 {
			label = fmt.Sprintf("帳號 %d", userID)
		} else {
			label = "舊版主帳號"
		}
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `INSERT INTO accounts
		(label, phone, tg_user_id, name, username, session_path, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, '', 1, ?, ?)`,
		label, p.Phone, userID, p.Name, p.Username, now, now)
	if err != nil {
		return nil, fmt.Errorf("寫入賬號卡片失敗: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	sessionPath := filepath.Join(s.sessionsDir, fmt.Sprintf("%d.enc", id))
	if err := telegram.SaveSessionData(
		telegram.NewEncryptedStorage(sessionPath, s.key), p.Data); err != nil {
		_, _ = s.db.ExecContext(ctx, "DELETE FROM accounts WHERE id = ?", id)
		return nil, fmt.Errorf("寫入賬號 session 失敗: %w", err)
	}
	if _, err := s.db.ExecContext(ctx,
		"UPDATE accounts SET session_path = ?, updated_at = ? WHERE id = ?",
		sessionPath, time.Now().UnixMilli(), id); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get 讀單張卡片；不存在回 ErrAccountNotFound。
func (s *AccountService) Get(ctx context.Context, id int64) (*Account, error) {
	row, err := s.queryRow(ctx, "WHERE id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAccountNotFound
	}
	return &row.Account, err
}

// List 回傳全部卡片（建卡時間升冪：第一張為主賬號）。
func (s *AccountService) List(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, accountSelect+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var r accountRow
		if err := scanAccount(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r.Account)
	}
	return out, rows.Err()
}

// EnabledAccounts 回傳啟用中的卡片（分流池成員；內部含 session 路徑）。
func (s *AccountService) EnabledAccounts(ctx context.Context) ([]accountRow, error) {
	rows, err := s.db.QueryContext(ctx, accountSelect+` WHERE enabled = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []accountRow
	for rows.Next() {
		var r accountRow
		if err := scanAccount(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetEnabled 啟用/停用卡片（停用僅退出分流池，session 與資料保留）。
func (s *AccountService) SetEnabled(ctx context.Context, id int64, enabled bool) error {
	res, err := s.db.ExecContext(ctx,
		"UPDATE accounts SET enabled = ?, updated_at = ? WHERE id = ?",
		enabledToDb(enabled), time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	return ensureAccountRow(res)
}

// Remove 登出並移除卡片：盡力撤銷伺服器端授權（失敗不阻擋）、
// 刪除本地 session 檔與賬號記錄。
func (s *AccountService) Remove(ctx context.Context, id int64) error {
	row, err := s.queryRow(ctx, "WHERE id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAccountNotFound
	}
	if err != nil {
		return err
	}

	// 盡力登出（session 可能已失效；10 秒逾時不阻擋刪除）
	if mgr, merr := s.ManagerFor(ctx, row); merr == nil {
		logoutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		authSvc := NewAuthService(mgr, mgr.Storage(), s.log)
		if lerr := authSvc.Logout(logoutCtx); lerr != nil {
			s.log.Warn("賬號登出未成功（仍將移除卡片）", "account_id", id, "error", lerr)
		}
		cancel()
	} else {
		s.log.Warn("賬號憑證缺失，跳過伺服器端登出", "account_id", id, "error", merr)
	}

	return s.deleteLocalAccount(ctx, row)
}

// RemoveLocal 僅刪除本地 session 檔與賬號記錄（不發起遠端登出），
// 適用於導入驗證失敗時的回滾清理。
func (s *AccountService) RemoveLocal(ctx context.Context, id int64) error {
	row, err := s.queryRow(ctx, "WHERE id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAccountNotFound
	}
	if err != nil {
		return err
	}
	return s.deleteLocalAccount(ctx, row)
}

func (s *AccountService) deleteLocalAccount(ctx context.Context, row accountRow) error {
	if err := os.Remove(row.SessionPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("刪除 session 檔失敗: %w", err)
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM accounts WHERE id = ?", row.ID)
	if err != nil {
		return err
	}
	return ensureAccountRow(res)
}

// SetCredentials 設置賬號級 API 憑證；apiHash 空時清除（回退共用全局憑證）。
// API Hash 以 AES-GCM 加密落庫（與全局 settings 表同格式）。
func (s *AccountService) SetCredentials(ctx context.Context, id int64, apiID int, apiHash string) error {
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	var apiIDVal sql.NullInt64
	var encVal sql.NullString
	if strings.TrimSpace(apiHash) != "" {
		if apiID <= 0 {
			return errors.New("API ID 需為正整數")
		}
		sealed, err := crypt.Encrypt(s.key, []byte(apiHash))
		if err != nil {
			return fmt.Errorf("API Hash 加密失敗: %w", err)
		}
		apiIDVal = sql.NullInt64{Int64: int64(apiID), Valid: true}
		encVal = sql.NullString{String: base64.StdEncoding.EncodeToString(sealed), Valid: true}
	}
	_, err := s.db.ExecContext(ctx,
		"UPDATE accounts SET api_id = ?, api_hash_enc = ?, updated_at = ? WHERE id = ?",
		apiIDVal, encVal, time.Now().UnixMilli(), id)
	return err
}

// ManagerFor 為指定卡片構建 MTProto Manager（賬號憑證優先，回退全局；
// Device 設定沿用啟動配置）。憑證完全缺失時回錯。
func (s *AccountService) ManagerFor(ctx context.Context, row accountRow) (*telegram.Manager, error) {
	creds, err := s.credentialsFor(ctx, row)
	if err != nil {
		return nil, err
	}
	cfg := s.baseCfg
	cfg.APIID = creds.APIID
	cfg.APIHash = creds.APIHash
	return telegram.NewManager(cfg, row.SessionPath, s.key, s.log)
}

// UpdateProfile 回填賬號顯示資訊（tdata 匯入驗證後呼叫）；
// name 非空時同步更新 label（顯示名）。
func (s *AccountService) UpdateProfile(ctx context.Context, id int64, userID int64, name, username string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		name = fmt.Sprintf("帳號 %d", userID)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET
		tg_user_id = ?, name = ?, username = ?,
		label = COALESCE(NULLIF(?, ''), label),
		updated_at = ?
		WHERE id = ?`,
		userID, name, username, name, time.Now().UnixMilli(), id)
	return err
}

// ManagerByID 為指定賬號構建 Manager（含停用檢查；憑證解析同 ManagerFor）。
func (s *AccountService) ManagerByID(ctx context.Context, id int64) (*telegram.Manager, error) {
	row, err := s.queryRow(ctx, "WHERE id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	if !row.Enabled {
		return nil, errors.New("賬號已停用，無法執行此操作")
	}
	return s.ManagerFor(ctx, row)
}

// PrimaryManager 回傳第一張啟用卡片的 Manager（連結解析、評論區掃描、
// 聊天同步等「當前賬號」操作使用）。無任何啟用卡片時回傳 (nil, nil)，
// 呼叫方回退舊的單 session 路徑。
func (s *AccountService) PrimaryManager(ctx context.Context) (*telegram.Manager, error) {
	_, mgr, err := s.PrimaryManagerWithID(ctx)
	return mgr, err
}

// PrimaryManagerWithID 同 PrimaryManager，另回傳所選賬號卡片 ID（無卡片
// 時為 0）。呼叫方需要讀寫該賬號專屬 access_hash（account_chats）時使用。
func (s *AccountService) PrimaryManagerWithID(ctx context.Context) (int64, *telegram.Manager, error) {
	accs, err := s.EnabledAccounts(ctx)
	if err != nil || len(accs) == 0 {
		return 0, nil, err
	}
	mgr, err := s.ManagerFor(ctx, accs[0])
	if err != nil {
		return 0, nil, err
	}
	return accs[0].ID, mgr, nil
}

// CountEnabled 回傳啟用卡片數（UI 狀態顯示用）。
func (s *AccountService) CountEnabled(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM accounts WHERE enabled = 1").Scan(&n)
	return n, err
}

// MarkUsed 更新卡片最近使用時間（分流選擇後；失敗僅影響統計）。
func (s *AccountService) MarkUsed(ctx context.Context, id int64) {
	_, _ = s.db.ExecContext(ctx,
		"UPDATE accounts SET last_used_at = ?, updated_at = ? WHERE id = ?",
		time.Now().UnixMilli(), time.Now().UnixMilli(), id)
}

// credentialsFor 解析卡片憑證：賬號級設置優先，回退全局 CredentialStore。
func (s *AccountService) credentialsFor(ctx context.Context, row accountRow) (TelegramCredentials, error) {
	if row.APIID.Valid && row.APIHashEnc.Valid && row.APIHashEnc.String != "" {
		raw, err := base64.StdEncoding.DecodeString(row.APIHashEnc.String)
		if err != nil {
			return TelegramCredentials{}, fmt.Errorf("賬號 API Hash 解碼失敗: %w", err)
		}
		plain, err := crypt.Decrypt(s.key, raw)
		if err != nil {
			return TelegramCredentials{}, fmt.Errorf("賬號 API Hash 解密失敗: %w", err)
		}
		return TelegramCredentials{
			APIID:   int(row.APIID.Int64),
			APIHash: string(plain),
			Source:  "account",
		}, nil
	}
	if s.creds == nil {
		return TelegramCredentials{}, ErrCredentialsNotSet
	}
	return s.creds.GetTelegramCredentials(ctx)
}

// ── 查詢輔助 ──

const accountSelect = `SELECT id, label, COALESCE(phone,''), COALESCE(tg_user_id,0),
	COALESCE(name,''), COALESCE(username,''), COALESCE(session_path,''), enabled,
	api_id, api_hash_enc, COALESCE(last_used_at,0), created_at
	FROM accounts `

func (s *AccountService) queryRow(ctx context.Context, cond string, args ...any) (accountRow, error) {
	var r accountRow
	err := s.db.QueryRowContext(ctx, accountSelect+cond, args...).
		Scan(&r.ID, &r.Label, &r.Phone, &r.UserID, &r.Name, &r.Username,
			&r.SessionPath, &r.Enabled, &r.APIID, &r.APIHashEnc, &r.LastUsedAt, &r.CreatedAt)
	fillDerived(&r)
	return r, err
}

func scanAccount(rows *sql.Rows, r *accountRow) error {
	err := rows.Scan(&r.ID, &r.Label, &r.Phone, &r.UserID, &r.Name, &r.Username,
		&r.SessionPath, &r.Enabled, &r.APIID, &r.APIHashEnc, &r.LastUsedAt, &r.CreatedAt)
	if err != nil {
		return err
	}
	fillDerived(r)
	return nil
}

// fillDerived 由原始欄位推導視圖欄位（是否設置了賬號級憑證）。
func fillDerived(r *accountRow) {
	r.HasOwnCredentials = r.APIID.Valid && r.APIHashEnc.Valid && r.APIHashEnc.String != ""
}

func ensureAccountRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAccountNotFound
	}
	return nil
}

func enabledToDb(b bool) int {
	if b {
		return 1
	}
	return 0
}
