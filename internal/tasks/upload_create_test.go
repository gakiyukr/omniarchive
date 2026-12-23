package tasks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 回歸：純上傳任務建立時必須把來源檔案路徑寫入 local_path，且 created_at
// 是有效的毫秒時間戳。過去 INSERT 多帶一個空值，造成 local_path 為空、
// 檔案路徑誤入 extracted_dir、created_at 為空字串；runUploadPhase 因此
// 跳過全部項目，任務顯示 completed 169/169 但 uploads 表一筆記錄也沒有。
func TestCreateUploadKeepsLocalPaths(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	src := seedTask(t, svc, []int64{1001})

	dir := t.TempDir()
	path := filepath.Join(dir, "clip.gif.mp4")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcItems, err := svc.Items(ctx, src.ID, "")
	if err != nil || len(srcItems) != 1 {
		t.Fatalf("取得來源項目失敗: %v / %d 筆", err, len(srcItems))
	}
	if err := svc.UpdateItem(ctx, srcItems[0].ID, ItemUpdate{
		Status: ItemDone, LocalPath: path,
	}); err != nil {
		t.Fatal(err)
	}

	task, err := svc.CreateUpload(ctx, src.ID, "cloud:archive/media", true, "")
	if err != nil {
		t.Fatalf("CreateUpload 失敗: %v", err)
	}
	if task.Type != TypeUpload {
		t.Errorf("任務型別應為 upload，得 %s", task.Type)
	}
	// 補上傳必須保留本地產物：uploadItem 在 keep_local=false 時會刪除來源檔。
	var cfgJSON string
	if err := db.QueryRow("SELECT config FROM tasks WHERE id = ?", task.ID).
		Scan(&cfgJSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfgJSON, `"keep_local":true`) {
		t.Errorf("補上傳任務應寫入 keep_local=true，得 %s", cfgJSON)
	}

	// 顯式 false 仍可用於「上傳後清理」場景（換目標以避開指紋去重）。
	task2, err := svc.CreateUpload(ctx, src.ID, "R2:cleanup-after-upload", false, "")
	if err != nil {
		t.Fatalf("CreateUpload(keepLocal=false) 失敗: %v", err)
	}
	if err := db.QueryRow("SELECT config FROM tasks WHERE id = ?", task2.ID).
		Scan(&cfgJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cfgJSON, `"keep_local":true`) {
		t.Errorf("keep_local=false 不應寫成 true，得 %s", cfgJSON)
	}

	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("取得上傳項目失敗: %v / %d 筆", err, len(items))
	}
	it := items[0]
	if it.Status != ItemDownloaded {
		t.Errorf("純上傳項目初始狀態應為 downloaded，得 %s", it.Status)
	}
	if it.LocalPath != path {
		t.Errorf("local_path 應指向既有產物 %q，得 %q", path, it.LocalPath)
	}
	if it.ExtractedDir != "" {
		t.Errorf("單檔產物不應有 extracted_dir，得 %q", it.ExtractedDir)
	}
	if !hasUploadSource(it) {
		t.Error("上傳階段應認定此項目有可用來源")
	}

	var createdAt int64
	if err := db.QueryRow("SELECT created_at FROM task_items WHERE task_id = ?", task.ID).
		Scan(&createdAt); err != nil {
		t.Fatalf("讀取 created_at 失敗: %v", err)
	}
	if createdAt <= 0 {
		t.Errorf("created_at 應為毫秒時間戳，得 %d", createdAt)
	}
}

