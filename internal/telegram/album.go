package telegram

import (
	"context"
	"fmt"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// 相冊（媒體組）探測：Telegram 相冊是多條獨立消息共享同一 GroupedID，
// 消息 ID 連續且單組最多 10 條。用戶貼的連結往往只是組中一條，
// 透過鄰域探測可還原整組消息 ID，支援「下載整組相冊」。

// albumProbeRadius 為相冊組探測的鄰域半徑：組內消息 ID 連續且最多 10 條，
// 以目標消息為中心 ±9 已覆蓋任何位置。
const albumProbeRadius = 9

// albumIDsFrom 從消息列表中過濾出與目標消息同相冊組（GroupedID 相同）
// 且帶媒體的消息 ID（含目標自身）。輸出按消息 ID 升冪。
func albumIDsFrom(list []tg.MessageClass, msgID int64, groupedID int64) []int64 {
	ids, _ := albumMembersFrom(list, msgID, groupedID)
	return ids
}

// albumMembersFrom 從消息列表中過濾出與目標消息同相冊組（GroupedID 相同）
// 且帶媒體的成員消息 ID（含目標自身）及對應消息本體（已去重並按 ID 升冪）。
func albumMembersFrom(list []tg.MessageClass, msgID int64, groupedID int64) ([]int64, []*tg.Message) {
	byID := make(map[int64]*tg.Message)
	var ids []int64
	for _, mc := range list {
		m, ok := mc.(*tg.Message)
		if !ok || m.GroupedID == 0 || m.GroupedID != groupedID {
			continue
		}
		if m.Media == nil {
			continue // 無媒體的成員（如被清理）不可下載，排除
		}
		id := int64(m.ID)
		if _, exists := byID[id]; !exists {
			ids = append(ids, id)
		}
		byID[id] = m
	}
	// 目標自身必須在列（其 GroupedID 就是探測依據）
	if _, found := byID[msgID]; !found {
		ids = append(ids, msgID)
	}
	sortInt64Slice(ids)
	msgs := make([]*tg.Message, 0, len(byID))
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			msgs = append(msgs, m)
		}
	}
	return ids, msgs
}

// ProbeAlbumMessages 單次探測指定消息所屬相冊組的全部消息 ID 與消息本體，
// 避免呼叫方再重覆呼叫 FetchMessages 造成二次 MTProto 往返。
// groupedID 為 0（非相冊消息）時直接回傳 [msgID], nil, nil。
func (m *Manager) ProbeAlbumMessages(ctx context.Context, peer PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error) {
	if groupedID == 0 {
		return []int64{msgID}, nil, nil
	}
	lo := msgID - albumProbeRadius
	if lo < 1 {
		lo = 1
	}
	probeIDs := make([]int64, 0, albumProbeRadius*2+1)
	for id := lo; id <= msgID+albumProbeRadius; id++ {
		probeIDs = append(probeIDs, id)
	}
	msgs, err := m.FetchMessages(ctx, peer, probeIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("telegram: 相冊組探測失敗: %w", err)
	}
	classes := make([]tg.MessageClass, 0, len(msgs))
	for _, msg := range msgs {
		classes = append(classes, msg)
	}
	ids, members := albumMembersFrom(classes, msgID, groupedID)
	return ids, members, nil
}

// ProbeAlbumGroup 探測指定消息所屬相冊組的全部消息 ID。
// 一次 API 調用拉取 [msgID-radius, msgID+radius] 鄰域後本地過濾。
// groupedID 為 0（非相冊消息）時直接返回 [msgID]。
func (m *Manager) ProbeAlbumGroup(ctx context.Context, peer PeerRef, msgID int64, groupedID int64) ([]int64, error) {
	ids, _, err := m.ProbeAlbumMessages(ctx, peer, msgID, groupedID)
	return ids, err
}

// FetchMessages 批量拉取指定消息（ChannelsGetMessages / MessagesGetMessages
// 原生支持多 ID；單次調用，不逐條連線）。響應中的 MessageEmpty（已刪殘樁）
// 被忽略；返回值按請求 ID 過濾。
func (m *Manager) FetchMessages(ctx context.Context, peer PeerRef, ids []int64) ([]*tg.Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	inputs := make([]tg.InputMessageClass, 0, len(ids))
	for _, id := range ids {
		inputs = append(inputs, &tg.InputMessageID{ID: int(id)})
	}
	var list []tg.MessageClass
	err := m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		var res tg.MessagesMessagesClass
		var err error
		switch peer.Type {
		case PeerChannel:
			res, err = api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash},
				ID:      inputs,
			})
		default:
			res, err = api.MessagesGetMessages(ctx, inputs)
		}
		if err != nil {
			return err
		}
		switch r := res.(type) {
		case *tg.MessagesMessages:
			list = r.Messages
		case *tg.MessagesMessagesSlice:
			list = r.Messages
		case *tg.MessagesChannelMessages:
			list = r.Messages
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	byID := make(map[int]*tg.Message, len(list))
	for _, mc := range list {
		if msg, ok := mc.(*tg.Message); ok {
			byID[msg.ID] = msg
		}
	}
	out := make([]*tg.Message, 0, len(ids))
	for _, id := range ids {
		if msg, ok := byID[int(id)]; ok {
			out = append(out, msg)
		}
	}
	return out, nil
}

// ResolveChannelIDs 以「ID + 空 access_hash」反查頻道實體（公開頻道或
// 當前賬號已加入的頻道可用；未加入的私有頻道回 CHANNEL_INVALID）。
// 返回的 Channel 含有效 AccessHash，供構建 PeerRef。
func (m *Manager) ResolveChannelIDs(ctx context.Context, channelIDs []int64) ([]*tg.Channel, error) {
	inputs := make([]tg.InputChannelClass, 0, len(channelIDs))
	for _, id := range channelIDs {
		inputs = append(inputs, &tg.InputChannel{ChannelID: id})
	}
	var chats []tg.ChatClass
	err := m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		res, err := api.ChannelsGetChannels(ctx, inputs)
		if err != nil {
			return err
		}
		switch cc := res.(type) {
		case *tg.MessagesChats:
			chats = cc.Chats
		case *tg.MessagesChatsSlice:
			chats = cc.Chats
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	want := make(map[int64]bool, len(channelIDs))
	for _, id := range channelIDs {
		want[id] = true
	}
	out := make([]*tg.Channel, 0, len(channelIDs))
	for _, ch := range chats {
		if c, ok := ch.(*tg.Channel); ok && want[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// ResolveChannelAccessHash 以當前賬號連線反查指定頻道的 access_hash
// （公開頻道或該賬號已加入的頻道可用；未加入的私有頻道回錯）。
// access_hash 綁定個別帳號授權：呼叫方應把結果存入該賬號的 account_chats，
// 不可與其他賬號或全域值混用。
func (m *Manager) ResolveChannelAccessHash(ctx context.Context, channelID int64) (int64, error) {
	chs, err := m.ResolveChannelIDs(ctx, []int64{channelID})
	if err != nil {
		return 0, fmt.Errorf("telegram: 反查頻道 %d access_hash 失敗: %w", channelID, err)
	}
	for _, c := range chs {
		if c != nil && c.ID == channelID && c.AccessHash != 0 {
			return c.AccessHash, nil
		}
	}
	return 0, fmt.Errorf("telegram: 頻道 %d 無可用 access_hash（可能未加入該頻道或非公開）", channelID)
}

func sortInt64Slice(ids []int64) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}
