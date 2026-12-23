package service

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newTestAccounts 建立測試用的賬號服務與臨時資料庫。
func newTestAccounts(t *testing.T) (*AccountService, *database.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	key, err := crypt.EnsureKey(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	creds := NewCredentialStore(db, key, config.TelegramConfig{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewAccountService(db, key, filepath.Join(dir, "sessions"), creds,
		config.TelegramConfig{}, log)
	return svc, db, dir
}

// makeSessionData 構造一份可序列化的測試 session（auth key 256 位元組）。
func makeSessionData(userID int64) session.Data {
	return session.Data{
		DC:        2,
		AuthKey:   make([]byte, 256),
		AuthKeyID: make([]byte, 8),
		UserID:    userID,
	}
}

func TestAccountCreateListRemove(t *testing.T) {
	svc, _, _ := newTestAccounts(t)
	ctx := context.Background()

	a1, err := svc.Create(ctx, CreateAccountParams{
		Data: makeSessionData(111), Phone: "+886911", Name: "阿明", Username: "ming",
	})
	if err != nil {
		t.Fatalf("建卡失敗: %v", err)
	}
	a2, err := svc.Create(ctx, CreateAccountParams{Data: makeSessionData(222)})
	if err != nil {
		t.Fatalf("建卡二失敗: %v", err)
	}

	list, err := svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].UserID != 111 || list[1].UserID != 222 {
		t.Fatalf("列表順序應為建卡順序，得 %+v", list)
	}
	if a1.Label != "阿明" || a2.Label == "" {
		t.Errorf("label 應回退 name → 帳號ID，得 %q / %q", a1.Label, a2.Label)
	}
	// session 檔確實寫入
	if _, err := os.Stat(filepath.Join(svc.sessionsDir, "1.enc")); err != nil {
		t.Errorf("卡片 1 的 session 檔應存在: %v", err)
	}

	// 停用後不在啟用列表
	if err := svc.SetEnabled(ctx, a1.ID, false); err != nil {
		t.Fatal(err)
	}
	enabled, err := svc.EnabledAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabled) != 1 || enabled[0].UserID != 222 {
		t.Errorf("停用後啟用列表應僅剩 222，得 %+v", enabled)
	}

	// 移除：卡片刪除 + session 檔刪除
	if err := svc.Remove(ctx, a1.ID); err != nil {
		t.Fatalf("移除失敗: %v", err)
	}
	if _, err := os.Stat(filepath.Join(svc.sessionsDir, "1.enc")); !os.IsNotExist(err) {
		t.Errorf("移除後 session 檔應刪除，err=%v", err)
	}
	list, _ = svc.List(ctx)
	if len(list) != 1 {
		t.Errorf("移除後應剩 1 張卡，得 %d", len(list))
	}
	// 重複移除 → Not Found
	if _, err := svc.Get(ctx, a1.ID); err != ErrAccountNotFound {
		t.Errorf("已移除卡片應回 ErrAccountNotFound，得 %v", err)
	}
}

func TestAccountCredentialsRoundTrip(t *testing.T) {
	svc, _, _ := newTestAccounts(t)
	ctx := context.Background()

	acc, err := svc.Create(ctx, CreateAccountParams{Data: makeSessionData(333)})
	if err != nil {
		t.Fatal(err)
	}
	row, err := svc.queryRow(ctx, "WHERE id = ?", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 未設置：回退全局（測試環境全局也為空 → 錯誤）
	if _, err := svc.credentialsFor(ctx, row); err == nil {
		t.Error("無任何憑證時應報錯")
	}

	// 設置賬號級憑證 → 解密 round-trip
	if err := svc.SetCredentials(ctx, acc.ID, 12345, "hash-secret"); err != nil {
		t.Fatalf("設置憑證失敗: %v", err)
	}
	row, _ = svc.queryRow(ctx, "WHERE id = ?", acc.ID)
	creds, err := svc.credentialsFor(ctx, row)
	if err != nil {
		t.Fatalf("憑證解析失敗: %v", err)
	}
	if creds.APIID != 12345 || creds.APIHash != "hash-secret" || creds.Source != "account" {
		t.Errorf("憑證 round-trip 不符，得 %+v", creds)
	}
	got, _ := svc.Get(ctx, acc.ID)
	if !got.HasOwnCredentials {
		t.Error("設置後應標記 has_own_credentials")
	}

	// 清除 → 回退全局（報錯）
	if err := svc.SetCredentials(ctx, acc.ID, 0, ""); err != nil {
		t.Fatalf("清除憑證失敗: %v", err)
	}
	row, _ = svc.queryRow(ctx, "WHERE id = ?", acc.ID)
	if _, err := svc.credentialsFor(ctx, row); err == nil {
		t.Error("清除後應回退全局（測試環境為空 → 報錯）")
	}
}

func TestMigrateLegacySession(t *testing.T) {
	svc, db, dir := newTestAccounts(t)
	ctx := context.Background()

	// 無 legacy 檔：不建卡
	if err := svc.MigrateLegacySession(ctx, filepath.Join(dir, "none.enc")); err != nil {
		t.Fatalf("無檔案遷移應靜默: %v", err)
	}
	list, _ := svc.List(ctx)
	if len(list) != 0 {
		t.Errorf("無檔案不應建卡，得 %d", len(list))
	}

	// 寫入 legacy session → 遷移建卡
	legacy := filepath.Join(dir, "session.enc")
	if err := telegram.SaveSessionData(
		telegram.NewEncryptedStorage(legacy, svc.key), makeSessionData(999)); err != nil {
		t.Fatal(err)
	}
	if err := svc.MigrateLegacySession(ctx, legacy); err != nil {
		t.Fatalf("遷移失敗: %v", err)
	}
	list, _ = svc.List(ctx)
	if len(list) != 1 || list[0].UserID != 999 {
		t.Fatalf("遷移應建 1 張 UserID=999 的卡，得 %+v", list)
	}
	// 冪等：再跑一次不重複建卡
	if err := svc.MigrateLegacySession(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM accounts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("重複遷移應冪等，得 %d 張卡", n)
	}

	// 刪除已遷移的卡片後再呼叫 MigrateLegacySession，不應從舊 session.enc 復活殭屍卡
	if err := svc.RemoveLocal(ctx, list[0].ID); err != nil {
		t.Fatalf("RemoveLocal 失敗: %v", err)
	}
	if err := svc.MigrateLegacySession(ctx, legacy); err != nil {
		t.Fatalf("二次遷移應靜默略過: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM accounts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("刪除遷移卡後不應復活殭屍卡，得 %d 張卡", n)
	}
}

func TestMigrateLegacySessionWithoutUserID(t *testing.T) {
	svc, _, dir := newTestAccounts(t)
	ctx := context.Background()

	// 空 AuthKey 無效 session 應被 Create 與 MigrateLegacySession 拒絕
	if _, err := svc.Create(ctx, CreateAccountParams{Data: session.Data{UserID: 123}}); err == nil {
		t.Fatal("空 AuthKey 應被 Create 拒絕")
	}

	invalidLegacy := filepath.Join(dir, "invalid-legacy.enc")
	if err := telegram.SaveSessionData(
		telegram.NewEncryptedStorage(invalidLegacy, svc.key), session.Data{DC: 2}); err != nil {
		t.Fatal(err)
	}
	if err := svc.MigrateLegacySession(ctx, invalidLegacy); err == nil {
		t.Fatal("空 AuthKey 的舊 session 應被遷移拒絕")
	}

	// 舊版 CLI 產生的 session.enc（含合法 AuthKey，但 UserID == 0）應成功遷移
	legacy := filepath.Join(dir, "session.enc")
	if err := telegram.SaveSessionData(
		telegram.NewEncryptedStorage(legacy, svc.key), makeSessionData(0)); err != nil {
		t.Fatal(err)
	}
	if err := svc.MigrateLegacySession(ctx, legacy); err != nil {
		t.Fatalf("無 UserID 的合法舊 session 應成功遷移: %v", err)
	}

	list, err := svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Label != "舊版主帳號" || !list[0].Enabled {
		t.Fatalf("遷移卡片不符預期：%+v", list)
	}
	if _, err := os.Stat(filepath.Join(svc.sessionsDir, "1.enc")); err != nil {
		t.Errorf("卡片 1 的 session 檔應存在: %v", err)
	}
	// 冪等確認
	if err := svc.MigrateLegacySession(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if list2, _ := svc.List(ctx); len(list2) != 1 {
		t.Errorf("重複遷移不應建第 2 張卡，得 %d", len(list2))
	}
}
