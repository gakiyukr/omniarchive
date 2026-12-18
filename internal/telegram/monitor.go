package telegram

import (
	"context"
	"fmt"
	"time"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// monitorPageSize 為增量掃描每頁要求的訊息數。掃描不設總量上限：Telegram
// getHistory 只能由新往舊翻頁，若達到總量上限就停止，最新端已掃到的最大
// ID 會成為新游標，導致較舊但未掃描的新訊息被永久跳過。改以跨頁節流控制
// API 壓力，完整掃到 afterMessageID 邊界或無資料為止。
const monitorPageSize = 100

// LatestChannelMessageID 查詢頻道目前最新一則訊息的 ID（頻道無訊息時回傳 0）。
// 用於建立頻道監聽時設定初始游標，避免回溯下載全部歷史訊息。
func (m *Manager) LatestChannelMessageID(ctx context.Context, peer PeerRef) (int64, error) {
	inputPeer, err := peer.InputPeer()
	if err != nil {
		return 0, err
	}
	var latest int64
	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		res, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:  inputPeer,
			Limit: 1,
		})
		if err != nil {
			return fmt.Errorf("telegram: 查詢頻道最新訊息失敗: %w", err)
		}
		for _, mc := range extractMessagesSlice(res) {
			if msg, ok := mc.(*tg.Message); ok && int64(msg.ID) > latest {
				latest = int64(msg.ID)
			} else if svc, ok := mc.(*tg.MessageService); ok && int64(svc.ID) > latest {
				latest = int64(svc.ID)
			}
		}
		return nil
	})
	return latest, err
}

// ScanChannelSince 增量掃描頻道中 ID > afterMessageID 的新訊息，
// 回傳含媒體的訊息列（依 MessageID 升序）與掃描到的最大訊息 ID。
func (m *Manager) ScanChannelSince(ctx context.Context, peer PeerRef, afterMessageID int64) ([]MessageRow, int64, error) {
	inputPeer, err := peer.InputPeer()
	if err != nil {
		return nil, afterMessageID, err
	}

	var rows []MessageRow
	maxID := afterMessageID

	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		offsetID := 0
		page := 0
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if page > 0 {
				// 跨頁節流，預防觸發 Telegram FloodWait
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
			}
			page++
			res, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer:     inputPeer,
				OffsetID: offsetID,
				MinID:    int(afterMessageID),
				Limit:    monitorPageSize,
			})
			if err != nil {
				return fmt.Errorf("telegram: 增量掃描頻道訊息失敗: %w", err)
			}
			list := extractMessagesSlice(res)
			if len(list) == 0 {
				break
			}

			reachedBoundary := false
			lowestSeen := 0
			for _, mc := range list {
				var msgID int64
				switch v := mc.(type) {
				case *tg.Message:
					msgID = int64(v.ID)
					if msgID > maxID {
						maxID = msgID
					}
					if msgID <= afterMessageID {
						reachedBoundary = true
						continue
					}
					row := commentRow(v)
					if row.MediaType != "" {
						rows = append(rows, row)
					}
				case *tg.MessageService:
					msgID = int64(v.ID)
					if msgID > maxID {
						maxID = msgID
					}
					if msgID <= afterMessageID {
						reachedBoundary = true
						continue
					}
				}
				if msgID > 0 && (lowestSeen == 0 || int(msgID) < lowestSeen) {
					lowestSeen = int(msgID)
				}
			}

			if reachedBoundary || len(list) < monitorPageSize || lowestSeen <= int(afterMessageID)+1 {
				break
			}
			// 防禦異常伺服器重複回傳同一頁（lowestSeen 未前進）造成無限迴圈
			if lowestSeen == 0 || (offsetID > 0 && lowestSeen >= offsetID) {
				break
			}
			offsetID = lowestSeen
		}
		return nil
	})
	if err != nil {
		return nil, afterMessageID, err
	}

	// 反轉為 MessageID 升序（由舊到新），確保建任務與下載順序自然
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, maxID, nil
}

func extractMessagesSlice(res tg.MessagesMessagesClass) []tg.MessageClass {
	switch v := res.(type) {
	case *tg.MessagesMessages:
		return v.Messages
	case *tg.MessagesMessagesSlice:
		return v.Messages
	case *tg.MessagesChannelMessages:
		return v.Messages
	default:
		return nil
	}
}
