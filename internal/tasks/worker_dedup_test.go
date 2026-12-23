package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// fetcherStub 返回預設 MediaInfo（或錯誤），不碰網路。
type fetcherStub struct {
	info telegram.MediaInfo
	err  error
}

func (f fetcherStub) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	return f.info, f.err
}

func (f fetcherStub) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	// 模擬下載：寫檔（建立上層目錄，與真實 DownloadMedia 行為一致）
	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return err
	}
	return os.WriteFile(partPath, []byte("downloaded-content"), 0o600)
}

// TestDedupHitExtractReusesExisting 回歸：需要解壓的任務在身份去重命中時，
// 必須引用既有實體檔並停在可續作的狀態（downloaded 或 done，視是否仍需解壓），
// 絕不可在入隊時被 skipped(duplicate) 而讓後續階段失去輸入。
// 帶 dest_name 的副本情境另由 TestDedupHitAutoUploadWithDestNameCopiesToDest 覆蓋。
func TestDedupHitExtractReusesExisting(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()

	// 預置：files 表已有該 media_key 的有效登記（任務 #1 下載過）
	existing := filepath.Join(t.TempDir(), "existing.jpg")
	if err := os.WriteFile(existing, []byte("real-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('photo:90000', 'abc', 'a.jpg', 18, ?, 1, 1, 1)`, existing); err != nil {
		t.Fatal(err)
	}

	// Create 時即帶解壓：入隊去重不會 skip（否則 item 停在 skipped）
	task, err := svc.Create(ctx, CreateParams{
		Type:       TypeArchive,
		PeerRef:    "channel:100",
		MessageIDs: []int64{1001},
		// TypeArchive+Extract 讓入隊去重保留 pending（canEnqueueSkip=false），
		// 下載階段再命中 files 登記並標 downloaded；不設 DestName 以沿用既有實體檔。
		Config: Config{Extract: true},
	})
	if err != nil {
		t.Fatalf("Create 失敗: %v", err)
	}

	// Worker：fake fetcher 返回與 files 登記相同的 media_key，
	// 觸發身份去重命中分支（絕不到達下載）
	worker := NewWorker(fetcherStub{info: telegram.MediaInfo{
		Key: "photo:90000", Kind: telegram.MediaPhoto, FileName: "a.jpg",
	}}, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		Log:          nil,
	})

	if err := worker.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	items, _ := svc.Items(ctx, task.ID, "")
	if len(items) != 1 {
		t.Fatalf("應有 1 個 item，得 %d", len(items))
	}
	it := items[0]
	if it.Status != ItemDownloaded && it.Status != ItemDone {
		t.Errorf("解壓任務去重命中應為 downloaded 或 done，得 %s（skip_reason=%s）", it.Status, it.SkipReason)
	}
	if it.LocalPath != existing {
		t.Errorf("local_path 應指向既有檔案，得 %q", it.LocalPath)
	}
}

// TestDedupHitNoUploadSkips 回歅：無 auto_upload 時去重命中仍為 skipped。
func TestDedupHitNoUploadSkips(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()

	// 預置 files（身份去重命中前提：media_key + 有效 local_path）
	existing := filepath.Join(t.TempDir(), "existing.jpg")
	if err := os.WriteFile(existing, []byte("real-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('photo:90000', 'abc', 'a.jpg', 18, ?, 1, 1, 1)`, existing); err != nil {
		t.Fatal(err)
	}

	task := seedTask(t, svc, []int64{1001})

	worker := NewWorker(fetcherStub{info: telegram.MediaInfo{
		Key: "photo:90000", Kind: telegram.MediaPhoto, FileName: "a.jpg",
	}}, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		Log:          nil,
	})

	if err := worker.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	items, _ := svc.Items(ctx, task.ID, "")
	if len(items) != 1 {
		t.Fatalf("應有 1 個 item，得 %d", len(items))
	}
	if items[0].Status != ItemSkipped || items[0].SkipReason != "duplicate" {
		t.Errorf("無上傳任務去重命中應 skipped(duplicate)，得 %s/%s",
			items[0].Status, items[0].SkipReason)
	}
}

