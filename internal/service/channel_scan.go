package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// DefaultChannelScanMediaKinds 為「圖片與視頻」的預設集合：
// 照片、影片、動圖（GIF，實為 MP4）與圓形影片都算，語音／貼圖／文件不算。
var DefaultChannelScanMediaKinds = []telegram.MediaKind{
	telegram.MediaPhoto,
	telegram.MediaVideo,
	telegram.MediaAnimation,
	telegram.MediaVideoNote,
}

// 掃描收集上限的預設值與硬上限：大頻道一次收集數萬則會讓任務建立與
// 後續下載難以管理，因此預設 10000，硬上限 200000。
const (
	ChannelScanDefaultMaxItems = 10000
	ChannelScanMaxMaxItems     = 200000
)

// channelRangeScanner 抽象頻道歷史掃描（*telegram.Manager 實作，便於單元測試注入）。
type channelRangeScanner interface {
	ScanChannelRange(ctx context.Context, peer telegram.PeerRef, opt telegram.ChannelScanOptions,
		onProgress func(scanned, collected int)) (*telegram.ChannelScanResult, error)
}

// ChannelScanService 掃描頻道歷史媒體並落庫，供建立下載任務。
type ChannelScanService struct {
	scan *ScanService // 重用 peer 解析與 access_hash 邏輯
	mgr  channelRangeScanner
	db   *database.DB
	log  *slog.Logger
}

// NewChannelScanService 建立頻道歷史掃描服務；accountID > 0 時使用該賬號的
// access_hash（與連結解析一致），0 代表舊單賬號／全域模式。
func NewChannelScanService(mgr *telegram.Manager, db *database.DB, log *slog.Logger, accountID int64) *ChannelScanService {
	if log == nil {
		log = slog.Default()
	}
	var scanner channelRangeScanner
	if mgr != nil {
		scanner = mgr
	}
	return newChannelScanService(NewScanServiceForAccount(accountID, mgr, db, log), scanner, db, log)
}

// newChannelScanService 供呼叫端注入既有的 ScanService 與掃描器（測試用）。
func newChannelScanService(scan *ScanService, scanner channelRangeScanner, db *database.DB, log *slog.Logger) *ChannelScanService {
	if log == nil {
		log = slog.Default()
	}
	return &ChannelScanService{scan: scan, mgr: scanner, db: db, log: log}
}

// ChannelScanRequest 描述一次頻道歷史掃描。
type ChannelScanRequest struct {
	// PeerInput 支援 @username、t.me/<頻道>、t.me/c/<id>、channel:<id>。
	PeerInput string
	// 終點三選一：SinceDate（含當天，UTC）、UntilID（含該則）、All（到最早）。
	SinceDate time.Time
	UntilID   int64
	All       bool
	// MediaKinds 為空時使用 DefaultChannelScanMediaKinds。
	MediaKinds []telegram.MediaKind
	// MaxItems 為 0 時使用預設值；超過硬上限會被夾住。
	MaxItems int
}

// ChannelScanOutcome 為掃描結果：媒體資訊已寫入 messages 表，這裡只回傳 ID 與統計。
type ChannelScanOutcome struct {
	Peer         telegram.PeerRef
	Title        string
	MessageIDs   []int64
	Scanned      int
	ReachedStart bool
	Truncated    bool
}

// ResolvePeer 將使用者輸入解析為可掃描的 peer（含 access_hash）。
func (s *ChannelScanService) ResolvePeer(ctx context.Context, input string) (telegram.PeerRef, string, error) {
	username, channelID, err := parseMonitorTargetInput(input)
	if err != nil {
		return telegram.PeerRef{}, "", err
	}
	var (
		peer  telegram.PeerRef
		title string
	)
	switch {
	case username != "":
		ref, name, rerr := s.scan.mgr.ResolveUsername(ctx, username)
		if rerr != nil {
			return telegram.PeerRef{}, "", rerr
		}
		peer, title = ref, name
		// 落 chats 表：下載階段需要 access_hash，且與連結解析保持一致的資料。
		if err := s.scan.upsertChat(peer, title, strings.TrimPrefix(username, "@"), ""); err != nil {
			return telegram.PeerRef{}, "", err
		}
	case channelID != 0:
		peer = telegram.PeerRef{Type: telegram.PeerChannel, ID: channelID}
		hash, ok, gerr := s.scan.chatAccessHash(ctx, peer)
		if gerr != nil {
			return telegram.PeerRef{}, "", gerr
		}
		if !ok {
			return telegram.PeerRef{}, "", fmt.Errorf(
				"telegram: 私有頻道 %s 不在聊天列表中（access_hash 未知；請先 chats sync，或改用公開連結）",
				peer.Ref())
		}
		peer.AccessHash = hash
		peer.HasAccessHash = true
	default:
		return telegram.PeerRef{}, "", errors.New("無法解析頻道目標")
	}
	return peer, title, nil
}