// 解壓後上傳的任務完成後 item 為 ItemDone，但 ExtractedDir 仍保留。
// 對這種任務「補上傳」必須沿用解壓目錄，不能誤傳原始壓縮包。
func TestCreateUploadPrefersExtractedDirForDoneItem(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	src := seedTask(t, svc, []int64{1001})

	archivePath := filepath.Join(t.TempDir(), "archive.rar")
	if err := os.WriteFile(archivePath, []byte("archive-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	extractDir := filepath.Join(t.TempDir(), "extracted")
	if err := os.MkdirAll(extractDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extractDir, "a.jpg"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	items, _ := svc.Items(ctx, src.ID, "")
	if err := svc.UpdateItem(ctx, items[0].ID, ItemUpdate{
		Status: ItemDone, LocalPath: archivePath, ExtractedDir: extractDir,
	}); err != nil {
		t.Fatal(err)
	}

	task, err := svc.CreateUpload(ctx, src.ID, "R2:reupload-extracted", true, "")
	if err != nil {
		t.Fatal(err)
	}
	uploadItems, _ := svc.Items(ctx, task.ID, "")
	if len(uploadItems) != 1 {
		t.Fatalf("應有 1 個上傳項目，得 %d", len(uploadItems))
	}
	if uploadItems[0].ExtractedDir != extractDir || uploadItems[0].LocalPath != "" {
		t.Errorf("補上傳應沿用解壓目錄而非原始檔，得 local=%q extracted=%q",
			uploadItems[0].LocalPath, uploadItems[0].ExtractedDir)
	}
}

// 用戶可指定雲端資料夾名；同一 remote 下資料夾不同即為不同任務，
// 不必為了避開指紋去重而擅自改目標路徑。
func TestCreateUploadUsesRequestedFolder(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	src := seedTask(t, svc, []int64{1001})
	path := filepath.Join(t.TempDir(), "clip.gif.mp4")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	items, _ := svc.Items(ctx, src.ID, "")
	if err := svc.UpdateItem(ctx, items[0].ID, ItemUpdate{Status: ItemDone, LocalPath: path}); err != nil {
		t.Fatal(err)
	}

	plain, err := svc.CreateUpload(ctx, src.ID, "cloud:archive/media", true, "")
	if err != nil {
		t.Fatal(err)
	}
	named, err := svc.CreateUpload(ctx, src.ID, "cloud:archive/media", true, "我的資料夾")
	if err != nil {
		t.Fatalf("同目標換資料夾不應被指紋去重擋下: %v", err)
	}
	if named.Fingerprint == plain.Fingerprint {
		t.Error("資料夾名稱應納入指紋")
	}
	var cfg string
	if err := db.QueryRow("SELECT config FROM tasks WHERE id = ?", named.ID).Scan(&cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg, `"remote_folder":"我的資料夾"`) {
		t.Errorf("任務設定應帶入指定資料夾名，得 %s", cfg)
	}
}

// 雲端目標應是「預設目錄 / 同名資料夾 / 檔名」，不再摻入任務號層級。
func TestRemoteDestination(t *testing.T) {
	cases := []struct {
		name, remote, remotePath, folder, file string
		isDir                                  bool
		want                                   string
	}{
		{"same-name folder", "cloud", "archive/media", "example_channel-8123-評論", "(4).gif.mp4", false,
			"cloud:archive/media/example_channel-8123-評論/(4).gif.mp4"},
		{"folder already in path", "cloud", "archive/media/我的資料夾", "我的資料夾", "a.jpg", false,
			"cloud:archive/media/我的資料夾/a.jpg"},
		{"no folder", "cloud", "archive/media", "", "a.jpg", false,
			"cloud:archive/media/a.jpg"},
		{"root remote", "cloud", "", "我的資料夾", "a.jpg", false,
			"cloud:我的資料夾/a.jpg"},
		{"directory upload", "cloud", "archive/media", "我的資料夾", "", true,
			"cloud:archive/media/我的資料夾/"},
		{"unsafe folder name", "cloud", "archive/media", "../evil", "a.jpg", false,
			"cloud:archive/media/.._evil/a.jpg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := remoteDestination(tc.remote, tc.remotePath, tc.folder, tc.file, tc.isDir)
			if got != tc.want {
				t.Errorf("remoteDestination = %q，預期 %q", got, tc.want)
			}
		})
	}
}

// 下載後自動上傳的任務沒有 remote_folder，必須由 dest_name 取得資料夾名；
// 純數字的 <downloads>/<task_id>/ 不可作為雲端資料夾（避免任務號層級）。
func TestUploadFolderPrefersDestName(t *testing.T) {
	cases := []struct {
		name, localPath, want string
		cfg                   Config
	}{
		{"explicit remote folder", "/var/lib/omniarchive/downloads/12/a.mp4", "使用者指定",
			Config{RemoteFolder: "使用者指定", DestName: "A"}},
		{"dest_name", "/var/lib/omniarchive/downloads/12/a.mp4", "example_channel-8123-評論",
			Config{DestName: "example_channel-8123-評論"}},
		{"local artifact folder", "/var/lib/omniarchive/files/資料夾A/a.mp4", "資料夾A", Config{}},
		{"numeric task dir ignored", "/var/lib/omniarchive/downloads/12/a.mp4", "", Config{}},
		{"no source", "", "", Config{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := uploadFolder(tc.cfg, tc.localPath); got != tc.want {
				t.Errorf("uploadFolder = %q，預期 %q", got, tc.want)
			}
		})
	}
}

// failed_up 重試可能只有單檔 local_path 或只有解壓目錄，兩者任一即可上傳。
func TestHasUploadSource(t *testing.T) {
	cases := []struct {
		name string
		item Item
		want bool
	}{
		{"single file", Item{Status: ItemDownloaded, LocalPath: "/tmp/a.mp4"}, true},
		{"extracted dir", Item{Status: ItemExtracted, ExtractedDir: "/tmp/out"}, true},
		{"failed upload single file", Item{Status: ItemFailedUP, LocalPath: "/tmp/a.mp4"}, true},
		{"failed upload dir", Item{Status: ItemFailedUP, ExtractedDir: "/tmp/out"}, true},
		{"no source", Item{Status: ItemDownloaded}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasUploadSource(tc.item); got != tc.want {
				t.Errorf("hasUploadSource(%+v) = %v，預期 %v", tc.item, got, tc.want)
			}
		})
	}
}