// 回歸：dest_name 模式下複製去重命中的檔案，檔名應以 files 表登記名為準。
// 過去只用 task_items.file_name，該欄為空時會退化成序號名或無副檔名的 unnamed。
func TestCopyRegisteredToDestKeepsRegisteredFileName(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()

	existing := filepath.Join(t.TempDir(), "5123456789.mp4") // 既有檔名像序號
	if err := os.WriteFile(existing, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('doc:777', 'hash', 'clip.gif.mp4', 7, ?, 1, 1, 1)`, existing); err != nil {
		t.Fatal(err)
	}
	task := seedTask(t, svc, []int64{1001})
	if _, err := db.Exec(`UPDATE task_items SET media_key = 'doc:777', file_name = '' WHERE task_id = ?`,
		task.ID); err != nil {
		t.Fatal(err)
	}

	filesDir := t.TempDir()
	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     filesDir,
	})
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("取得任務項目失敗: %v / %d 筆", err, len(items))
	}
	if err := w.copyRegisteredToDest(ctx, items[0], existing, "my-folder"); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(filepath.Join(filesDir, "my-folder"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "clip.gif.mp4" {
		t.Errorf("複製後應保留 files 表登記名 clip.gif.mp4，得 %v", entries)
	}
}

func TestDedupHitAutoUploadWithDestNameCopiesToDest(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	existing := filepath.Join(t.TempDir(), "already.jpg")
	if err := os.WriteFile(existing, []byte("cached-image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('photo:1001', 'h1001', 'already.jpg', 12, ?, 1, 1, 1)`, existing); err != nil {
		t.Fatal(err)
	}
	task := seedTask(t, svc, []int64{1001})
	filesDir := t.TempDir()
	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     filesDir,
	})
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("取得任務項目失敗: %v", err)
	}
	fetcher := fetcherStub{info: telegram.MediaInfo{
		Key: "photo:1001", FileName: "already.jpg", Kind: telegram.MediaPhoto,
	}}
	if err := w.downloadItem(ctx, items[0], "dest-folder", true, false, fetcher); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.Items(ctx, task.ID, "")
	if after[0].Status != ItemDownloaded {
		t.Errorf("autoUpload+destName 命中去重應設為 downloaded，得 %s", after[0].Status)
	}
	if after[0].LocalPath == existing || !strings.HasPrefix(after[0].LocalPath, filepath.Join(filesDir, "dest-folder")) {
		t.Errorf("autoUpload+destName 應複製到目標資料夾而非共用原路徑，得 %q", after[0].LocalPath)
	}
}

func TestRemoveLocalIfUnsharedRespectsRefCount(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()

	shared := filepath.Join(t.TempDir(), "shared.bin")
	if err := os.WriteFile(shared, []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, ref_count, created_at, updated_at)
		VALUES ('doc:99', 'h99', 'shared.bin', 6, ?, 2, 1, 1)`, shared); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     t.TempDir(),
	})

	// ref_count=2 時不應刪檔，只遞減 ref_count
	w.removeLocalIfUnshared(ctx, shared)
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("ref_count>1 時不應刪除共用檔案: %v", err)
	}
	var ref int
	if err := db.QueryRow("SELECT ref_count FROM files WHERE media_key='doc:99'").Scan(&ref); err != nil || ref != 1 {
		t.Fatalf("ref_count 應遞減為 1，得 %d (err=%v)", ref, err)
	}

	// ref_count=1 時應刪檔並清空 local_path
	w.removeLocalIfUnshared(ctx, shared)
	if _, err := os.Stat(shared); !os.IsNotExist(err) {
		t.Fatalf("ref_count<=1 時應刪除檔案，stat err=%v", err)
	}
	var lp string
	if err := db.QueryRow("SELECT local_path FROM files WHERE media_key='doc:99'").Scan(&lp); err != nil || lp != "" {
		t.Fatalf("刪檔後 local_path 應清空，得 %q (err=%v)", lp, err)
	}
}

func TestDownloadItemForceExtractMarksNonArchiveDownloaded(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	task := seedTask(t, svc, []int64{1001})
	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     t.TempDir(),
	})
	items, _ := svc.Items(ctx, task.ID, "")
	fetcher := fetcherStub{
		info: telegram.MediaInfo{
			Key:      "doc:misnamed",
			FileName: "payload.bin",
			Kind:     telegram.MediaDocument,
		},
	}
	if err := w.downloadItem(ctx, items[0], "", false, true, fetcher); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.Items(ctx, task.ID, "")
	if after[0].Status != ItemDownloaded {
		t.Errorf("強制解壓模式下非 archive 副檔名項目應設為 downloaded 供 magic bytes 驗證，得 %s", after[0].Status)
	}
}

// 內容去重命中時：既有列的 ref_count 不可被按 hash 全域膨脹；新的
// media_key 仍需登記 alias 列指向共用的實體檔案。
func TestContentDupRegistersAliasAndTargetedRefCount(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx,
		"UPDATE messages SET media_key='doc:new' WHERE message_id=1001"); err != nil {
		t.Fatal(err)
	}
	existingPath := filepath.Join(t.TempDir(), "existing.bin")
	content := []byte("downloaded-content") // fetcherStub 寫入的固定內容
	if err := os.WriteFile(existingPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := sha256File(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, upload_status, ref_count, created_at, updated_at)
		VALUES ('doc:old', ?, 'old.bin', ?, ?, 'none', 1, 1, 1)`,
		hash, len(content), existingPath); err != nil {
		t.Fatal(err)
	}

	task := seedTask(t, svc, []int64{1001})
	w := NewWorker(fetcherStub{info: telegram.MediaInfo{
		Key: "doc:new", Kind: telegram.MediaDocument, FileName: "new.bin", Size: int64(len(content)),
	}}, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     t.TempDir(),
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("Items 失敗: %v / %d", err, len(items))
	}
	if items[0].Status != ItemSkipped || items[0].SkipReason != "duplicate_content" {
		t.Fatalf("內容重複應 skipped(duplicate_content)，得 %s/%s", items[0].Status, items[0].SkipReason)
	}

	var oldRef int
	if err := db.QueryRow("SELECT ref_count FROM files WHERE media_key='doc:old'").Scan(&oldRef); err != nil {
		t.Fatal(err)
	}
	if oldRef != 1 {
		t.Errorf("既有列 ref_count 不應被膨脹，應為 1，得 %d", oldRef)
	}
	var newPath, newHash string
	var newRef int
	if err := db.QueryRow(`SELECT COALESCE(local_path,''), ref_count, content_hash
		FROM files WHERE media_key='doc:new'`).Scan(&newPath, &newRef, &newHash); err != nil {
		t.Fatalf("新 media_key 應登記 alias 列: %v", err)
	}
	if newPath != existingPath || newRef != 1 || newHash != hash {
		t.Errorf("alias 列不符：path=%q ref=%d hash=%q", newPath, newRef, newHash)
	}
}

