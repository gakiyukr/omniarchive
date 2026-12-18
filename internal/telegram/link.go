package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/tg"
)

// ── t.me 連結解析（借鑒 tangyoha/telegram_media_downloader 的
//    extract_info_from_link 格式映射，改為 gotd Peer 語意）──

// LinkTarget 為解析後的連結目標。
type LinkTarget struct {
	// Peer 描述目標聊天：
	//   Username  非空 → 需經 contacts.resolveUsername 解析
	//   ChannelID 非零 → t.me/c/ 私有格式（access_hash 需從已同步聊天補齊）
	Username  string
	ChannelID int64
	// MessageID 為目標貼文 ID（路徑上的訊息 ID）。
	// 即使有 ?comment=，此欄仍是貼文 ID——評論 ID 另存 CommentID。
	MessageID int64
	// CommentID 為 ?comment= 查詢參數（單條評論下載）；0 = 無。
	CommentID int64
	// Raw 保留原始輸入。
	Raw string
}

var ErrInvalidLink = errors.New("telegram: 無效的 t.me 連結")

// ParseTMeLink 解析 t.me 連結。
//
// 支持格式（URL query 與結尾斜杠容忍）：
//
//	https://t.me/<username>/<msg_id>
//	https://t.me/<username>/<forum_topic_id>/<msg_id>   （話題群，topic 段忽略）
//	https://t.me/c/<internal_id>/<msg_id>               （私有頻道；gotd 用正數 ID）
//	https://t.me/<username>/<msg_id>?comment=<cid>      （單條評論）
//	https://t.me/c/<internal_id>/<msg_id>?comment=<cid>
//	http:// 前綴、t.me/ 後綴、?single 參數一律剝離或忽略。
func ParseTMeLink(link string) (LinkTarget, error) {
	var target LinkTarget
	target.Raw = link

	trimmed := strings.TrimSpace(link)
	trimmed = strings.TrimSuffix(trimmed, "?single")
	if trimmed == "" {
		return target, ErrInvalidLink
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		trimmed = "https://" + trimmed
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return target, fmt.Errorf("%w: %v", ErrInvalidLink, err)
	}
	host := strings.ToLower(u.Host)
	if host != "t.me" && host != "telegram.me" && host != "tdesktop.com" {
		return target, fmt.Errorf("%w: 僅支持 t.me / telegram.me 連結", ErrInvalidLink)
	}

	paths := []string{}
	for _, p := range strings.Split(u.Path, "/") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return target, fmt.Errorf("%w: 缺少路徑段", ErrInvalidLink)
	}
	// t.me/s/<username>/... 為 Telegram 網頁預覽路徑：最前面的 s 是保留
	// 前綴，不是頻道用户名。剝離後再由一般格式解析（含 ?comment=）。
	if len(paths) >= 2 && paths[0] == "s" && paths[1] != "c" {
		paths = paths[1:]
	}

	// ?comment=<id>：單條評論（貼文定位 + 評論 ID 兩者都必須保留）
	if v, ok := u.Query()["comment"]; ok && len(v) > 0 {
		cid, err := strconv.ParseInt(v[0], 10, 64)
		if err != nil || cid <= 0 {
			return target, fmt.Errorf("%w: comment 參數非法", ErrInvalidLink)
		}
		rest := paths
		if rest[0] == "c" {
			if len(rest) < 2 {
				return target, fmt.Errorf("%w: c/ 格式缺少內部 ID", ErrInvalidLink)
			}
			target.ChannelID, err = strconv.ParseInt(rest[1], 10, 64)
			if err != nil || target.ChannelID <= 0 {
				return target, fmt.Errorf("%w: 私有頻道內部 ID 非法", ErrInvalidLink)
			}
			rest = rest[2:] // 剝離 c 與內部 ID
		} else {
			target.Username = rest[0]
			rest = rest[1:]
		}
		// 剩餘最後一段為貼文 ID（話題群的中間段忽略）。
		// 過去直接把評論 ID 寫進 MessageID，導致 FetchDiscussion 用評論 ID
		// 找討論區、前端又拿它去應付下載，整條評論連結完全失效。
		if len(rest) == 0 {
			return target, fmt.Errorf("%w: 評論連結缺少貼文 ID", ErrInvalidLink)
		}
		postID, err := strconv.ParseInt(rest[len(rest)-1], 10, 64)
		if err != nil || postID <= 0 {
			return target, fmt.Errorf("%w: 貼文 ID 非法", ErrInvalidLink)
		}
		target.MessageID = postID
		target.CommentID = cid
		return target, nil
	}

	isPrivate := paths[0] == "c"
	if isPrivate {
		paths = paths[1:] // 剝離 "c"
	}

	// 段數語意：
	//   1 段 → username（僅聊天，無消息——無效）
	//   2 段 → <peer>/<msg>（公開）或 <internal>/<msg>（私有）
	//   3 段 → <peer>/<forum_topic>/<msg>（topic 段忽略，取最後一段為 msg）
	switch {
	case len(paths) == 2:
		if isPrivate {
			target.ChannelID, err = strconv.ParseInt(paths[0], 10, 64)
			if err != nil || target.ChannelID <= 0 {
				return target, fmt.Errorf("%w: 私有頻道內部 ID 非法", ErrInvalidLink)
			}
		} else {
			target.Username = paths[0]
		}
		target.MessageID, err = strconv.ParseInt(strings.TrimSuffix(paths[1], "?single"), 10, 64)
		if err != nil || target.MessageID <= 0 {
			return target, fmt.Errorf("%w: 消息 ID 非法", ErrInvalidLink)
		}
	case len(paths) == 3:
		// 話題群：<peer>/<topic>/<msg>（topic 段忽略）
		if isPrivate {
			target.ChannelID, err = strconv.ParseInt(paths[0], 10, 64)
			if err != nil || target.ChannelID <= 0 {
				return target, fmt.Errorf("%w: 私有頻道內部 ID 非法", ErrInvalidLink)
			}
		} else {
			target.Username = paths[0]
		}
		target.MessageID, err = strconv.ParseInt(paths[2], 10, 64)
		if err != nil || target.MessageID <= 0 {
			return target, fmt.Errorf("%w: 消息 ID 非法", ErrInvalidLink)
		}
	default:
		return target, fmt.Errorf("%w: 無法識別的連結格式（%d 段）", ErrInvalidLink, len(paths))
	}
	return target, nil
}

