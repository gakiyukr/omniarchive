package tasks

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/upload"
)

// 上傳進度欄位必須出現在 Get 與 List 兩個視圖中（任務列表靠 List）。
func TestUploadCountersOnTaskViews(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001, 1002, 1003})

	now := time.Now().UnixMilli()
	for i, st := range []string{"success", "success", "uploading"} {
		if _, err := db.Exec(`INSERT INTO uploads
			(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
			VALUES (?, ?, 'r', 'r:path', ?, 10, 1, ?, ?)`,
			task.ID, i+1, st, now, now); err != nil {
			t.Fatal(err)
		}
	}
	// 項目 1 失敗後重試成功的舊紀錄：不應把總數灌成 4
	if _, err := db.Exec(`INSERT INTO uploads
		(task_id, task_item_id, remote_name, remote_path, status, bytes_total, attempts, created_at, updated_at)
		VALUES (?, 1, 'r', 'r:path', 'failed', 10, 1, ?, ?)`, task.ID, now, now); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.UploadedItems != 2 || got.UploadTotalItems != 3 {
		t.Errorf("Get 上傳進度 = %d/%d，預期 2/3",
			got.UploadedItems, got.UploadTotalItems)
	}

	list, err := svc.List(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("列表應有 1 個任務，得 %d", len(list))
	}
	if list[0].UploadedItems != 2 || list[0].UploadTotalItems != 3 {
		t.Errorf("List 上傳進度 = %d/%d，預期 2/3",
			list[0].UploadedItems, list[0].UploadTotalItems)
	}
}

// 併發數沿用 transfers 設定，但限制在 1–16。
func TestUploadConcurrencyBounds(t *testing.T) {
	cases := []struct {
		name      string
		transfers int
		want      int
	}{
		{"default four", 4, 4},
		{"zero falls back", 0, 1},
		{"negative falls back", -2, 1},
		{"capped at sixteen", 99, 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{
				uploadCfg: upload.Config{Transfers: tc.transfers},
				log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			if got := w.uploadConcurrency(context.Background()); got != tc.want {
				t.Errorf("uploadConcurrency = %d，預期 %d", got, tc.want)
			}
		})
	}
}
