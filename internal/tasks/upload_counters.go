package tasks

import (
	"context"
	"strings"
)

// uploadCounters 回傳單一任務的上傳進度：成功上傳的「項目數」與需上傳的項目數。
//
// 必須以 task_item_id 去重：每次重試都會新增一筆 uploads 記錄，若用 COUNT(*)
// 當總數，單一項目失敗一次再成功就會顯示 1/2，進度永遠不滿格。
// 讀取失敗回傳 0/0（UI 會退回 DoneItems 顯示，不影響任務本身）。
func (s *Service) uploadCounters(ctx context.Context, taskID int64) (ok, total int) {
	if s == nil || s.db == nil {
		return 0, 0
	}
	var totalFromUploads int
	err := s.db.QueryRowContext(ctx, `SELECT
		COUNT(DISTINCT CASE WHEN status = 'success' THEN task_item_id END),
		COUNT(DISTINCT task_item_id)
		FROM uploads WHERE task_id = ?`, taskID).Scan(&ok, &totalFromUploads)
	if err != nil {
		return 0, 0
	}
	total = totalFromUploads
	if totalFromUploads > 0 {
		var readyCount int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_items
			WHERE task_id = ? AND status IN ('downloaded','extracted','uploading','failed_up','done')`,
			taskID).Scan(&readyCount); err == nil && readyCount > total {
			total = readyCount
		}
	}
	return ok, total
}

// uploadCountersBatch 一次查詢多個任務的上傳進度，避免列表 N+1 查詢。
// 回傳 map[task_id][2]int{成功數, 總數}；查詢失敗回傳空 map。
func (s *Service) uploadCountersBatch(ctx context.Context, ids []int64) map[int64][2]int {
	out := make(map[int64][2]int, len(ids))
	if s == nil || s.db == nil || len(ids) == 0 {
		return out
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT task_id,
		COUNT(DISTINCT CASE WHEN status = 'success' THEN task_item_id END),
		COUNT(DISTINCT task_item_id)
		FROM uploads WHERE task_id IN (`+ph+`) GROUP BY task_id`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id      int64
			ok, all int
		)
		if err := rows.Scan(&id, &ok, &all); err == nil {
			out[id] = [2]int{ok, all}
		}
	}
	rows.Close()
	// 分母改取待上傳/已上傳項目總數，避免隨 semaphore 併發槽位動態跳動
	r2, err := s.db.QueryContext(ctx, `SELECT task_id, COUNT(*) FROM task_items
		WHERE task_id IN (`+ph+`) AND status IN ('downloaded','extracted','uploading','failed_up','done')
		GROUP BY task_id`, args...)
	if err == nil {
		defer r2.Close()
		for r2.Next() {
			var (
				id    int64
				ready int
			)
			if err := r2.Scan(&id, &ready); err == nil {
				if cur, exists := out[id]; exists && ready > cur[1] {
					out[id] = [2]int{cur[0], ready}
				}
			}
		}
	}
	return out
}
