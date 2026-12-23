package service

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// scanTelegram 抽象 ScanService 所需的 MTProto 操作（*telegram.Manager 實作，
// 便於單元測試注入 stub）。
type scanTelegram interface {
	ResolveUsername(ctx context.Context, username string) (telegram.PeerRef, string, error)
	FetchMessage(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error)
	FetchDiscussion(ctx context.Context, channel telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error)
	ScanComments(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error)
	ProbeAlbumMessages(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error)
	ResolveChannelIDs(ctx context.Context, channelIDs []int64) ([]*tg.Channel, error)
}

// ScanService 處理 t.me 連結解析與評論區掃描，結果寫入 messages 表。
//
// accountID 為執行掃描的賬號卡片 ID（0 = 舊單賬號/全域模式）；非 0 時所有
// access_hash 讀寫都以該賬號的 account_chats 為準，不與其他賬號或全域混用。
type ScanService struct {
	mgr       scanTelegram
	db        *database.DB
	log       *slog.Logger
	accountID int64
}

// NewScanService 建立掃描服務（舊單賬號/全域 access_hash 模式）。
func NewScanService(mgr *telegram.Manager, db *database.DB, log *slog.Logger) *ScanService {
	return NewScanServiceForAccount(0, mgr, db, log)
}

// NewScanServiceForAccount 建立綁定特定賬號卡片的掃描服務。
func NewScanServiceForAccount(accountID int64, mgr *telegram.Manager, db *database.DB, log *slog.Logger) *ScanService {
	var tgMgr scanTelegram
	if mgr != nil {
		tgMgr = mgr
	}
	if log == nil {
		log = slog.Default()
	}
	return &ScanService{mgr: tgMgr, db: db, log: log, accountID: accountID}
}

// ScanResult 為 t.me 連結與評論區掃描的輸出統計。
type ScanResult struct {
	Total     int            `json:"total"`
	WithMedia int            `json:"with_media"`
	ByKind    map[string]int `json:"by_kind"`
	MaxMsgID  int64          `json:"max_msg_id"`
	MediaIDs  []int64        `json:"media_ids"` // 含媒體的訊息 ID，供建立任務（空為 []）
}

// chatAccessHash 讀取當前掃描賬號的 access_hash：
//   - accountID > 0：只讀 account_chats（access_hash 綁定個別帳號，混用
//     其他帳號或全域值會造成 CHANNEL_INVALID）；缺紀錄時對公開/已加入
//     頻道以當前帳號重新解析並寫回 account_chats。
//   - accountID == 0：舊單賬號模式讀全域 chats 表。
func (s *ScanService) chatAccessHash(ctx context.Context, peer telegram.PeerRef) (int64, bool, error) {
	if s.accountID > 0 {
		var hash sql.NullInt64
		err := s.db.QueryRowContext(ctx,
			"SELECT access_hash FROM account_chats WHERE account_id = ? AND peer_type = ? AND peer_id = ?",
			s.accountID, string(peer.Type), peer.ID).Scan(&hash)
		if err == nil && hash.Valid && hash.Int64 != 0 {
			return hash.Int64, true, nil
		}
		if err != nil && err != sql.ErrNoRows {
			return 0, false, err
		}
		// 缺專屬 hash：以當前賬號反查（僅頻道型可反查），不可回退全域值
		if peer.Type == telegram.PeerChannel && s.mgr != nil {
			chs, rerr := s.mgr.ResolveChannelIDs(ctx, []int64{peer.ID})
			if rerr != nil {
				return 0, false, fmt.Errorf("無法以賬號 #%d 解析 %s 的 access_hash（請先同步該賬號聊天列表）: %w",
					s.accountID, peer.Ref(), rerr)
			}
			for _, c := range chs {
				if c == nil || c.ID != peer.ID || c.AccessHash == 0 {
					continue
				}
				kind := "broadcast"
				if c.Megagroup {
					kind = "megagroup"
				}
				resolved := telegram.PeerRef{Type: peer.Type, ID: peer.ID, AccessHash: c.AccessHash, HasAccessHash: true}
				if uerr := s.upsertChat(resolved, c.Title, c.Username, kind); uerr != nil {
					return 0, false, uerr
				}
				return c.AccessHash, true, nil
			}
		}
		return 0, false, fmt.Errorf("peer %s 缺少賬號 #%d 的 access_hash（請先同步該賬號聊天列表）",
			peer.Ref(), s.accountID)
	}

	var hash sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT access_hash FROM chats WHERE peer_type = ? AND peer_id = ?",
		string(peer.Type), peer.ID).Scan(&hash)
	if err == sql.ErrNoRows {
		return 0, false, fmt.Errorf("peer %s 不在聊天列表中（請先執行 chats sync）", peer.Ref())
	}
	if err != nil {
		return 0, false, err
	}
	return hash.Int64, hash.Valid, nil
}

// ── t.me 連結解析與評論區掃描 ──
