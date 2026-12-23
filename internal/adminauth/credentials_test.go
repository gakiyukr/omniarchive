package adminauth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/database"
)

func newTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

// 未設定時 Initialized 為 false，Verify 一律失敗。
func TestUninitialized(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if Initialized(ctx, db) {
		t.Fatal("空資料庫應為未初始化")
	}
	if Username(ctx, db) != "" {
		t.Fatal("未初始化時使用者名稱應為空")
	}
	if Verify(ctx, db, "anything") {
		t.Fatal("未初始化時任何密碼都不應通過")
	}
	if err := SetPassword(ctx, db, "some-password-1"); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("未初始化時 SetPassword 應回 ErrNotInitialized，得 %v", err)
	}
}

// 設定後可驗證、可讀回使用者名稱；雜湊符合格式且不含明文。
func TestSetCredentialsAndVerify(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := SetCredentials(ctx, db, "ops-admin", "correct-horse-1"); err != nil {
		t.Fatal(err)
	}
	if !Initialized(ctx, db) {
		t.Fatal("設定後應為已初始化")
	}
	if got := Username(ctx, db); got != "ops-admin" {
		t.Fatalf("使用者名稱應為 ops-admin，得 %q", got)
	}
	if !Verify(ctx, db, "correct-horse-1") {
		t.Fatal("正確密碼應通過")
	}
	if Verify(ctx, db, "wrong-password") {
		t.Fatal("錯誤密碼不應通過")
	}
	hash := readSetting(ctx, db, SettingHash)
	if !strings.HasPrefix(hash, "pbkdf2-sha256$600000$") {
		t.Fatalf("雜湊格式不符: %q", hash)
	}
	if strings.Contains(hash, "correct-horse-1") {
		t.Fatal("雜湊不應包含明文")
	}
}

// 每次設定都重新加鹽：同一密碼兩次設定得到不同雜湊。
func TestSetCredentialsResalts(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := SetCredentials(ctx, db, "admin", "same-password-1"); err != nil {
		t.Fatal(err)
	}
	first := readSetting(ctx, db, SettingHash)
	if err := SetCredentials(ctx, db, "admin", "same-password-1"); err != nil {
		t.Fatal(err)
	}
	second := readSetting(ctx, db, SettingHash)
	if first == second {
		t.Fatal("重新設定應產生不同的鹽與雜湊")
	}
	if !Verify(ctx, db, "same-password-1") {
		t.Fatal("重設後原密碼仍應可驗證（值相同）")
	}
}

// Initialize 只在未初始化時成功；已初始化回 ErrAlreadyInitialized 且不覆寫。
func TestInitializeIsSingleUse(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := Initialize(ctx, db, "first", "first-password-1"); err != nil {
		t.Fatal(err)
	}
	err := Initialize(ctx, db, "second", "second-password-2")
	if !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("重複初始化應回 ErrAlreadyInitialized，得 %v", err)
	}
	if Username(ctx, db) != "first" || !Verify(ctx, db, "first-password-1") {
		t.Fatal("重複初始化不得覆寫既有憑證")
	}
}

// SetUsername 只改名稱、保留密碼。
func TestSetUsernameKeepsPassword(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	if err := SetCredentials(ctx, db, "admin", "keep-this-password-1"); err != nil {
		t.Fatal(err)
	}
	if err := SetUsername(ctx, db, "operator"); err != nil {
		t.Fatal(err)
	}
	if Username(ctx, db) != "operator" {
		t.Fatalf("使用者名稱應已更新，得 %q", Username(ctx, db))
	}
	if !Verify(ctx, db, "keep-this-password-1") {
		t.Fatal("改名不應影響密碼")
	}
}

// 政策：使用者名稱字元集與長度、密碼長度與控制字元。
func TestValidation(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	for _, name := range []string{"ab", "has space", "a/b", strings.Repeat("x", 33), "中文名"} {
		if err := SetCredentials(ctx, db, name, "valid-password-1"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("使用者名稱 %q 應被拒絕，得 %v", name, err)
		}
	}
	for _, pw := range []string{"short", strings.Repeat("x", 129), "line\nbreak", "nul\x00byte"} {
		if err := SetCredentials(ctx, db, "admin", pw); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("密碼 %q 應被拒絕，得 %v", pw, err)
		}
	}
	// 合法組合可通過
	if err := SetCredentials(ctx, db, "admin.ops-1", "a-reasonable-password"); err != nil {
		t.Fatalf("合法憑證應可設定: %v", err)
	}
}

// 損壞的雜湊不得通過驗證（避免格式錯誤被當成有效）。
func TestVerifyRejectsMalformedHash(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	bad := []string{
		"not-a-hash",
		"pbkdf2-sha256$notanumber$c2FsdA==$a2V5",
		"pbkdf2-sha256$600000$$",
		"pbkdf2-sha256$600000$c2FsdA==$",
	}
	for _, h := range bad {
		if err := writeSettingForTest(ctx, db, h); err != nil {
			t.Fatal(err)
		}
		if Verify(ctx, db, "anything") {
			t.Errorf("損壞雜湊 %q 不應通過驗證", h)
		}
	}
}

// writeSettingForTest 直接寫入雜湊字串，供雜湊格式測試使用。
func writeSettingForTest(ctx context.Context, db *database.DB, hash string) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 1)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		SettingHash, `"`+hash+`"`)
	return err
}

// EnsureRescuePassword：未初始化時初始化；相同時不重算；不同時覆寫；
// 格式錯誤時回錯且不改動既有憑證。
func TestEnsureRescuePassword(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	if err := EnsureRescuePassword(ctx, db, "admin", "rescue-password-1"); err != nil {
		t.Fatalf("未初始化時應成功: %v", err)
	}
	if !Initialized(ctx, db) || !Verify(ctx, db, "rescue-password-1") {
		t.Fatal("應已初始化且密碼為救援密碼")
	}

	if err := SetCredentials(ctx, db, "admin", "web-changed-password-1"); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRescuePassword(ctx, db, "admin", "rescue-password-1"); err != nil {
		t.Fatalf("覆寫應成功: %v", err)
	}
	if !Verify(ctx, db, "rescue-password-1") || Verify(ctx, db, "web-changed-password-1") {
		t.Fatal("應還原為救援密碼")
	}

	if err := EnsureRescuePassword(ctx, db, "admin", "short"); err == nil {
		t.Fatal("過短密碼應回錯")
	}
	if !Verify(ctx, db, "rescue-password-1") {
		t.Fatal("格式錯誤不得改動既有憑證")
	}
}
