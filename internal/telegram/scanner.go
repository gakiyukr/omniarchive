package telegram

import (
	"context"
	"fmt"
	"time"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// ScanFilter 定義掃描篩選條件；目前僅 t.me 評論區掃描使用 MediaKinds，
// 其餘邊界欄位保留供未來需求使用（零值 = 不限制）。
type ScanFilter struct {
	DateFrom   time.Time   // 消息時間 >= DateFrom（本地時區，轉 UTC 秒）
	DateTo     time.Time   // 消息時間 <= DateTo
	MinID      int64       // 消息 ID >= MinID
	MaxID      int64       // 消息 ID <= MaxID
	MinSize    int64       // 媒體檔案大小 >= MinSize
	MaxSize    int64       // 媒體檔案大小 <= MaxSize
	MediaKinds []MediaKind // 僅掃描指定媒體類型；空 = 全部含純文字
}

// MessageRow 為掃描得到的單條消息摘要（寫入 messages 表）。
type MessageRow struct {
	MessageID    int64
	Date         int64 // UTC 秒
	Text         string
	MediaType    string // MediaKind 字串；空 = 純文字
	FileName     string
	FileSize     int64
	MimeType     string
	MediaKey     string
	MediaGroupID string
}

// mediaGroupID 提取相冊組 ID（同組消息共用同一 grouped_id）。
func mediaGroupID(msg *tg.Message) string {
	if msg.GroupedID != 0 {
		return fmt.Sprintf("%d", msg.GroupedID)
	}
	return ""
}

// FetchMessage 按 message_id 重新取回原消息（下載前刷新 file_reference 用）。
//
// file_reference 有期限且不入庫（架構風險 #2），因此下載時一律以原消息
// 重新取得媒體定位。channel 型走 ChannelsGetMessages，chat/user 型走
// MessagesGetMessages（v0.166.0 生成碼：兩者簽名見函式內註釋）。
func (m *Manager) FetchMessage(ctx context.Context, peer PeerRef, messageID int64) (*tg.Message, error) {
	var result *tg.Message

	err := m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		switch peer.Type {
		case PeerChannel:
			inputChannel := &tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash}
			res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: inputChannel,
				ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: int(messageID)}},
			})
			if err != nil {
				return err
			}
			result = findMessageIn(res, messageID)
			return nil
		case PeerChat, PeerUser:
			res, err := api.MessagesGetMessages(ctx, []tg.InputMessageClass{
				&tg.InputMessageID{ID: int(messageID)},
			})
			if err != nil {
				return err
			}
			result = findMessageIn(res, messageID)
			return nil
		default:
			return fmt.Errorf("telegram: 未知的 peer 類型 %q", peer.Type)
		}
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("telegram: 消息 %s#%d 不存在或已刪除", peer.Ref(), messageID)
	}
	return result, nil
}

// findMessageIn 從 MessagesMessagesClass 回應中找出指定 ID 的 *tg.Message。
func findMessageIn(res tg.MessagesMessagesClass, messageID int64) *tg.Message {
	var list []tg.MessageClass
	switch r := res.(type) {
	case *tg.MessagesMessages:
		list = r.Messages
	case *tg.MessagesMessagesSlice:
		list = r.Messages
	case *tg.MessagesChannelMessages:
		list = r.Messages
	default:
		return nil
	}
	for _, mc := range list {
		if msg, ok := mc.(*tg.Message); ok && int64(msg.ID) == messageID {
			return msg
		}
	}
	return nil
}

// ErrNoMedia 表示消息存在但已無可下載媒體（被編輯/媒體被刪）。
var ErrNoMedia = fmt.Errorf("telegram: 消息已無可下載媒體")

// FetchMedia 取回原消息並提取媒體資訊（下載階段單一入口；
// 同時刷新 file_reference）。Worker 經 Fetcher 接口調用本方法。
func (m *Manager) FetchMedia(ctx context.Context, peer PeerRef, messageID int64) (MediaInfo, error) {
	msg, err := m.FetchMessage(ctx, peer, messageID)
	if err != nil {
		return MediaInfo{}, err
	}
	info, ok := ExtractMedia(msg)
	if !ok {
		return MediaInfo{}, ErrNoMedia
	}
	return info, nil
}

// Fetcher 為任務系統所需的 Telegram 能力抽象（Manager 實現；
// 測試可注入假實現，tasks 包不 import gotd）。
type Fetcher interface {
	FetchMedia(ctx context.Context, peer PeerRef, messageID int64) (MediaInfo, error)
	DownloadMedia(ctx context.Context, info MediaInfo, partPath string, partOffset int64, threads int, onProgress DownloadProgress) error
}
