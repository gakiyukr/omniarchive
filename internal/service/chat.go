// Package service 實作 Service Layer：CLI 與未來 Web API 共用的業務邏輯。
// 依架構決策「CLI 與 Web UI 完全共用 Service Layer」，本包不得依賴任何
// 命令列或 HTTP 概念。
package service

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	gotd "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// ChatService 處理聊天列表的同步與查詢（chats 表）。
type ChatService struct {
	mgr *telegram.Manager
	db  *database.DB
	log *slog.Logger
}

// NewChatService 建立聊天服務。
func NewChatService(mgr *telegram.Manager, db *database.DB, log *slog.Logger) *ChatService {
	return &ChatService{mgr: mgr, db: db, log: log}
}

// ChatInfo 為從 Telegram 同步得到的聊天摘要（寫入 chats 表前的傳遞結構）。
type ChatInfo struct {
	Type          telegram.PeerType
	ID            int64
	Title         string
	Username      string
	AccessHash    int64
	HasAccessHash bool
	Kind          string // broadcast|megagroup|basic_group|private
}

// ChatRow 為 chats 表查詢結果（供 CLI / API 展示）。
type ChatRow struct {
	PeerRef      string            `json:"peer_ref"`
	Type         telegram.PeerType `json:"type"`
	ID           int64             `json:"id"`
	Title        string            `json:"title"`
	Username     string            `json:"username"`
	Kind         string            `json:"kind"`
	LastSyncedAt int64             `json:"last_synced_at"`
}

// Sync 連線 Telegram 拉取全部 dialog 並 upsert 至 chats 表；回傳同步的聊天數。
// 一次事務批寫入；FloodWait 由 telegram.Manager 中間件處理。
func (s *ChatService) Sync(ctx context.Context) (int, error) {
	return s.SyncForAccount(ctx, 0)
}

// SyncForAccount 同步指定賬號的對話列表；accountID > 0 時同步將該賬號專屬的
// access_hash 寫入 account_chats，避免多賬號間互相覆寫導致 CHANNEL_INVALID。
func (s *ChatService) SyncForAccount(ctx context.Context, accountID int64) (int, error) {
	var infos []ChatInfo
	err := s.mgr.Run(ctx, func(ctx context.Context, client *gotd.Client, api *tg.Client) error {
		infos = make([]ChatInfo, 0, 64)
		return query.GetDialogs(api).BatchSize(100).ForEach(ctx, func(ctx context.Context, elem dialogs.Elem) error {
			if elem.Deleted() {
				return nil
			}
			if info, ok := chatInfoFromElem(elem); ok {
				infos = append(infos, info)
			}
			return nil
		})
	})
	if err != nil {
		return 0, fmt.Errorf("telegram: 拉取聊天列表失敗: %w", err)
	}
	if err := s.saveChatsForAccount(infos, accountID); err != nil {
		return 0, err
	}
	s.log.Info("聊天列表同步完成", "count", len(infos), "account_id", accountID)
	return len(infos), nil
}

// chatInfoFromElem 從 dialog 迭代元素解析聊天資訊；
// 非可歸類的 Peer（如已刪除實體）回傳 ok=false 直接跳過。
func chatInfoFromElem(elem dialogs.Elem) (ChatInfo, bool) {
	d, ok := elem.Dialog.(*tg.Dialog)
	if !ok {
		return ChatInfo{}, false
	}
	switch p := d.Peer.(type) {
	case *tg.PeerChannel:
		// 頻道與超級群組在 MTProto 中皆為 Channel，以 Megagroup 標記細分
		if c, ok := elem.Entities.Channel(p.ChannelID); ok {
			kind := "broadcast"
			if c.Megagroup {
				kind = "megagroup"
			}
			return ChatInfo{
				Type:          telegram.PeerChannel,
				ID:            c.ID,
				Title:         c.Title,
				Username:      c.Username,
				AccessHash:    c.AccessHash,
				HasAccessHash: true,
				Kind:          kind,
			}, true
		}
	case *tg.PeerChat:
		// 普通群組（basic group）：協議上無 access_hash
		if c, ok := elem.Entities.Chat(p.ChatID); ok {
			return ChatInfo{
				Type:  telegram.PeerChat,
				ID:    c.ID,
				Title: c.Title,
				Kind:  "basic_group",
			}, true
		}
	case *tg.PeerUser:
		if u, ok := elem.Entities.User(p.UserID); ok {
			return ChatInfo{
				Type:          telegram.PeerUser,
				ID:            u.ID,
				Title:         strings.TrimSpace(u.FirstName + " " + u.LastName),
				Username:      u.Username,
				AccessHash:    u.AccessHash,
				HasAccessHash: true,
				Kind:          "private",
			}, true
		}
	}
	return ChatInfo{}, false
}

