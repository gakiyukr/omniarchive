package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// ── t.me 連結解析與評論區掃描 ──

// LinkScanResult 為連結解析結果（resolve-link 端點回應）。
type LinkScanResult struct {
	PeerRef   string `json:"peer_ref"`
	MessageID int64  `json:"message_id"`
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	FileName  string `json:"file_name,omitempty"`
	FileSize  int64  `json:"file_size,omitempty"`
	MediaKey  string `json:"media_key,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
	// Discussion 指向評論區（討論群 peer_ref + 錨點帖）；無評論區為 nil
	Discussion *LinkDiscussion `json:"discussion,omitempty"`
	// Forwarded 為轉發溯源（fwd_from 提取）：原頻道 / 原用戶與原消息 ID。
	// 僅供展示與反查入口，不參與下載。
	Forwarded *ForwardedInfo `json:"forwarded,omitempty"`
	// AlbumIDs 為相冊組全部消息 ID（含自身，升冪）。消息屬於相冊組
	// （grouped_id 非零）時探測填入；非相冊消息為 nil。
	AlbumIDs []int64 `json:"album_ids,omitempty"`
}

// ForwardedInfo 為轉發溯源資訊（messageFwdHeader 提取）。
type ForwardedInfo struct {
	ChannelID   int64  `json:"channel_id,omitempty"`   // 原頻道 ID（頻道來源時）
	ChannelPost int64  `json:"channel_post,omitempty"` // 原頻道消息 ID
	ChatID      int64  `json:"chat_id,omitempty"`      // 原普通群組 ID（PeerChat 來源時）
	UserID      int64  `json:"user_id,omitempty"`      // 原用戶 ID（用戶來源時）
	FromName    string `json:"from_name,omitempty"`    // 隱私保護時的來源名稱
	Title       string `json:"title,omitempty"`        // 來源聊天標題（已同步或反查取得）
	Username    string `json:"username,omitempty"`     // 來源 @username（不含 @）
}

// OriginalMessage 為反查到的原始消息分析結果。
type OriginalMessage struct {
	Found     bool    `json:"found"`
	PeerRef   string  `json:"peer_ref,omitempty"`
	MessageID int64   `json:"message_id,omitempty"`
	Title     string  `json:"title,omitempty"`
	Username  string  `json:"username,omitempty"`
	Text      string  `json:"text,omitempty"`
	MediaType string  `json:"media_type,omitempty"`
	FileName  string  `json:"file_name,omitempty"`
	FileSize  int64   `json:"file_size,omitempty"`
	AlbumIDs  []int64 `json:"album_ids,omitempty"` // 原消息屬相冊組時的整組 ID
	Note      string  `json:"note,omitempty"`      // 未找到或無法反查時的原因
}

// ForwardInspection 為轉發消息反查結果（inspect-forward 端點回應）。
// Comments 的媒體已落庫到討論群名下，可直接以 media_ids 建任務。
type ForwardInspection struct {
	Source       *ForwardedInfo  `json:"source"`
	Original     OriginalMessage `json:"original"`
	Discussion   *LinkDiscussion `json:"discussion,omitempty"`
	Comments     *ScanResult     `json:"comments,omitempty"`
	CommentsNote string          `json:"comments_note,omitempty"` // 原帖無評論區、0 媒體或掃描失敗說明
}

// LinkDiscussion 為評論區定位結果。
type LinkDiscussion struct {
	PeerRef  string `json:"peer_ref"`
	AnchorID int64  `json:"anchor_id"`
}

// ResolveLink 解析 t.me 連結：定位 peer（username 解析 / 私有 ID 直查）、
// 抓取目標消息落 messages 表、探測相冊組與評論區。
func (s *ScanService) ResolveLink(ctx context.Context, link string) (*LinkScanResult, error) {
	target, err := telegram.ParseTMeLink(link)
	if err != nil {
		return nil, err
	}

	var peer telegram.PeerRef
	switch {
	case target.Username != "":
		// 公開 username：resolveUsername 解析（順便 upsert 到 chats 表）
		ref, title, rerr := s.mgr.ResolveUsername(ctx, target.Username)
		if rerr != nil {
			return nil, rerr
		}
		peer = ref
		if err := s.upsertChat(peer, title, strings.TrimPrefix(target.Username, "@"), ""); err != nil {
			return nil, err
		}
	case target.ChannelID != 0:
		// 私有 t.me/c/ 連結：channel id 直查 chats 表補 access_hash
		peer = telegram.PeerRef{Type: telegram.PeerChannel, ID: target.ChannelID}
		hash, ok, gerr := s.chatAccessHash(ctx, peer)
		if gerr != nil {
			return nil, gerr
		}
		if !ok {
			return nil, fmt.Errorf(
				"telegram: 私有頻道 %s 不在聊天列表中（access_hash 未知；請先 chats sync，或改用公開連結）",
				peer.Ref())
		}
		peer.AccessHash = hash
		peer.HasAccessHash = true
	default:
		return nil, telegram.ErrInvalidLink
	}

	// 目標消息落庫（?comment= 評論與否分流）
	var (
		msg             *tg.Message
		disc            *LinkDiscussion
		savePeer        = peer             // 訊息實際所屬 peer（評論在討論群，不是頻道）
		resultMessageID = target.MessageID // 回傳給前端、供建任務使用的訊息 ID
		result          LinkScanResult     // 溯源 / 相冊組欄位的承接
	)
	switch {
	case target.CommentID > 0:
		// 評論連結：用「貼文 ID」定位討論群 → 抓討論群中該評論
		discPeer, anchorID, discTitle, derr := s.mgr.FetchDiscussion(ctx, peer, target.MessageID)
		if derr != nil {
			return nil, derr
		}
		if err := s.upsertChat(discPeer, discTitle, "", "megagroup"); err != nil {
			return nil, err
		}
		msg, err = s.mgr.FetchMessage(ctx, discPeer, target.CommentID)
		if err != nil {
			return nil, err
		}
		disc = &LinkDiscussion{PeerRef: discPeer.Ref(), AnchorID: anchorID}
		// 評論必須落在討論群名下並以評論 ID 為 message_id；前端會用這組值
		// 建立任務。過去兩者都誤用頻道 + 貼文 ID，導致下載到錯誤訊息。
		savePeer = discPeer
		resultMessageID = target.CommentID
	default:
		msg, err = s.mgr.FetchMessage(ctx, peer, target.MessageID)
		if err != nil {
			return nil, err
		}
	}

	row := messageToRow(resultMessageID, msg)
	if err := s.saveRowsWithContext(ctx, savePeer, []telegram.MessageRow{row}); err != nil {
		return nil, err
	}

	// 轉發溯源（fwd_from 提取；僅展示與反查入口，不影響下載）
	if fwd := extractForwardedInfo(msg); fwd != nil {
		s.enrichForwardedMeta(ctx, fwd)
		result.Forwarded = fwd
	}

	// 相冊組探測：對實際所屬 peer（評論在討論群，一般連結在原聊天）與對應訊息 ID
	// 單次拉取鄰域，取得整組 IDs 與成員本體後直接落庫，免去二次 FetchMessages。
	if msg != nil && msg.GroupedID != 0 {
		if ids, msgs, aerr := s.mgr.ProbeAlbumMessages(ctx, savePeer, resultMessageID, msg.GroupedID); aerr == nil && len(ids) > 1 {
			result.AlbumIDs = ids
			if len(msgs) > 0 {
				memberRows := make([]telegram.MessageRow, 0, len(msgs))
				for _, mm := range msgs {
					memberRows = append(memberRows, messageToRow(int64(mm.ID), mm))
				}
				if serr := s.saveRowsWithContext(ctx, savePeer, memberRows); serr != nil {
					return nil, serr
				}
			}
		}
		// 探測失敗靜默（單條下載不受影響）
	}

	// 評論區探測（僅無 comment 的頻道帖；評論連結本身已在討論群）
	if target.CommentID == 0 && peer.Type == telegram.PeerChannel {
		discPeer, anchorID, discTitle, derr := s.mgr.FetchDiscussion(ctx, peer, target.MessageID)
		if derr == nil {
			// 討論群落庫（含 access hash）——評論區掃描/建任務直接可用
			if uerr := s.upsertChat(discPeer, discTitle, "", "megagroup"); uerr != nil {
				return nil, uerr
			}
			disc = &LinkDiscussion{PeerRef: discPeer.Ref(), AnchorID: anchorID}
		}
		// 探測失敗（無討論群）靜默——UI 顯示無評論區
	}

	return &LinkScanResult{
		PeerRef:    savePeer.Ref(),
		MessageID:  resultMessageID,
		Text:       row.Text,
		MediaType:  row.MediaType,
		FileName:   row.FileName,
		FileSize:   row.FileSize,
		MediaKey:   row.MediaKey,
		CommentID:  target.CommentID,
		Discussion: disc,
		Forwarded:  result.Forwarded,
		AlbumIDs:   result.AlbumIDs,
	}, nil
}

// ScanLinkComments 拉取頻道帖評論區全部消息（可選媒體類型篩選）並落庫
// 到討論群 peer 名下；回傳統計。隨後對這些 message_ids 建任務即可下載。
func (s *ScanService) ScanLinkComments(ctx context.Context, discPeerRef string, anchorID int64, kinds []telegram.MediaKind) (*ScanResult, error) {
	discType, discID, err := telegram.DecodePeerRef(discPeerRef)
	if err != nil {
		return nil, err
	}
	peer := telegram.PeerRef{Type: discType, ID: discID}
	// 補 access_hash（討論群通常已同步；未同步則報錯提示）
	hash, ok, gerr := s.chatAccessHash(ctx, peer)
	if gerr != nil {
		return nil, gerr
	}
	if !ok {
		// 討論群未在聊天列表：重探討論區補 hash（ResolveLink 已落庫，
		// 此為直接呼叫的防禦路徑）
		return nil, fmt.Errorf("peer %s 缺少 access_hash（請先於 Telegram 頁解析原帖連結）", discPeerRef)
	}
	peer.AccessHash = hash
	peer.HasAccessHash = true

	filter := telegram.ScanFilter{MediaKinds: kinds}
	rows, err := s.mgr.ScanComments(ctx, peer, anchorID, filter)
	if err != nil {
		return nil, fmt.Errorf("telegram: 拉取評論區失敗: %w", err)
	}

	result := &ScanResult{
		Total:    len(rows),
		ByKind:   map[string]int{},
		MediaIDs: []int64{},
	}
	for _, r := range rows {
		if r.MediaType != "" {
			result.WithMedia++
			result.ByKind[r.MediaType]++
			result.MediaIDs = append(result.MediaIDs, r.MessageID)
		}
		if r.MessageID > result.MaxMsgID {
			result.MaxMsgID = r.MessageID
		}
	}
	if err := s.saveRowsPeer(discType, discID, rows); err != nil {
		return nil, err
	}
	if s.log != nil {
		s.log.Info("評論區掃描完成", "peer", discPeerRef, "anchor", anchorID,
			"total", result.Total, "media", result.WithMedia)
	}
	return result, nil
}

// upsertChat 單筆聊天 upsert（resolveUsername / 討論群 / 頻道反查落庫）。
//
// 綁定賬號（accountID > 0）時 access_hash 只寫 account_chats，不覆寫全域
// chats.access_hash（全域欄位為舊單賬號/對話列表顯示相容用途，值不可跨賬號混用）。
func (s *ScanService) upsertChat(peer telegram.PeerRef, title, username, kind string) error {
	now := time.Now().UnixMilli()
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	var hash sql.NullInt64
	if peer.HasAccessHash {
		hash = sql.NullInt64{Int64: peer.AccessHash, Valid: true}
	}
	var globalHash sql.NullInt64
	if s.accountID == 0 {
		globalHash = hash
	}
	if kind == "" {
		kind = "private"
		if peer.Type == telegram.PeerChannel {
			kind = "broadcast"
		}
	}
	if s.accountID > 0 && peer.HasAccessHash {
		if _, err := s.db.Exec(`INSERT INTO account_chats
			(account_id, peer_type, peer_id, access_hash, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(account_id, peer_type, peer_id) DO UPDATE SET
				access_hash = excluded.access_hash,
				updated_at = excluded.updated_at`,
			s.accountID, string(peer.Type), peer.ID, peer.AccessHash, now); err != nil {
			return fmt.Errorf("寫入賬號 access_hash 失敗: %w", err)
		}
	}
	_, err := s.db.Exec(`INSERT INTO chats
		(peer_type, peer_id, title, username, access_hash, chat_kind, last_synced_at, created_at, updated_at)
		VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?)
		ON CONFLICT(peer_type, peer_id) DO UPDATE SET
			title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE chats.title END,
			username = COALESCE(NULLIF(excluded.username, ''), chats.username),
			access_hash = COALESCE(excluded.access_hash, chats.access_hash),
			chat_kind = CASE WHEN excluded.chat_kind <> '' THEN excluded.chat_kind ELSE chats.chat_kind END,
			last_synced_at = excluded.last_synced_at,
			updated_at = excluded.updated_at`,
		string(peer.Type), peer.ID, title, username, globalHash, kind, now, now, now)
	return err
}

// chatMeta 從 chats 表查詢標題與 username（查無或錯誤時回 false）。
func (s *ScanService) chatMeta(ctx context.Context, peer telegram.PeerRef) (string, string, bool) {
	var title, username string
	err := s.db.QueryRowContext(ctx,
		"SELECT title, COALESCE(username, '') FROM chats WHERE peer_type = ? AND peer_id = ?",
		string(peer.Type), peer.ID).Scan(&title, &username)
	if err != nil {
		return "", "", false
	}
	return title, username, true
}

// enrichForwardedMeta 嘗試以本地 chats 表補全轉發來源的標題與 username。
func (s *ScanService) enrichForwardedMeta(ctx context.Context, info *ForwardedInfo) {
	if info == nil {
		return
	}
	var peer telegram.PeerRef
	switch {
	case info.ChannelID != 0:
		peer = telegram.PeerRef{Type: telegram.PeerChannel, ID: info.ChannelID}
	case info.ChatID != 0:
		peer = telegram.PeerRef{Type: telegram.PeerChat, ID: info.ChatID}
	case info.UserID != 0:
		peer = telegram.PeerRef{Type: telegram.PeerUser, ID: info.UserID}
	default:
		return
	}
	title, username, ok := s.chatMeta(ctx, peer)
	if !ok {
		return
	}
	if info.Title == "" {
		info.Title = title
	}
	if info.Username == "" {
		info.Username = username
	}
}

// messageToRow 將 *tg.Message 轉為 messages 表的 MessageRow；msg 為 nil 時
// 回傳僅帶 fallbackID 的空行。
func messageToRow(fallbackID int64, msg *tg.Message) telegram.MessageRow {
	if msg == nil {
		return telegram.MessageRow{MessageID: fallbackID}
	}
	id := int64(msg.ID)
	if id == 0 {
		id = fallbackID
	}
	row := telegram.MessageRow{
		MessageID: id,
		Date:      int64(msg.Date),
		Text:      msg.Message,
	}
	if info, ok := telegram.ExtractMedia(msg); ok {
		row.MediaType = string(info.Kind)
		row.FileName = info.FileName
		row.FileSize = info.Size
		row.MimeType = info.MimeType
		row.MediaKey = info.Key
		row.MediaGroupID = mediaGroupIDOf(msg)
	}
	return row
}

// extractForwardedInfo 從消息的 fwd_from 頭提取轉發來源；非轉發回傳 nil。
func extractForwardedInfo(msg *tg.Message) *ForwardedInfo {
	if msg == nil {
		return nil
	}
	fwd := msg.FwdFrom
	switch from := fwd.FromID.(type) {
	case *tg.PeerChannel:
		return &ForwardedInfo{
			ChannelID:   from.ChannelID,
			ChannelPost: int64(fwd.ChannelPost),
			FromName:    fwd.FromName,
		}
	case *tg.PeerChat:
		return &ForwardedInfo{
			ChatID:   from.ChatID,
			FromName: fwd.FromName,
		}
	case *tg.PeerUser:
		return &ForwardedInfo{
			UserID:   from.UserID,
			FromName: fwd.FromName,
		}
	default:
		if fwd.FromName != "" {
			return &ForwardedInfo{FromName: fwd.FromName}
		}
		return nil
	}
}

func isNoDiscussionErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, telegram.ErrNoDiscussion) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "MSG_ID_INVALID") || strings.Contains(msg, "PEER_ID_INVALID")
}

// saveRowsPeer 批量落消息（不動水位線——連結模式非水位線掃描）。
func (s *ScanService) saveRowsPeer(peerType telegram.PeerType, peerID int64, rows []telegram.MessageRow) error {
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`INSERT INTO messages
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
			if _, err := stmt.Exec(
				string(peerType), peerID, r.MessageID, r.Date, r.Text,
				r.MediaType, r.FileName, r.FileSize, r.MimeType, r.MediaKey, r.MediaGroupID, now,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// saveRowsWithContext 單行落庫（peer 已解析場景）。
func (s *ScanService) saveRowsWithContext(ctx context.Context, peer telegram.PeerRef, rows []telegram.MessageRow) error {
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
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

// mediaGroupIDOf 提取相冊組 ID。
func mediaGroupIDOf(msg *tg.Message) string {
	if msg.GroupedID != 0 {
		return fmt.Sprintf("%d", msg.GroupedID)
	}
	return ""
}

// ── 轉發消息反查（inspect-forward）──
//
// 從轉發副本的 fwd_from 溯源（原頻道 ID + 原消息 ID）反查原始消息與其
// 評論區。反查成敗取決於原頻道的可達性：chats 表命中（已加入/曾解析）
// 或公開頻道可達；未加入且非公開的頻道受 access_hash 限制無法反查
// （MTProto 硬限制），此時僅返回溯源資訊與原因。

// InspectForwarded 反查轉發副本的原始消息與其評論區（kinds 為原帖評論區媒體篩選；
// 空則不過濾）。原消息與其相冊組成員、評論區媒體均落庫（可直接以 message_ids 建任務）。
func (s *ScanService) InspectForwarded(ctx context.Context, peerRef string, msgID int64, kinds []telegram.MediaKind) (*ForwardInspection, error) {
	ins := &ForwardInspection{}

	peerType, peerID, err := telegram.DecodePeerRef(peerRef)
	if err != nil {
		return nil, err
	}
	local := telegram.PeerRef{Type: peerType, ID: peerID}
	// PeerChat（普通群組）協議上無 access_hash，無須查表補齊。
	if peerType != telegram.PeerChat {
		hash, ok, gerr := s.chatAccessHash(ctx, local)
		if gerr != nil {
			return nil, gerr
		}
		if !ok {
			return nil, fmt.Errorf("peer %s 缺少 access_hash（請先 chats sync 或解析該頻道連結）", local.Ref())
		}
		local.AccessHash = hash
		local.HasAccessHash = true
	}

	localMsg, err := s.mgr.FetchMessage(ctx, local, msgID)
	if err != nil {
		return nil, fmt.Errorf("取回轉發副本失敗: %w", err)
	}
	if localMsg == nil {
		ins.Original.Note = "消息不存在或已刪除"
		return ins, nil
	}

	// ── 溯源提取 ──
	src := extractForwardedInfo(localMsg)
	if src == nil {
		ins.Original.Note = "此消息不是轉發（無 fwd 溯源來源）"
		return ins, nil
	}
	s.enrichForwardedMeta(ctx, src)
	ins.Source = src

	if src.FromName != "" && src.ChannelID == 0 && src.ChatID == 0 && src.UserID == 0 {
		ins.Original.Note = fmt.Sprintf(
			"來源開啟了轉發隱私保護（僅顯示名稱「%s」，無原頻道/用戶 ID），依 Telegram 協議無法反查原消息",
			src.FromName)
		return ins, nil
	}
	if src.UserID != 0 {
		ins.Original.Note = "來源為用戶私聊，目前僅支援頻道貼文的反查"
		return ins, nil
	}
	if src.ChatID != 0 {
		ins.Original.Note = "來源為普通群組（無原貼文 ID），依 Telegram 協議無法反查原消息"
		return ins, nil
	}
	if src.ChannelID == 0 {
		ins.Original.Note = "無法識別的轉發來源型別"
		return ins, nil
	}
	if src.ChannelPost <= 0 {
		ins.Original.Note = "轉發來源未包含原頻道貼文 ID（可能來自超級群組），無法反查原消息"
		return ins, nil
	}

	srcChannelID := src.ChannelID
	srcPost := src.ChannelPost

	// ── 反查原頻道：chats 表優先 → channels.getChannels(hash=0) ──
	srcPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: srcChannelID}
	srcHash, srcOK, _ := s.chatAccessHash(ctx, srcPeer)
	if srcOK {
		srcPeer.AccessHash = srcHash
		srcPeer.HasAccessHash = true
		if title, username, ok := s.chatMeta(ctx, srcPeer); ok {
			if ins.Source.Title == "" {
				ins.Source.Title = title
			}
			if ins.Source.Username == "" {
				ins.Source.Username = username
			}
		}
	} else {
		channels, rerr := s.mgr.ResolveChannelIDs(ctx, []int64{srcChannelID})
		if rerr != nil {
			ins.Original.Note = fmt.Sprintf(
				"原頻道 channel:%d 無法反查（未加入且非公開，或已刪）——原消息與原帖評論區不可分析；"+
					"轉發副本自身的媒體/評論區仍可用現有流程下載", srcChannelID)
			return ins, nil
		}
		for _, c := range channels {
			if c.ID != srcChannelID {
				continue
			}
			srcPeer.AccessHash = c.AccessHash
			srcPeer.HasAccessHash = true
			kind := "broadcast"
			if c.Megagroup {
				kind = "megagroup"
			}
			if uerr := s.upsertChat(srcPeer, c.Title, c.Username, kind); uerr != nil {
				return nil, uerr
			}
			ins.Source.Title = c.Title
			ins.Source.Username = strings.TrimPrefix(strings.TrimSpace(c.Username), "@")
			break
		}
		if !srcPeer.HasAccessHash {
			ins.Original.Note = fmt.Sprintf(
				"原頻道 channel:%d 無法反查（響應實體中不存在）", srcChannelID)
			return ins, nil
		}
	}

	// ── 原消息拉取 + 落庫（建任務前提）──
	origMsg, err := s.mgr.FetchMessage(ctx, srcPeer, srcPost)
	if err != nil {
		if strings.Contains(err.Error(), "不存在或已刪除") {
			ins.Original.Note = fmt.Sprintf("原消息 %s#%d 不存在或已刪除", srcPeer.Ref(), srcPost)
		} else {
			ins.Original.Note = fmt.Sprintf("原消息拉取失敗: %v", err)
		}
		return ins, nil
	}
	if origMsg == nil {
		ins.Original.Note = "原消息已刪除"
		return ins, nil
	}
	origRow := messageToRow(srcPost, origMsg)
	// 相冊組成員（原消息屬相冊組時單次還原整組並全部落庫）
	var memberRows []telegram.MessageRow
	if origMsg.GroupedID != 0 {
		ids, msgs, aerr := s.mgr.ProbeAlbumMessages(ctx, srcPeer, srcPost, origMsg.GroupedID)
		if aerr == nil && len(ids) > 1 {
			ins.Original.AlbumIDs = ids
			hasOrig := false
			for _, mm := range msgs {
				mr := messageToRow(int64(mm.ID), mm)
				if mr.MessageID == srcPost {
					hasOrig = true
				}
				memberRows = append(memberRows, mr)
			}
			if !hasOrig {
				memberRows = append(memberRows, origRow)
			}
		}
	}
	if len(memberRows) == 0 {
		memberRows = []telegram.MessageRow{origRow}
	}
	if err := s.saveRowsWithContext(ctx, srcPeer, memberRows); err != nil {
		return nil, err
	}

	// ── 組裝原消息分析 ──
	// 媒體摘要取自組內代表條目（有 origRow 的取 origRow，否則取首個帶媒體成員）；
	// 文字取 origRow.Text，若為空則取相冊中首條非空 caption（Telegram 常將說明掛在首條）。
	summary := origRow
	if summary.MediaType == "" {
		for _, mr := range memberRows {
			if mr.MediaType != "" {
				summary = mr
				break
			}
		}
	}
	summaryText := origRow.Text
	if summaryText == "" {
		for _, mr := range memberRows {
			if mr.Text != "" {
				summaryText = mr.Text
				break
			}
		}
	}
	ins.Original = OriginalMessage{
		Found:     true,
		PeerRef:   srcPeer.Ref(),
		MessageID: srcPost,
		Title:     ins.Source.Title,
		Username:  ins.Source.Username,
		Text:      summaryText,
		MediaType: summary.MediaType,
		FileName:  summary.FileName,
		FileSize:  summary.FileSize,
		AlbumIDs:  ins.Original.AlbumIDs,
	}

	// ── 原帖評論區 ──
	disc, anchorID, discTitle, derr := s.mgr.FetchDiscussion(ctx, srcPeer, srcPost)
	if derr != nil {
		if isNoDiscussionErr(derr) {
			ins.CommentsNote = "原帖未開啟評論區或無關聯討論群"
		} else {
			ins.CommentsNote = fmt.Sprintf("原帖評論區不可用：%v", derr)
		}
		return ins, nil
	}
	if uerr := s.upsertChat(disc, discTitle, "", "megagroup"); uerr != nil {
		return nil, uerr
	}
	ins.Discussion = &LinkDiscussion{PeerRef: disc.Ref(), AnchorID: anchorID}
	comments, cerr := s.ScanLinkComments(ctx, disc.Ref(), anchorID, kinds)
	if cerr != nil {
		ins.CommentsNote = fmt.Sprintf("原帖評論區掃描失敗：%v", cerr)
		return ins, nil
	}
	ins.Comments = comments
	if comments.WithMedia == 0 {
		ins.CommentsNote = fmt.Sprintf("原帖評論區共 %d 條評論，無符合篩選條件的媒體", comments.Total)
	}
	return ins, nil
}