// Scan 執行頻道歷史掃描：解析 peer → 從最新往舊翻頁 → 落庫 messages → 回傳 ID 清單。
// onProgress 可為 nil，於每則訊息處理後回報（已檢視, 已收集）。
func (s *ChannelScanService) Scan(ctx context.Context, req ChannelScanRequest,
	onProgress func(scanned, collected int)) (*ChannelScanOutcome, error) {
	if strings.TrimSpace(req.PeerInput) == "" {
		return nil, errors.New("請輸入頻道連結、@username 或 channel:<id>")
	}
	// 終點必須明確指定：全量掃描在大頻道上會觸發 FloodWait，不能是預設行為。
	set := 0
	if !req.SinceDate.IsZero() {
		set++
	}
	if req.UntilID > 0 {
		set++
	}
	if req.All {
		set++
	}
	if set == 0 {
		return nil, errors.New("必須指定掃描終點：日期（since）、訊息 ID（until-id）或到最早（all）三選一")
	}
	if set > 1 {
		return nil, errors.New("掃描終點只能指定一種：日期 / 訊息 ID / 到最早")
	}
	if s.mgr == nil {
		return nil, errors.New("telegram: 未設定可用的 Telegram 連線")
	}

	peer, title, err := s.ResolvePeer(ctx, req.PeerInput)
	if err != nil {
		return nil, err
	}

	kinds := req.MediaKinds
	if len(kinds) == 0 {
		kinds = DefaultChannelScanMediaKinds
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = ChannelScanDefaultMaxItems
	}
	if maxItems > ChannelScanMaxMaxItems {
		maxItems = ChannelScanMaxMaxItems
	}

	res, err := s.mgr.ScanChannelRange(ctx, peer, telegram.ChannelScanOptions{
		SinceDate:  req.SinceDate,
		UntilID:    req.UntilID,
		MediaKinds: kinds,
		MaxItems:   maxItems,
	}, onProgress)
	if err != nil {
		return nil, err
	}

	if err := saveMessageRows(ctx, s.db, peer, res.Rows); err != nil {
		return nil, err
	}
	ids := make([]int64, len(res.Rows))
	for i, row := range res.Rows {
		ids[i] = row.MessageID
	}
	s.log.Info("頻道歷史掃描完成", "peer", peer.Ref(), "title", title,
		"scanned", res.Scanned, "collected", len(ids),
		"reached_start", res.ReachedStart, "truncated", res.Truncated)
	return &ChannelScanOutcome{
		Peer:         peer,
		Title:        title,
		MessageIDs:   ids,
		Scanned:      res.Scanned,
		ReachedStart: res.ReachedStart,
		Truncated:    res.Truncated,
	}, nil
}

// saveMessageRows 將掃描到的訊息 upsert 到 messages 表。
// 建立任務時 tasks.Create 會逐筆查此表取得媒體資訊，因此掃描結果必須先落庫。
func saveMessageRows(ctx context.Context, db *database.DB, peer telegram.PeerRef, rows []telegram.MessageRow) error {
	now := time.Now().UnixMilli()
	return db.WithTx(func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, mime_type, media_key, media_group_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(peer_type, peer_id, message_id) DO UPDATE SET
				date = excluded.date, text = excluded.text,
				media_type = excluded.media_type, file_name = excluded.file_name,
				file_size = excluded.file_size, mime_type = excluded.mime_type,
				media_key = excluded.media_key, media_group_id = excluded.media_group_id`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range rows {
			if _, err := stmt.ExecContext(ctx,
				string(peer.Type), peer.ID, r.MessageID, r.Date, r.Text,
				r.MediaType, r.FileName, r.FileSize, r.MimeType, r.MediaKey, r.MediaGroupID, now,
			); err != nil {
				return err
			}
		}
		return nil
	})
}
