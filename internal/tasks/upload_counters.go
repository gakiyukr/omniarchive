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
		return ok, total
	}
	// 當任務已進入 uploading（例如甫開始派發或由遠端節點執行中、uploads 表尚未寫入）時，
	// 改以 task_items 的實際上傳狀態回報進度，避免進度條在整批完成前維持滿格或卡在 0/1。
	var taskStatus string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&taskStatus); err == nil && taskStatus == string(StatusUploading) {
		var doneCount, readyCount int
		if err := s.db.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END), 0),
			COUNT(*)
			FROM task_items
			WHERE task_id = ? AND status IN ('downloaded','extracted','uploading','failed_up','done')`,
			taskID).Scan(&doneCount, &readyCount); err == nil && readyCount > 0 {
			return doneCount, readyCount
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
	// 分母改取待上傳/已上傳項目總數，避免隨 semaphore 併發槽位動態跳動；
	// 若任務處於 uploading 但尚無 uploads 記錄（例如遠端節點上傳中），改以 task_items 狀態回報真實進度。
	r2, err := s.db.QueryContext(ctx, `SELECT ti.task_id, t.status,
		COALESCE(SUM(CASE WHEN ti.status = 'done' THEN 1 ELSE 0 END), 0),
		COUNT(*)
		FROM task_items ti
		JOIN tasks t ON t.id = ti.task_id
		WHERE ti.task_id IN (`+ph+`) AND ti.status IN ('downloaded','extracted','uploading','failed_up','done')
		GROUP BY ti.task_id, t.status`, args...)
	if err == nil {
		defer r2.Close()
		for r2.Next() {
			var (
				id     int64
				status string
				done   int
				ready  int
			)
			if err := r2.Scan(&id, &status, &done, &ready); err == nil {
				if cur, exists := out[id]; exists {
					if ready > cur[1] {
						out[id] = [2]int{cur[0], ready}
					}
				} else if status == string(StatusUploading) && ready > 0 {
					out[id] = [2]int{done, ready}
				}
			}
		}
	}
	return out
}
