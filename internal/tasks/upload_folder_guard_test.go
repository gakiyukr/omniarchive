package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/upload"
)

// 回歸（BUG 5）：無法決定雲端資料夾名時（任務無 dest_name / remote_folder、
// 本機產物落在純數字目錄），uploadItem 必須讓項目失敗而不是把檔案平鋪到
// 目標根目錄。此路徑可由 CLI `download --remote`（無 --dest-name）建立。
func TestUploadItemRejectsEmptyFolder(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	src := seedTask(t, svc, []int64{1001})

	// 來源產物放「純數字目錄」——uploadFolder 的回退鏈會把它過濾掉
	dir := filepath.Join(t.TempDir(), "123")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcItems, err := svc.Items(ctx, src.ID, "")
	if err != nil || len(srcItems) != 1 {
		t.Fatalf("取得來源項目失敗: %v / %d", err, len(srcItems))
	}
	if err := svc.UpdateItem(ctx, srcItems[0].ID, ItemUpdate{
		Status: ItemDone, LocalPath: path,
	}); err != nil {
		t.Fatal(err)
	}

	up, err := svc.CreateUpload(ctx, src.ID, "cloud:archive/media", true, "")
	if err != nil {
		t.Fatalf("CreateUpload 失敗: %v", err)
	}

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		Upload:       upload.Config{Path: "fake-rclone"},
	})
	if err := w.RunTask(ctx, up.ID); err != nil {
		t.Fatalf("RunTask 不應回錯（單項失敗不中斷）: %v", err)
	}

	got, err := svc.Get(ctx, up.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed {
		t.Errorf("無資料夾名的上傳任務應 failed，得 %s", got.Status)
	}
	items, err := svc.Items(ctx, up.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items 取得失敗: %v / %d", err, len(items))
	}
	if items[0].Status != ItemFailedUP {
		t.Errorf("項目應 failed_up，得 %s", items[0].Status)
	}
	if !strings.Contains(items[0].Error, "無法決定雲端資料夾名") {
		t.Errorf("錯誤訊息應提示補資料夾名，得 %q", items[0].Error)
	}
}