// saveChats 以單一事務 upsert 全部聊天（單帳號兼容入口）。
func (s *ChatService) saveChats(infos []ChatInfo) error {
	return s.saveChatsForAccount(infos, 0)
}

// saveChatsForAccount 以單一事務 upsert 全部聊天；access_hash 缺失存 NULL（架構 v1.1 §5.1）。
// accountID > 0 時另寫入 account_chats 保存該賬號專屬 access_hash。
func (s *ChatService) saveChatsForAccount(infos []ChatInfo, accountID int64) error {
	now := time.Now().UnixMilli()
	err := s.db.WithTx(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`INSERT INTO chats
			(peer_type, peer_id, title, username, access_hash, chat_kind, last_synced_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(peer_type, peer_id) DO UPDATE SET
				title          = excluded.title,
				username       = excluded.username,
				access_hash    = COALESCE(excluded.access_hash, chats.access_hash),
				chat_kind      = excluded.chat_kind,
				last_synced_at = excluded.last_synced_at,
				updated_at     = excluded.updated_at`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		var accStmt *sql.Stmt
		if accountID > 0 {
			accStmt, err = tx.Prepare(`INSERT INTO account_chats
				(account_id, peer_type, peer_id, access_hash, updated_at)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(account_id, peer_type, peer_id) DO UPDATE SET
					access_hash = excluded.access_hash,
					updated_at  = excluded.updated_at`)
			if err != nil {
				return err
			}
			defer accStmt.Close()
		}

		for _, info := range infos {
			var hash sql.NullInt64
			if info.HasAccessHash {
				hash = sql.NullInt64{Int64: info.AccessHash, Valid: true}
			}
			// 綁定賬號同步時 access_hash 只寫 account_chats；全域 chats.access_hash
			// 保留給舊單賬號相容，不可被不同賬號的 hash 互相覆寫。
			globalHash := hash
			if accountID > 0 {
				globalHash = sql.NullInt64{}
			}
			if _, err := stmt.ExecContext(context.Background(),
				string(info.Type), info.ID, info.Title, info.Username,
				globalHash, info.Kind, now, now, now,
			); err != nil {
				return fmt.Errorf("upsert chat %s 失敗: %w", telegram.EncodePeerRef(info.Type, info.ID), err)
			}
			if accStmt != nil && info.HasAccessHash {
				if _, err := accStmt.ExecContext(context.Background(),
					accountID, string(info.Type), info.ID, info.AccessHash, now,
				); err != nil {
					return fmt.Errorf("upsert account_chat %s 失敗: %w", telegram.EncodePeerRef(info.Type, info.ID), err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("寫入聊天列表失敗: %w", err)
	}
	return nil
}

// List 查詢聊天列表；search 按標題/用戶名模糊過濾，kind 按 chat_kind 精確過濾（空 = 全部）。
func (s *ChatService) List(ctx context.Context, search, kind string) ([]ChatRow, error) {
	queryStr := `SELECT peer_type, peer_id, title, username, chat_kind, last_synced_at
		FROM chats
		WHERE (? = '' OR title LIKE '%' || ? || '%' OR COALESCE(username,'') LIKE '%' || ? || '%')
		  AND (? = '' OR chat_kind = ?)
		ORDER BY title COLLATE NOCASE`
	args := []any{search, search, search, kind, kind}

	rows, err := s.db.QueryContext(ctx, queryStr, args...)
	if err != nil {
		return nil, fmt.Errorf("查詢聊天列表失敗: %w", err)
	}
	defer rows.Close()

	var result []ChatRow
	for rows.Next() {
		var (
			r        ChatRow
			typeStr  string
			username sql.NullString
			kindNull sql.NullString
			synced   sql.NullInt64
		)
		if err := rows.Scan(&typeStr, &r.ID, &r.Title, &username, &kindNull, &synced); err != nil {
			return nil, fmt.Errorf("讀取聊天列失敗: %w", err)
		}
		r.Type = telegram.PeerType(typeStr)
		r.PeerRef = telegram.EncodePeerRef(r.Type, r.ID)
		r.Username = username.String
		r.Kind = kindNull.String
		r.LastSyncedAt = synced.Int64
		result = append(result, r)
	}
	return result, rows.Err()
}
