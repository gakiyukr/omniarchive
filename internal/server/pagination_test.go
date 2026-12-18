package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 分頁 total 必須是全套資料筆數，不能用 len(page)+offset 估算——
// 那樣只有最後一頁正確，其它頁會低估 total。
func TestUploadsListTotalIsFullCount(t *testing.T) {
	s := newSettingsTestServer(t)
	ctx := context.Background()
	// uploads.task_id 有外鍵指向 tasks，先建立一個任務
	res, err := s.db.ExecContext(ctx, `INSERT INTO tasks
		(type, title, status, config, created_at, updated_at)
		VALUES ('media_download', 't', 'completed', '{}', 1700000000, 1700000000)`)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := res.LastInsertId()
	// 插入 5 筆上傳記錄
	for i := 0; i < 5; i++ {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO uploads
			(task_id, remote_name, remote_path, status, created_at, updated_at)
			VALUES (?, 'r', 'r:path', 'success', ?, ?)`, taskID, 1700000000, 1700000000); err != nil {
			t.Fatal(err)
		}
	}
	// 第 1 頁取 2 筆，total 應為 5，不是 2
	req := httptest.NewRequest(http.MethodGet, "/api/uploads?page=1&page_size=2", nil)
	rec := httptest.NewRecorder()
	s.handleUploadsList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d：%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Total int               `json:"total"`
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Total != 5 {
		t.Errorf("total 應為 5，得 %d", payload.Total)
	}
	if len(payload.Items) != 2 {
		t.Errorf("第一頁應有 2 筆，得 %d", len(payload.Items))
	}
}

// logs 分頁 total 同樣須反映符合條件的全部事件數，含 task_id / level 過濾。
func TestLogsTotalRespectsFilters(t *testing.T) {
	s := newSettingsTestServer(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if _, err := s.db.ExecContext(ctx,
			"INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, 'info', ?, 'x', '{}')",
			1700000000+i, 7+i%2); err != nil {
			t.Fatal(err)
		}
	}
	// 只過濾 task_id=7 的應有 2 筆（i=0,2）
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/logs?task_id=7&page_size=1"), nil)
	rec := httptest.NewRecorder()
	s.handleLogs(rec, req)
	var payload struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Total != 2 {
		t.Errorf("task_id=7 的 total 應為 2，得 %d", payload.Total)
	}
}
