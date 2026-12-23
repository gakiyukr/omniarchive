package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/database"
)

func newLocalFileTestEnv(t *testing.T) (*LocalFileService, *database.DB, string, string) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "localfiles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "files")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	svc := NewLocalFileService(db, nil, root, outside+"/not-allowed")
	return svc, db, root, outside
}

func insertLocalFile(t *testing.T, db *database.DB, id int64, key, path, status string, size int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO files
		(id, media_key, content_hash, file_name, file_size, local_path, upload_status, remote_name, remote_path, ref_count, created_at, updated_at)
		VALUES (?, ?, 'hash', ?, ?, ?, ?, 'cloud', 'cloud:archive/media/x', 1, 1, 1)`,
		id, key, filepath.Base(path), size, path, status)
	if err != nil {
		t.Fatal(err)
	}
}

// 只有明確確認、且已上傳成功、且位於允許目錄內的普通檔案才會被刪除。
func TestLocalFileCleanupRequiresConfirmAndOnlyUploaded(t *testing.T) {
	svc, db, root, outside := newLocalFileTestEnv(t)
	ctx := context.Background()
	folder := filepath.Join(root, "資料夾A")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	uploaded := filepath.Join(folder, "a.mp4")
	notUploaded := filepath.Join(folder, "b.mp4")
	outsideFile := filepath.Join(outside, "c.mp4")
	for _, p := range []string{uploaded, notUploaded, outsideFile} {
		if err := os.WriteFile(p, []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	insertLocalFile(t, db, 1, "doc:1", uploaded, "uploaded", 7)
	insertLocalFile(t, db, 2, "doc:2", notUploaded, "none", 7)
	insertLocalFile(t, db, 3, "doc:3", outsideFile, "uploaded", 7)

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.DeletableCount != 1 || list.DeletableBytes != 7 {
		t.Fatalf("應只有 1 個可清理檔案 / 7 bytes，得 %d / %d", list.DeletableCount, list.DeletableBytes)
	}
	found := false
	for _, name := range list.Folders {
		if name == "資料夾A" {
			found = true
		}
	}
	if !found {
		t.Errorf("資料夾名推導錯誤，得 %v", list.Folders)
	}

	// 未確認：直接拒絕，一個檔案都不動
	if _, err := svc.Cleanup(ctx, CleanupParams{}); !errors.Is(err, ErrCleanupConfirmRequired) {
		t.Fatalf("未確認應拒絕，得 %v", err)
	}

	// 預覽：不刪除
	preview, err := svc.Cleanup(ctx, CleanupParams{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Deleted != 0 || len(preview.Candidates) != 1 || preview.FreedBytes != 7 {
		t.Errorf("預覽結果錯誤，得 %+v", preview)
	}
	if _, err := os.Stat(uploaded); err != nil {
		t.Error("預覽不應刪除檔案")
	}

	// 確認後才真正刪除
	res, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.FreedBytes != 7 {
		t.Errorf("應刪除 1 個檔案 / 釋放 7 bytes，得 %+v", res)
	}
	if _, err := os.Stat(uploaded); !os.IsNotExist(err) {
		t.Error("已上傳檔案應被刪除")
	}
	for _, p := range []string{notUploaded, outsideFile} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("不應刪除 %s：%v", p, err)
		}
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM files WHERE id = 1").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("刪除後應同步從資料庫 files 表刪除 id=1，得 count=%d", count)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM files WHERE id IN (2, 3)").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("未上傳與外部路徑檔案的資料庫記錄應保留，得 count=%d", count)
	}

	// 重複清理不應再刪任何東西
	again, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.Deleted != 0 {
		t.Errorf("重複清理不應再刪除，得 %d", again.Deleted)
	}

	var events int
	if err := db.QueryRow("SELECT COUNT(*) FROM events WHERE type = 'local_cleanup'").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Errorf("應記錄 1 筆清理事件，得 %d", events)
	}
}

// dest_name 場景：files.local_path 指向早期下載位置（已不存在），
// 實際檔案在 task_items.local_path；清理必須用真實存在的路徑。
func TestLocalFileCleanupUsesTaskItemPathWhenRegisteredPathIsStale(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()
	folder := filepath.Join(root, "資料夾A")
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, "old", "gone.mp4")
	real := filepath.Join(folder, "real.mp4")
	if err := os.WriteFile(real, []byte("1234567"), 0o600); err != nil {
		t.Fatal(err)
	}
	insertLocalFile(t, db, 1, "doc:99", stale, "uploaded", 7)
	if _, err := db.Exec(`INSERT INTO tasks
		(id, type, title, status, total_items, created_at, updated_at)
		VALUES (1, 'media_download', 't', 'completed', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO task_items
		(task_id, peer_type, peer_id, message_id, media_key, status, local_path, created_at, updated_at)
		VALUES (1, 'channel', 1, 1, 'doc:99', 'done', ?, 1, 1)`, real); err != nil {
		t.Fatal(err)
	}

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.DeletableCount != 1 {
		t.Fatalf("應辨識出 1 個可清理檔案，得 %d / %+v", list.DeletableCount, list.Items)
	}
	if list.Items[0].EffectivePath != real {
		t.Errorf("應使用 task_items 的實際路徑，得 %q", list.Items[0].EffectivePath)
	}

	res, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 {
		t.Errorf("應刪除 1 個檔案，得 %+v", res)
	}
	if _, err := os.Stat(real); !os.IsNotExist(err) {
		t.Error("實際檔案應被刪除")
	}
	var itemPath string
	if err := db.QueryRow("SELECT COALESCE(local_path,'') FROM task_items WHERE media_key = 'doc:99'").
		Scan(&itemPath); err != nil {
		t.Fatal(err)
	}
	if itemPath != "" {
		t.Errorf("刪除後應清空 task_items.local_path，得 %q", itemPath)
	}
}

// folder 與 ids 參數可縮小清理範圍。
func TestLocalFileCleanupScopedByFolderAndIDs(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()
	for i, name := range []string{"A", "B"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name+".mp4")
		if err := os.WriteFile(p, []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
		insertLocalFile(t, db, int64(i+1), "doc:"+name, p, "uploaded", 5)
	}

	res, err := svc.Cleanup(ctx, CleanupParams{Folder: "A", Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 {
		t.Fatalf("應只清理資料夾 A，得 %d", res.Deleted)
	}
	if _, err := os.Stat(filepath.Join(root, "A", "A.mp4")); !os.IsNotExist(err) {
		t.Error("資料夾 A 的檔案應被刪除")
	}
	if _, err := os.Stat(filepath.Join(root, "B", "B.mp4")); err != nil {
		t.Error("資料夾 B 的檔案不應被刪除")
	}
}

func TestCleanupIncludeUnuploaded(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()

	p1 := filepath.Join(root, "unup.mp4")
	if err := os.WriteFile(p1, []byte("123456"), 0o600); err != nil {
		t.Fatal(err)
	}
	insertLocalFile(t, db, 1, "doc:unup", p1, "none", 6)

	// 預設不應刪除未上傳檔案
	res1, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Deleted != 0 || len(res1.Skipped) != 1 {
		t.Fatalf("未勾選 IncludeUnuploaded 時不應刪除未上傳檔案，得 deleted=%d skipped=%d", res1.Deleted, len(res1.Skipped))
	}

	// 明確指定 IncludeUnuploaded=true 且 Confirm=true 時應可刪除
	res2, err := svc.Cleanup(ctx, CleanupParams{Confirm: true, IncludeUnuploaded: true, ConfirmUnuploaded: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Deleted != 1 {
		t.Fatalf("IncludeUnuploaded=true 時應刪除 1 個檔案，得 %d", res2.Deleted)
	}
	if _, err := os.Stat(p1); !os.IsNotExist(err) {
		t.Error("未上傳檔案應已被刪除")
	}
	var remaining int
	if err := db.QueryRow("SELECT COUNT(*) FROM files WHERE id = 1").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("刪除未上傳檔案時應同步刪除資料庫 files 記錄，得 remaining=%d", remaining)
	}
}

func TestLocalFileCleanupProtectsInUseTasksAndMultiCopyStatus(t *testing.T) {
	svc, db, root, outside := newLocalFileTestEnv(t)
	ctx := context.Background()

	// 1. 進行中任務引用的已上傳檔案不得被刪除
	inUseFile := filepath.Join(root, "inuse.mp4")
	if err := os.WriteFile(inUseFile, []byte("busy"), 0o600); err != nil {
		t.Fatal(err)
	}
	insertLocalFile(t, db, 1, "doc:busy", inUseFile, "uploaded", 4)
	if _, err := db.Exec(`INSERT INTO tasks (id, type, title, status, total_items, created_at, updated_at)
		VALUES (10, 'media_download', 'uploading task', 'uploading', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO task_items (task_id, peer_type, peer_id, message_id, media_key, status, local_path, created_at, updated_at)
		VALUES (10, 'channel', 1, 1, 'doc:busy', 'uploading', ?, 1, 1)`, inUseFile); err != nil {
		t.Fatal(err)
	}

	// 2. 原登記路徑已清空（local_path=''），後續副本沒有成功上傳紀錄時，不可繼承 uploaded
	copyFile := filepath.Join(root, "newcopy.mp4")
	if err := os.WriteFile(copyFile, []byte("copydata"), 0o600); err != nil {
		t.Fatal(err)
	}
	insertLocalFile(t, db, 2, "doc:copy", "", "uploaded", 8)
	if _, err := db.Exec(`INSERT INTO tasks (id, type, title, status, total_items, created_at, updated_at)
		VALUES (11, 'media_download', 'completed local only', 'completed', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO task_items (task_id, peer_type, peer_id, message_id, media_key, status, local_path, created_at, updated_at)
		VALUES (11, 'channel', 1, 2, 'doc:copy', 'done', ?, 2, 2)`, copyFile); err != nil {
		t.Fatal(err)
	}

	// 預設清理（僅已上傳）兩者皆不可刪
	res, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 {
		t.Fatalf("進行中任務檔案與未上傳新副本皆不應在預設清理被刪，得 deleted=%d", res.Deleted)
	}
	// 即使 IncludeUnuploaded=true，進行中任務檔案仍受保護；未上傳新副本才可被刪除
	res2, err := svc.Cleanup(ctx, CleanupParams{Confirm: true, IncludeUnuploaded: true, ConfirmUnuploaded: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Deleted != 1 {
		t.Fatalf("應只刪除未上傳新副本 1 個，保護進行中檔案，得 deleted=%d", res2.Deleted)
	}
	if _, err := os.Stat(inUseFile); err != nil {
		t.Error("進行中任務引用的檔案不應被刪除")
	}

	// 3. 父目錄符號連結逃逸驗證（若平台無權限建立符號連結則略過）
	targetOutside := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(targetOutside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "escape_dir")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Skipf("目前環境無法建立目錄符號連結，略過 symlink 逃逸測試: %v", err)
	}
	if _, _, err := svc.safeLocalPath(filepath.Join(linkDir, "secret.txt")); err == nil {
		t.Fatal("經由父目錄符號連結指向外部的檔案必須被 safeLocalPath 拒絕")
	}
}

// 解壓產物目錄需納入本地檔案列表：可清理狀態依上傳紀錄、受進行中任務保護，
// 清理時整目錄移除並清空 task_items.extracted_dir。
func TestLocalFilesListsAndCleansExtractedDirectories(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()

	makeCase := func(taskID, itemID int64, name, taskStatus string, uploaded bool) string {
		dir := filepath.Join(root, "extract", name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b.bin"), []byte("1234"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO tasks
			(id, type, title, status, total_items, created_at, updated_at)
			VALUES (?, 'archive', 't', ?, 1, 1, 1)`, taskID, taskStatus); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO task_items
			(id, task_id, peer_type, peer_id, message_id, file_name, status, extracted_dir, created_at, updated_at)
			VALUES (?, ?, 'channel', 1, 1, 'pkg.zip', 'extracted', ?, 1, 1)`,
			itemID, taskID, dir); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO extractions
			(task_item_id, archive_format, status, extracted_dir, file_count, total_size, created_at, updated_at)
			VALUES (?, 'zip', 'success', ?, 2, 7, 1, 1)`, itemID, dir); err != nil {
			t.Fatal(err)
		}
		if uploaded {
			if _, err := db.ExecContext(ctx, `INSERT INTO uploads
				(task_id, task_item_id, remote_name, remote_path, status, created_at, updated_at)
				VALUES (?, ?, 'r', 'r:x', 'success', 1, 1)`, taskID, itemID); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	dirUploaded := makeCase(1, 1, "uploaded", "completed", true)
	dirUnuploaded := makeCase(2, 2, "unuploaded", "completed", false)
	dirBusy := makeCase(3, 3, "busy", "uploading", true)

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 3 || list.TotalBytes != 21 {
		t.Fatalf("應列出 3 個目錄共 21 bytes，得 %d/%d", list.TotalCount, list.TotalBytes)
	}
	if list.DeletableCount != 1 || list.DeletableBytes != 7 {
		t.Fatalf("僅已上傳且非使用中的目錄可清理（1 個/7 bytes），得 %d/%d",
			list.DeletableCount, list.DeletableBytes)
	}
	if list.UnuploadedCount != 1 || list.UnuploadedBytes != 7 {
		t.Fatalf("未上傳目錄統計應為 1 個/7 bytes，得 %d/%d", list.UnuploadedCount, list.UnuploadedBytes)
	}
	byID := map[int64]LocalFile{}
	for _, it := range list.Items {
		byID[it.ID] = it
	}
	if f := byID[-1]; !f.Deletable || f.Kind != "dir" || f.Folder != "解壓產物" || f.UploadStatus != "uploaded" {
		t.Errorf("已上傳目錄欄位不符: %+v", f)
	}
	if f := byID[-2]; f.Deletable || f.Reason != "尚未確認上傳完成" || f.UploadStatus != "none" {
		t.Errorf("未上傳目錄應不可直接清理: %+v", f)
	}
	if f := byID[-3]; f.Deletable || f.Reason != "進行中任務正在使用該目錄" {
		t.Errorf("進行中任務目錄應受保護: %+v", f)
	}

	// 預設清理只刪已上傳且非使用中的目錄
	res, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.FreedBytes != 7 {
		t.Fatalf("預設清理應刪 1 個目錄/7 bytes，得 %+v", res)
	}
	if _, err := os.Stat(dirUploaded); !os.IsNotExist(err) {
		t.Error("已上傳目錄應被刪除")
	}
	for _, p := range []string{dirUnuploaded, dirBusy} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("目錄 %s 不應被刪除: %v", p, err)
		}
	}
	var extracted string
	if err := db.QueryRow("SELECT COALESCE(extracted_dir,'') FROM task_items WHERE id=1").Scan(&extracted); err != nil {
		t.Fatal(err)
	}
	if extracted != "" {
		t.Errorf("刪除後應清空 task_items.extracted_dir，得 %q", extracted)
	}
	var exCnt int
	if err := db.QueryRow("SELECT COUNT(*) FROM extractions WHERE task_item_id = 1").Scan(&exCnt); err != nil {
		t.Fatal(err)
	}
	if exCnt != 0 {
		t.Errorf("刪除已上傳解壓目錄後應同步刪除 extractions 記錄，得 %d", exCnt)
	}

	// IncludeUnuploaded=true 可刪未上傳目錄，但使用中任務目錄仍受保護
	res2, err := svc.Cleanup(ctx, CleanupParams{Confirm: true, IncludeUnuploaded: true, ConfirmUnuploaded: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Deleted != 1 || res2.FreedBytes != 7 {
		t.Fatalf("應只刪除未上傳目錄 1 個/7 bytes，得 %+v", res2)
	}
	if _, err := os.Stat(dirUnuploaded); !os.IsNotExist(err) {
		t.Error("未上傳目錄應已被刪除")
	}
	if _, err := os.Stat(dirBusy); err != nil {
		t.Errorf("使用中任務目錄不應被刪除: %v", err)
	}
	if err := db.QueryRow("SELECT COALESCE(extracted_dir,'') FROM task_items WHERE id=3").Scan(&extracted); err != nil {
		t.Fatal(err)
	}
	if extracted != dirBusy {
		t.Errorf("使用中目錄的 extracted_dir 應保留，得 %q", extracted)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM extractions WHERE task_item_id = 2").Scan(&exCnt); err != nil || exCnt != 0 {
		t.Errorf("刪除未上傳解壓目錄後應同步刪除 extractions 記錄，得 %d (%v)", exCnt, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM extractions WHERE task_item_id = 3").Scan(&exCnt); err != nil || exCnt != 1 {
		t.Errorf("使用中目錄的 extractions 記錄應保留，得 %d (%v)", exCnt, err)
	}
}

// 刪除未上傳檔案必須有獨立的二次確認旗標（不能只靠 confirm=true）。
func TestCleanupUnuploadedRequiresSecondConfirm(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()
	p := filepath.Join(root, "unuploaded2.bin")
	if err := os.WriteFile(p, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	insertLocalFile(t, db, 1, "doc:needconfirm", p, "none", 5)

	if _, err := svc.Cleanup(ctx, CleanupParams{
		Confirm: true, IncludeUnuploaded: true,
	}); !errors.Is(err, ErrUnuploadedConfirmRequired) {
		t.Fatalf("缺少 confirm_unuploaded 應拒絕刪除未上傳檔案，得 %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("未獲二次確認時檔案不應被刪除")
	}
	res, err := svc.Cleanup(ctx, CleanupParams{
		Confirm: true, IncludeUnuploaded: true, ConfirmUnuploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 {
		t.Fatalf("帶二次確認應可刪除 1 個未上傳檔案，得 %d", res.Deleted)
	}
}

// 殘留的無本地路徑或磁碟已不存在的資料庫幽靈記錄，也應隨對應刪除按鈕一併清出資料庫。
func TestCleanupRemovesStaleDatabaseOnlyRows(t *testing.T) {
	svc, db, root, _ := newLocalFileTestEnv(t)
	ctx := context.Background()

	insertLocalFile(t, db, 1, "doc:stale_up", "", "uploaded", 123)
	insertLocalFile(t, db, 2, "doc:missing_unup", filepath.Join(root, "gone.bin"), "none", 456)

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.DeletableCount != 1 || list.UnuploadedCount != 1 {
		t.Fatalf("應辨識 1 筆已上傳與 1 筆未上傳殘留資料庫記錄，得 deletable=%d unuploaded=%d",
			list.DeletableCount, list.UnuploadedCount)
	}

	res1, err := svc.Cleanup(ctx, CleanupParams{Confirm: true})
	if err != nil || res1.Deleted != 1 {
		t.Fatalf("刪除已上傳應同步移除殘留資料庫記錄 1 筆，得 %+v (%v)", res1, err)
	}
	res2, err := svc.Cleanup(ctx, CleanupParams{Confirm: true, IncludeUnuploaded: true, ConfirmUnuploaded: true})
	if err != nil || res2.Deleted != 1 {
		t.Fatalf("刪除未上傳應同步移除殘留資料庫記錄 1 筆，得 %+v (%v)", res2, err)
	}

	var total int
	if err := db.QueryRow("SELECT COUNT(*) FROM files").Scan(&total); err != nil || total != 0 {
		t.Fatalf("files 表應全部清空，得 total=%d (%v)", total, err)
	}
}

// 磁碟上未入庫的解壓殘留檔、失敗任務 .part 暫存檔與孤兒下載檔應自動補登入 files 表並允許手動刪除，
// 同時保護進行中任務正在寫入的 tmp/<active_task_id> 目錄，且刪除後自動清理空子目錄。
func TestLocalFileSyncDiskDiscoversOrphanExtractedAndFailedTempFiles(t *testing.T) {
	base := t.TempDir()
	db, err := database.Open(filepath.Join(base, "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	filesDir := filepath.Join(base, "files")
	dlDir := filepath.Join(base, "downloads")
	extractDir := filepath.Join(base, "extract")
	tmpDir := filepath.Join(base, "tmp")
	for _, d := range []string{filesDir, dlDir, extractDir, tmpDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewLocalFileService(db, nil, filesDir, dlDir, extractDir, tmpDir)

	// 建立一筆進行中任務 #77，保護其 tmp/77 目錄不被提前入庫或誤刪
	if _, err := db.ExecContext(ctx, `INSERT INTO tasks
		(id, type, title, status, total_items, created_at, updated_at)
		VALUES (77, 'mediafire', 'running', 'downloading', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}

	activePart := filepath.Join(tmpDir, "77", "mf-1.part")
	failedPart := filepath.Join(tmpDir, "88", "mf-2.part")
	orphanExtracted := filepath.Join(extractDir, "99", "200", "pic.jpg")
	orphanDownload := filepath.Join(filesDir, "FailedPack", "broken.rar")
	for _, p := range []string{activePart, failedPart, orphanExtracted, orphanDownload} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("abcdef"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	list, err := svc.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.TotalCount != 3 {
		t.Fatalf("應自動補登 3 個非使用中檔案（略過進行中 tmp/77），得 %d: %+v", list.TotalCount, list.Items)
	}
	byName := map[string]LocalFile{}
	for _, it := range list.Items {
		byName[it.FileName] = it
	}
	if f, ok := byName["mf-2.part"]; !ok || f.Folder != "暫存／未完成檔" || !f.Unuploaded {
		t.Errorf("失敗暫存檔歸類或狀態不符: %+v", f)
	}
	if f, ok := byName["pic.jpg"]; !ok || f.Folder != "解壓產物" || !f.Unuploaded {
		t.Errorf("孤兒解壓檔歸類或狀態不符: %+v", f)
	}
	if f, ok := byName["broken.rar"]; !ok || f.Folder != "FailedPack" || !f.Unuploaded {
		t.Errorf("孤兒下載檔歸類或狀態不符: %+v", f)
	}
	if _, ok := byName["mf-1.part"]; ok {
		t.Error("進行中任務的 .part 暫存檔不應提前入庫")
	}

	// 手動指定刪除全部 3 個補登檔案
	res, err := svc.Cleanup(ctx, CleanupParams{
		IDs:               []int64{byName["mf-2.part"].ID, byName["pic.jpg"].ID, byName["broken.rar"].ID},
		Confirm:           true,
		IncludeUnuploaded: true,
		ConfirmUnuploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 3 {
		t.Fatalf("應成功刪除 3 個補登檔案，得 %+v", res)
	}
	// 空子目錄應一併被清理，根目錄與進行中暫存檔應完好保留
	for _, goneDir := range []string{filepath.Join(tmpDir, "88"), filepath.Join(extractDir, "99"), filepath.Join(filesDir, "FailedPack")} {
		if _, err := os.Stat(goneDir); !os.IsNotExist(err) {
			t.Errorf("空子目錄 %s 應已清理，stat err=%v", goneDir, err)
		}
	}
	if _, err := os.Stat(activePart); err != nil {
		t.Errorf("進行中任務暫存檔不應受影響: %v", err)
	}
}
