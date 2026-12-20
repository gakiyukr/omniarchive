package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// handleEvents 推送任務事件流（SSE；架構 §7.7）。
//
// 實作：輪詢 events 表新行（1 秒間隔），支援 Last-Event-ID 續傳
// （瀏覽器斷線重連不丟事件）；心跳 15 秒。輪詢 SQLite 在本系統
// 寫入頻率下成本低，且無需進程內事件匯流排的跨請求廣播複雜度。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "不支援 SSE")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Last-Event-ID：斷線續傳起點（事件 id 即序號）
	lastID := int64(0)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		fmt.Sscanf(v, "%d", &lastID)
	} else if q := queryInt64(r, "after"); q > 0 {
		lastID = q
	}

	// 可選過濾：task_id
	taskID := queryInt64(r, "task_id")

	ctx := r.Context()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()

	// 首個事件：串流開始
	fmt.Fprintf(w, "event: stream_start\ndata: {\"after\":%d}\n\n", lastID)
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			// 每次心跳複檢會話是否仍有效，確保使用者登出或 logout_all 後即時中斷 SSE 串流
			if _, err := s.lookupSession(r); err != nil {
				return
			}
			fmt.Fprintf(w, "event: ping\ndata: {\"ts\":%d}\n\n", time.Now().UnixMilli())
			flusher.Flush()
		case <-poll.C:
			// 每次輪詢都複檢會話：只在心跳（15 秒）驗證會讓登出／撤銷後仍有
			// 最多 15 秒可讀取新任務事件（檔名、本機與遠端路徑、錯誤訊息）。
			if _, err := s.lookupSession(r); err != nil {
				return
			}
			events, err := s.pollEvents(ctx, lastID, taskID)
			if err != nil {
				return
			}
			for _, ev := range events {
				safeType := strings.NewReplacer("\r", "", "\n", "").Replace(ev.Type)
				safePayload := strings.ReplaceAll(strings.ReplaceAll(ev.Payload, "\r", ""), "\n", "\ndata: ")
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, safeType, safePayload)
				lastID = ev.ID
			}
			if len(events) > 0 {
				flusher.Flush()
			}
		}
	}
}

// eventRow 為輪詢結果。
type eventRow struct {
	ID      int64
	Type    string
	Payload string
}

// pollEvents 讀取 id > lastID 的新事件。
func (s *Server) pollEvents(ctx context.Context, after, taskID int64) ([]eventRow, error) {
	query := `SELECT id, type, payload FROM events WHERE id > ? AND (? <= 0 OR task_id = ?)
		ORDER BY id LIMIT 100`
	rows, err := s.db.QueryContext(ctx, query, after, taskID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []eventRow
	for rows.Next() {
		var ev eventRow
		if err := rows.Scan(&ev.ID, &ev.Type, &ev.Payload); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
