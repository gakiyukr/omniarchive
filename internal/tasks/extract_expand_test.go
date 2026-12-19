package tasks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 驗證壓縮包解壓展開後：
// 1. 會為解壓目錄內所有常規檔案（含子目錄層級）建立獨立的 downloaded 待上傳子項目；
// 2. 父壓縮包項目結算為 skipped(extracted_expanded)，總數與總位元組不重複計算；
// 3. 重複呼叫具冪等性，不會產生重複子項目；
// 4. 進入 uploading 階段時，uploadCounters 以實際解壓檔數回報進度而非 0/1。
func TestExpandExtractedItemsAndCounters(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	extractDir := filepath.Join(t.TempDir(), "extract_pack")
	if err := os.MkdirAll(filepath.Join(extractDir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extractDir, "001.jpg"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extractDir, "sub", "002.mp4"), []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Sidecar 不應被當成一般媒體展開
	if err := os.WriteFile(filepath.Join(extractDir, "001.jpg.meta.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("初始應有 1 筆壓縮包項目，得 %d err=%v", len(items), err)
	}
	parent := items[0]

	n, err := svc.ExpandExtractedItems(ctx, parent, extractDir)
	if err != nil {
		t.Fatalf("ExpandExtractedItems 失敗: %v", err)
	}
	if n != 2 {
		t.Fatalf("應展開 2 個檔案，得 %d", n)
	}

	// 冪等檢查：重跑不應插入重複項目
	if _, err := svc.ExpandExtractedItems(ctx, parent, extractDir); err != nil {
		t.Fatalf("重複呼叫 ExpandExtractedItems 失敗: %v", err)
	}

	after, err := svc.Items(ctx, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 3 {
		t.Fatalf("項目總列數應為 3（1 父 + 2 子），得 %d", len(after))
	}
	if after[0].ID != parent.ID || after[0].Status != ItemSkipped || after[0].SkipReason != SkipReasonExtractedExpanded {
		t.Fatalf("父項應排第一並標為 skipped(extracted_expanded)，得 %+v", after[0])
	}
	if after[1].PeerType != PeerTypeExtracted || after[1].PeerID != parent.ID || after[1].FileName != "001.jpg" || after[1].Status != ItemDownloaded {
		t.Fatalf("第 1 個解壓子項異常: %+v", after[1])
	}
	if after[2].PeerType != PeerTypeExtracted || after[2].FileName != "sub/002.mp4" || after[2].FileSize != 10 {
		t.Fatalf("第 2 個解壓子項應保留子目錄相對路徑，得 %+v", after[2])
	}

	gotTask, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTask.TotalItems != 2 || gotTask.TotalBytes != 15 {
		t.Fatalf("展開後任務總數應為 2、總大小 15 B（不重複計父壓縮包），得 total=%d bytes=%d",
			gotTask.TotalItems, gotTask.TotalBytes)
	}

	// 模擬進入上傳階段且第 1 個子項目已完成（尚未有 uploads 記錄，例如遠端節點進行中）
	if _, err := db.Exec(`UPDATE tasks SET status = 'uploading' WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateItem(ctx, after[1].ID, ItemUpdate{Status: ItemDone}); err != nil {
		t.Fatal(err)
	}
	gotUploading, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotUploading.UploadedItems != 1 || gotUploading.UploadTotalItems != 2 {
		t.Fatalf("上傳階段應精準回報 1/2，得 %d/%d", gotUploading.UploadedItems, gotUploading.UploadTotalItems)
	}

	// 驗證解壓出來的 2 個檔案皆已正式入庫 files 表
	var fileCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM files WHERE media_key LIKE 'extracted:%'`).Scan(&fileCount); err != nil {
		t.Fatal(err)
	}
	if fileCount != 2 {
		t.Fatalf("解壓產物應全數入庫 files 表（預期 2 筆），得 %d", fileCount)
	}
}
