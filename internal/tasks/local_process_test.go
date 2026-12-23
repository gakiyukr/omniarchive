package tasks

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
)

func openLocalProcessTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("開啟測試資料庫失敗: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("執行資料庫遷移失敗: %v", err)
	}
	return db
}

// 驗證手動解壓密碼加解密、去重與空值處理。
func TestEncryptDecryptManualPasswords(t *testing.T) {
	var key [crypt.KeySize]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	enc, n, err := EncryptManualPasswords(key, []string{"  pass1 ", "", "pass2", "pass1"})
	if err != nil {
		t.Fatalf("加密失敗: %v", err)
	}
	if n != 2 || enc == "" {
		t.Fatalf("預期去重後 2 組且有密文，得 n=%d enc=%q", n, enc)
	}
	got, err := DecryptManualPasswords(key, enc)
	if err != nil {
		t.Fatalf("解密失敗: %v", err)
	}
	if len(got) != 2 || got[0] != "pass1" || got[1] != "pass2" {
		t.Fatalf("解密結果不符: %v", got)
	}
	emptyEnc, emptyN, err := EncryptManualPasswords(key, []string{"  ", ""})
	if err != nil || emptyEnc != "" || emptyN != 0 {
		t.Fatalf("全空白輸入應得空結果，得 enc=%q n=%d err=%v", emptyEnc, emptyN, err)
	}
}

// 驗證本地解壓／上傳任務建立後，起始階段會依是否勾選解壓正確跳過下載直進解壓或上傳。
func TestCreateLocalProcessStartPhase(t *testing.T) {
	ctx := context.Background()
	db := openLocalProcessTestDB(t)
	svc := NewService(db)

	dir := t.TempDir()
	packDir := filepath.Join(dir, "MyPack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	arcFile := filepath.Join(packDir, "sample.rar")
	if err := os.WriteFile(arcFile, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 僅解壓：應直進 StatusExtracting，絕不進入下載階段
	tExtract, err := svc.CreateLocalProcess(ctx, CreateLocalProcessParams{
		Items: []LocalProcessItem{{
			Kind:      "file",
			FileName:  "sample.rar",
			FileSize:  5,
			LocalPath: arcFile,
			Folder:    "MyPack",
		}},
		Config: Config{
			Extract:   true,
			KeepLocal: true,
		},
	})
	if err != nil {
		t.Fatalf("CreateLocalProcess(extract) 失敗: %v", err)
	}
	if !IsNonMTProtoTask(tExtract.Type) {
		t.Fatalf("TypeLocalProcess 應為非 MTProto 任務")
	}
	start, err := svc.InferStartStatus(ctx, tExtract.ID)
	if err != nil || start != StatusExtracting {
		t.Fatalf("本地解壓任務應直進 extracting，得 start=%q err=%v", start, err)
	}

	// 2. 僅上傳：應直進 StatusUploading 且自動推導雲端資料夾名
	tUpload, err := svc.CreateLocalProcess(ctx, CreateLocalProcessParams{
		Items: []LocalProcessItem{{
			Kind:      "file",
			FileName:  "sample.rar",
			FileSize:  5,
			LocalPath: arcFile,
			Folder:    "MyPack",
		}},
		Config: Config{
			AutoUpload:   true,
			TargetRemote: "pikpak:",
			KeepLocal:    true,
		},
	})
	if err != nil {
		t.Fatalf("CreateLocalProcess(upload) 失敗: %v", err)
	}
	if tUpload.Config.RemoteFolder != "MyPack" {
		t.Fatalf("應自動推導 RemoteFolder=MyPack，得 %q", tUpload.Config.RemoteFolder)
	}
	startUp, err := svc.InferStartStatus(ctx, tUpload.ID)
	if err != nil || startUp != StatusUploading {
		t.Fatalf("本地純上傳任務應直進 uploading，得 start=%q err=%v", startUp, err)
	}
}

// 驗證失敗任務以新解壓密碼重試時，已下載項目直進 extracting 且更新密碼配置、不重下檔案。
func TestRetryWithOptionsUpdatesPasswordsWithoutRedownload(t *testing.T) {
	ctx := context.Background()
	db := openLocalProcessTestDB(t)
	svc := NewService(db)

	dir := t.TempDir()
	arcFile := filepath.Join(dir, "demo.rar")
	if err := os.WriteFile(arcFile, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}

	task, err := svc.CreateLocalProcess(ctx, CreateLocalProcessParams{
		Items: []LocalProcessItem{{
			Kind:      "file",
			FileName:  "demo.rar",
			FileSize:  5,
			LocalPath: arcFile,
		}},
		Config: Config{
			Extract:      true,
			AutoUpload:   true,
			TargetRemote: "pikpak:",
			PasswordMode: "vault",
			PasswordIDs:  []int64{1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("應有 1 個項目，得 %d err=%v", len(items), err)
	}
	if err := svc.UpdateItem(ctx, items[0].ID, ItemUpdate{Status: ItemFailedEX, Error: "密碼錯誤"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE tasks SET status = 'failed', error = '1 個項目失敗' WHERE id = ?", task.ID); err != nil {
		t.Fatal(err)
	}

	var key [crypt.KeySize]byte
	key[0] = 42
	enc, cnt, err := EncryptManualPasswords(key, []string{"correct-pass"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RetryWithOptions(ctx, task.ID, RetryOptions{
		UpdatePasswords:     true,
		PasswordMode:        "mixed",
		PasswordIDs:         []int64{2, 3},
		ManualPasswordsEnc:  enc,
		ManualPasswordCount: cnt,
	}); err != nil {
		t.Fatalf("RetryWithOptions 失敗: %v", err)
	}

	reloaded, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != StatusPending || reloaded.Config.PasswordMode != "mixed" || reloaded.Config.ManualPasswordCount != 1 {
		t.Fatalf("重試後配置未更新: status=%s cfg=%+v", reloaded.Status, reloaded.Config)
	}
	start, err := svc.InferStartStatus(ctx, task.ID)
	if err != nil || start != StatusExtracting {
		t.Fatalf("重試解壓應直進 extracting（絕不重下），得 start=%q err=%v", start, err)
	}
}