// ── username 解析與 access hash 補齊 ──

// ResolveUsername 經 contacts.resolveUsername 解析 username 為 PeerRef
// （含 access_hash），並回傳解析到的聊天/用戶實體資訊供呼叫方落庫。
// 需要已授權連線。
func (m *Manager) ResolveUsername(ctx context.Context, username string) (PeerRef, string, error) {
	var ref PeerRef
	var title string

	err := m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		res, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{
			Username: strings.TrimPrefix(username, "@"),
		})
		if err != nil {
			return fmt.Errorf("telegram: 解析 username 失敗: %w", err)
		}
		switch p := res.Peer.(type) {
		case *tg.PeerChannel:
			for _, ch := range res.Chats {
				if c, ok := ch.(*tg.Channel); ok && c.ID == p.ChannelID {
					kind := "broadcast"
					if c.Megagroup {
						kind = "megagroup"
					}
					ref = PeerRef{
						Type: PeerChannel, ID: c.ID,
						AccessHash: c.AccessHash, HasAccessHash: true,
					}
					title = c.Title
					_ = kind
					return nil
				}
			}
			return fmt.Errorf("telegram: username %q 未解析到頻道", username)
		case *tg.PeerUser:
			for _, uc := range res.Users {
				if u, ok := uc.(*tg.User); ok && u.ID == p.UserID {
					ref = PeerRef{
						Type: PeerUser, ID: u.ID,
						AccessHash: u.AccessHash, HasAccessHash: true,
					}
					title = strings.TrimSpace(u.FirstName + " " + u.LastName)
					return nil
				}
			}
			return fmt.Errorf("telegram: username %q 未解析到用戶", username)
		default:
			return fmt.Errorf("telegram: username %q 解析到未知 peer 型別 %T", username, res.Peer)
		}
	})
	if err != nil {
		return PeerRef{}, "", err
	}
	return ref, title, nil
}

// ── 討論區（評論）拉取 ──

var ErrNoDiscussion = errors.New("telegram: 該消息沒有評論區（頻道帖未開啟討論或無討論群）")

