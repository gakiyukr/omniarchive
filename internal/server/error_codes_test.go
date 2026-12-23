package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/errcode"
)

func TestWriteErrorIncludesStructuredCodeAndLegacyCompat(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusConflict, "DUPLICATE", "重複任務已存在")

	if rec.Code != http.StatusConflict {
		t.Fatalf("狀態碼應為 409，得 %d", rec.Code)
	}
	var body struct {
		Error struct {
			Code         string `json:"code"`
			ErrorCode    string `json:"error_code"`
			Category     string `json:"category"`
			Retryable    bool   `json:"retryable"`
			ResumeAction string `json:"resume_action"`
			Title        string `json:"title"`
			Message      string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 JSON 失敗: %v", err)
	}
	if body.Error.Code != "DUPLICATE" {
		t.Errorf("舊 code 應保留向後相容為 DUPLICATE，得 %q", body.Error.Code)
	}
	if body.Error.ErrorCode != string(errcode.TaskDuplicate) {
		t.Errorf("標準 error_code 應為 %s，得 %q", errcode.TaskDuplicate, body.Error.ErrorCode)
	}
	if body.Error.Category != string(errcode.CatTask) {
		t.Errorf("分類應為 task，得 %q", body.Error.Category)
	}
	if body.Error.ResumeAction == "" || body.Error.Title == "" {
		t.Errorf("resume_action 與 title 不可為空: %+v", body.Error)
	}
}

func TestHandleErrorCodesReturnsRegistry(t *testing.T) {
	s := newSettingsTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/error-codes", nil)
	rec := httptest.NewRecorder()
	s.handleErrorCodes(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("狀態碼應為 200，得 %d：%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []errcode.Meta `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析 JSON 失敗: %v", err)
	}
	if len(resp.Items) != len(errcode.All()) || len(resp.Items) < 50 {
		t.Fatalf("錯誤碼字典數量異常：得 %d，預期 %d", len(resp.Items), len(errcode.All()))
	}
}

func TestUploadsListBackfillsErrorCodeForLegacyRows(t *testing.T) {
	s := newSettingsTestServer(t)
	ctx := context.Background()
	res, err := s.db.ExecContext(ctx, `INSERT INTO tasks
		(type, title, status, config, created_at, updated_at)
		VALUES ('media_download', 't', 'failed', '{}', 1700000000, 1700000000)`)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := res.LastInsertId()
	// 模擬舊資料僅有 error 文字、error_code 為空
	if _, err := s.db.ExecContext(ctx, `INSERT INTO uploads
		(task_id, remote_name, remote_path, status, error, created_at, updated_at)
		VALUES (?, 'r', 'r:path', 'failed', 'rclone token expired', ?, ?)`,
		taskID, 1700000000, 1700000000); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/uploads?status=failed", nil)
	rec := httptest.NewRecorder()
	s.handleUploadsList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d：%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Items []struct {
			ErrorCode string `json:"error_code"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 1 || payload.Items[0].ErrorCode != string(errcode.UplAuthFailed) {
		t.Fatalf("歷史上傳失敗應動態補碼為 %s，得 %+v", errcode.UplAuthFailed, payload.Items)
	}
}