// 上傳標記以 media_key 為主，並同步共享同路徑的 alias 列。
func TestMarkFileUploadedUpdatesAliasesSharingPath(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()
	shared := filepath.Join(t.TempDir(), "shared.bin")
	if err := os.WriteFile(shared, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, upload_status, ref_count, created_at, updated_at)
		VALUES ('doc:upA', 'h', 'a.bin', 1, ?, 'none', 1, 1, 1),
		       ('doc:upB', 'h', 'b.bin', 1, ?, 'none', 1, 1, 1)`, shared, shared); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(nil, svc, WorkerOptions{})
	if err := w.markFileUploaded(ctx, "doc:upB", "r", "r:dst/b.bin"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"doc:upA", "doc:upB"} {
		var status, remotePath string
		if err := db.QueryRow("SELECT upload_status, COALESCE(remote_path,'') FROM files WHERE media_key=?", key).
			Scan(&status, &remotePath); err != nil {
			t.Fatal(err)
		}
		if status != "uploaded" || remotePath != "r:dst/b.bin" {
			t.Errorf("%s 應同步標記 uploaded，得 %s/%q", key, status, remotePath)
		}
	}
}

// 內容去重 alias 共用路徑：清理其中一個 media_key 不應刪掉其他列仍引用的檔案。
func TestRemoveLocalIfUnsharedAliasesSharePath(t *testing.T) {
	svc, db := newTestService(t)
	ctx := context.Background()
	shared := filepath.Join(t.TempDir(), "alias.bin")
	if err := os.WriteFile(shared, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO files
		(media_key, content_hash, file_name, file_size, local_path, upload_status, ref_count, created_at, updated_at)
		VALUES ('doc:ra', 'h', 'a.bin', 1, ?, 'none', 1, 1, 1),
		       ('doc:rb', 'h', 'b.bin', 1, ?, 'none', 1, 1, 1)`, shared, shared); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(nil, svc, WorkerOptions{})
	w.removeLocalIfUnshared(ctx, shared, "doc:rb")
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("其他 alias 列仍引用時不應刪檔: %v", err)
	}
	var pathA, pathB string
	if err := db.QueryRow("SELECT COALESCE(local_path,'') FROM files WHERE media_key='doc:ra'").Scan(&pathA); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COALESCE(local_path,'') FROM files WHERE media_key='doc:rb'").Scan(&pathB); err != nil {
		t.Fatal(err)
	}
	if pathA != shared || pathB != "" {
		t.Errorf("應只清除 doc:rb 的 local_path，得 ra=%q rb=%q", pathA, pathB)
	}
	w.removeLocalIfUnshared(ctx, shared, "doc:ra")
	if _, err := os.Stat(shared); !os.IsNotExist(err) {
		t.Fatalf("最後引用清除後應刪除實體檔案，stat err=%v", err)
	}
}
