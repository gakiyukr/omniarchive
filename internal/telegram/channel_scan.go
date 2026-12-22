package telegram

import (
	"context"
	"fmt"
	"slices"
	"time"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// 頻道歷史掃描的翻頁參數，與既有監聽掃描保持一致（每頁 100、跨頁節流），
// 避免對 Telegram API 造成突發壓力而觸發 FloodWait。
const (
	channelScanPageSize  = 100
	channelScanPageDelay = 200 * time.Millisecond
)

// ChannelScanOptions 定義「從最新往舊」掃描頻道的終點與過濾條件。
type ChannelScanOptions struct {
	// SinceDate 非零時：遇到早於該時刻（UTC）的訊息即停止；通常設為指定日期當天 00:00。
	SinceDate time.Time
	// UntilID 非零時：遇到訊息 ID 小於或等於此值即停止（含該則）。
	UntilID int64
	// MediaKinds 為要收集的媒體類型；空值代表全部有媒體的訊息。
	MediaKinds []MediaKind
	// MaxItems 為收集上限；0 代表無上限（呼叫端應自行設保護值）。
	MaxItems int
}

// ChannelScanResult 為一次頻道歷史掃描的結果。
type ChannelScanResult struct {
	// Rows 為符合條件的訊息，依 MessageID 升序排列。
	Rows []MessageRow
	// Scanned 為實際檢視的訊息總數（含純文字與被過濾的類型）。
	Scanned int
	// MaxID / MinID 為本次掃描實際看到的最大與最小訊息 ID。
	MaxID int64
	MinID int64
	// ReachedStart 表示已掃到頻道最舊一則（或無更多資料）。
	ReachedStart bool
	// Truncated 表示因 MaxItems 上限提前停止。
	Truncated bool
}

// shouldStopChannelScan 判斷是否已抵達掃描終點。
// 終點語意：UntilID 含該則；SinceDate 含當天（呼叫端傳入當天 00:00 的 UTC 時間）。
func shouldStopChannelScan(date int64, id int64, opt ChannelScanOptions) bool {
	if opt.UntilID > 0 && id <= opt.UntilID {
		return true
	}
	if !opt.SinceDate.IsZero() && date < opt.SinceDate.Unix() {
		return true
	}
	return false
}

// mediaTypeAllowed 判斷訊息媒體類型是否在收集清單內；清單為空代表不限制。
func mediaTypeAllowed(kind string, list []MediaKind) bool {
	if kind == "" {
		return false
	}
	if len(list) == 0 {
		return true
	}
	for _, k := range list {
		if string(k) == kind {
			return true
		}
	}
	return false
}

// ScanChannelRange 從頻道最新訊息往舊翻頁，收集符合媒體類型與終點條件的訊息。
// 與 ScanChannelSince（往新掃描）方向相反：本函式從 OffsetID=0 起，以每頁最小
// ID 作為下一頁游標，直到遇到終點條件、抵達頻道開頭、或達到收集上限。
// onProgress 可為 nil，於每則訊息處理後回報（已檢視, 已收集）。
func (m *Manager) ScanChannelRange(ctx context.Context, peer PeerRef, opt ChannelScanOptions,
	onProgress func(scanned, collected int)) (*ChannelScanResult, error) {
	inputPeer, err := peer.InputPeer()
	if err != nil {
		return nil, err
	}

	result := &ChannelScanResult{}
	var rows []MessageRow

	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		var offsetID int64
		page := 0
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if page > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(channelScanPageDelay):
				}
			}
			page++

			history, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer:     inputPeer,
				OffsetID: int(offsetID),
				Limit:    channelScanPageSize,
			})
			if err != nil {
				return fmt.Errorf("telegram: 掃描頻道歷史失敗: %w", err)
			}
			msgs := extractMessagesSlice(history)
			if len(msgs) == 0 {
				result.ReachedStart = true
				break
			}

			var lowest int64
			stopped := false
			for _, mc := range msgs {
				var id, date int64
				switch v := mc.(type) {
				case *tg.Message:
					id, date = int64(v.ID), int64(v.Date)
				case *tg.MessageService:
					id, date = int64(v.ID), int64(v.Date)
				default:
					continue
				}
				result.Scanned++
				if result.MaxID == 0 || id > result.MaxID {
					result.MaxID = id
				}
				if result.MinID == 0 || id < result.MinID {
					result.MinID = id
				}
				if lowest == 0 || id < lowest {
					lowest = id
				}
				// 終點條件優先於收集：終點那一則仍算「檢視」，但不再收錄更舊的內容。
				if shouldStopChannelScan(date, id, opt) {
					stopped = true
					break
				}
				if msg, ok := mc.(*tg.Message); ok {
					row := commentRow(msg)
					if mediaTypeAllowed(row.MediaType, opt.MediaKinds) {
						rows = append(rows, row)
						if opt.MaxItems > 0 && len(rows) >= opt.MaxItems {
							result.Truncated = true
							stopped = true
						}
					}
				}
				if onProgress != nil {
					onProgress(result.Scanned, len(rows))
				}
				if stopped {
					break
				}
			}
			if stopped {
				break
			}
			if len(msgs) < channelScanPageSize {
				result.ReachedStart = true
				break
			}
			// 防重複頁：本頁最小 ID 未前進代表無法再往舊翻，視為抵達開頭。
			if lowest == 0 || (offsetID > 0 && lowest >= offsetID) {
				result.ReachedStart = true
				break
			}
			offsetID = lowest
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 收集順序為由新到舊，反轉為升序（與既有掃描結果一致，便於建任務）。
	slices.Reverse(rows)
	result.Rows = rows
	return result, nil
}
