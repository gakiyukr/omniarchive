package service

import (
	"context"
	"sync"
	"time"
)

// RunRealtime 在有頻道啟用 realtime=true 時維持一條輕量 MTProto 更新長連線：
// 收到新頻道訊息（UpdateNewChannelMessage）時，針對該頻道套用 5 秒防抖（Debounce），
// 隨後立即呼叫 CheckNow 拉取並建任務（同時保留 RunPoller 作為斷線補漏雙保險）。
func (s *MonitorService) RunRealtime(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		realtimeIDs := s.realtimeChannelMap(ctx)
		if len(realtimeIDs) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		accID, mgr, err := s.pickManager(ctx)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		var (
			mu     sync.Mutex
			timers = make(map[int64]*time.Timer)
		)
		triggerDebounced := func(channelID int64) {
			monMap := s.realtimeChannelMap(ctx)
			monID, ok := monMap[channelID]
			if !ok {
				return
			}
			mu.Lock()
			if old, exists := timers[monID]; exists {
				old.Stop()
			}
			var self *time.Timer
			self = time.AfterFunc(5*time.Second, func() {
				mu.Lock()
				if timers[monID] == self {
					delete(timers, monID)
				}
				mu.Unlock()
				if ctx.Err() != nil {
					return
				}
				if _, err := s.CheckNow(ctx, monID); err != nil {
					s.log.Warn("即時監聽觸發檢查失敗", "monitor_id", monID, "error", err)
				}
			})
			timers[monID] = self
			mu.Unlock()
		}

		// 定期巡檢即時監聽開關與當前帳號狀態（直接檢驗 accID 是否仍歸屬本機且啟用，
		// 絕不呼叫 NextFetcher 輪詢，避免多帳號下每輪被誤踢斷線；若帳號被分配至子節點則在 10 秒內立即斷開）
		subCtx, subCancel := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-subCtx.Done():
					return
				case <-ticker.C:
					if len(s.realtimeChannelMap(subCtx)) == 0 {
						subCancel()
						return
					}
					if accID > 0 && s.pool != nil && !s.pool.IsLocalAccountActive(subCtx, accID) {
						subCancel()
						return
					}
				}
			}
		}()

		err = mgr.ListenChannelMedia(subCtx, triggerDebounced)
		subCancel()
		<-watchDone
		mu.Lock()
		for _, t := range timers {
			t.Stop()
		}
		mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err != nil && subCtx.Err() == nil {
			s.log.Warn("即時頻道監聽連線中斷，10 秒後重連", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

func (s *MonitorService) realtimeChannelMap(ctx context.Context) map[int64]int64 {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, peer_id FROM channel_monitors WHERE enabled = 1 AND realtime = 1 AND peer_type = 'channel'`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[int64]int64)
	for rows.Next() {
		var id, peerID int64
		if err := rows.Scan(&id, &peerID); err == nil {
			out[peerID] = id
		}
	}
	return out
}