// FetchDiscussion 解析頻道帖的評論區：
//  1. messages.getDiscussionMessage 取得討論群中的 thread 錨點帖；
//  2. 從錨點帖 PeerID + 響應 Chats 實體構建討論群 PeerRef（含 access_hash）；
//  3. 回傳討論群 PeerRef 與錨點帖 message ID（呼叫方以 getReplies 分頁拉評論）。
func (m *Manager) FetchDiscussion(ctx context.Context, channel PeerRef, postID int64) (PeerRef, int64, string, error) {
	inputPeer, err := channel.InputPeer()
	if err != nil {
		return PeerRef{}, 0, "", err
	}

	var (
		discussion PeerRef
		anchorID   int64
		title      string
	)
	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		res, err := api.MessagesGetDiscussionMessage(ctx, &tg.MessagesGetDiscussionMessageRequest{
			Peer:  inputPeer,
			MsgID: int(postID),
		})
		if err != nil {
			return fmt.Errorf("telegram: 取得討論訊息失敗: %w", err)
		}

		// 錨點帖：Messages 為倒序列表，取最小 ID 的 *tg.Message
		anchor := findAnchorMessage(res.Messages)
		if anchor == nil {
			return ErrNoDiscussion
		}
		peerCh, ok := anchor.PeerID.(*tg.PeerChannel)
		if !ok {
			return ErrNoDiscussion
		}
		// 討論群 access hash：從響應 Chats 實體對應取得
		var hash int64
		hasHash := false
		for _, ch := range res.Chats {
			if c, ok := ch.(*tg.Channel); ok && c.ID == peerCh.ChannelID {
				hash = c.AccessHash
				hasHash = true
				title = c.Title
				// c.Megagroup 為真才是討論群；保險起見全部記錄
				break
			}
		}
		if !hasHash {
			return ErrNoDiscussion
		}

		discussion = PeerRef{
			Type: PeerChannel, ID: peerCh.ChannelID,
			AccessHash: hash, HasAccessHash: true,
		}
		anchorID = int64(anchor.ID)
		return nil
	})
	if err != nil {
		return PeerRef{}, 0, "", err
	}
	return discussion, anchorID, title, nil
}

// findAnchorMessage 從 Messages（倒序）中取最小 ID 的 *tg.Message。
func findAnchorMessage(list []tg.MessageClass) *tg.Message {
	var anchor *tg.Message
	for _, mc := range list {
		if msg, ok := mc.(*tg.Message); ok {
			if anchor == nil || int64(msg.ID) < int64(anchor.ID) {
				anchor = msg
			}
		}
	}
	return anchor
}

// maxScanCommentMessages 單次評論區掃描上限：避免超大評論串一次把全部
// 訊息載入記憶體與長時間佔線；超過即回錯要求縮小範圍。
const maxScanCommentMessages = 10000

// ScanComments 拉取頻道帖評論區的全部消息（含媒體），套用與歷史掃描
// 相同的篩選（媒體類型/大小），回傳消息行供落庫。
// 評論的 date/text/media 欄位與掃描一致；peer 為討論群。
func (m *Manager) ScanComments(ctx context.Context, discussion PeerRef, anchorID int64, filter ScanFilter) ([]MessageRow, error) {
	inputPeer, err := discussion.InputPeer()
	if err != nil {
		return nil, err
	}

	var rows []MessageRow
	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		iter := query.Messages(api).GetReplies(inputPeer).
			MsgID(int(anchorID)).
			BatchSize(100).
			Iter()
		seen := 0
		for iter.Next(ctx) {
			seen++
			if seen > maxScanCommentMessages {
				return fmt.Errorf("telegram: 評論區訊息超過單次掃描上限 %d 則", maxScanCommentMessages)
			}
			msg, ok := iter.Value().Msg.(*tg.Message)
			if !ok {
				continue
			}
			// 界限提前停止（評論按時間正序迭代：reverse 語意由伺服器決定，
			// 這裡保守處理：僅過濾不提前停）
			row := commentRow(msg)
			if !matchesFilter(row, filter) {
				continue
			}
			rows = append(rows, row)
		}
		return iter.Err()
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// commentRow 將評論消息轉為 MessageRow。
func commentRow(msg *tg.Message) MessageRow {
	row := MessageRow{
		MessageID: int64(msg.ID),
		Date:      int64(msg.Date),
		Text:      msg.Message,
	}
	if info, ok := ExtractMedia(msg); ok {
		row.MediaType = string(info.Kind)
		row.FileName = info.FileName
		row.FileSize = info.Size
		row.MimeType = info.MimeType
		row.MediaKey = info.Key
		row.MediaGroupID = mediaGroupID(msg)
	}
	return row
}

// matchesFilter 套用 ScanFilter 的可過濾欄位（評論迭代不提前停止，故無日期界限短路）。
func matchesFilter(row MessageRow, filter ScanFilter) bool {
	if filter.MinID > 0 && row.MessageID < filter.MinID {
		return false
	}
	if filter.MaxID > 0 && row.MessageID > filter.MaxID {
		return false
	}
	if !filter.DateFrom.IsZero() && time.Unix(row.Date, 0).UTC().Before(filter.DateFrom) {
		return false
	}
	if !filter.DateTo.IsZero() && time.Unix(row.Date, 0).UTC().After(filter.DateTo) {
		return false
	}
	if filter.MinSize > 0 && row.FileSize < filter.MinSize {
		return false
	}
	if filter.MaxSize > 0 && row.FileSize > filter.MaxSize {
		return false
	}
	if len(filter.MediaKinds) > 0 {
		if row.MediaType == "" {
			return false
		}
		matched := false
		for _, k := range filter.MediaKinds {
			if string(k) == row.MediaType {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
