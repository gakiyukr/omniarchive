package database

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
)

// openTestDB 開啟臨時資料庫並完成遷移，供各測試共用。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("開啟測試資料庫失敗: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("遷移失敗: %v", err)
	}
	return db
}

func TestOpenAppliesPragmas(t *testing.T) {
	db := openTestDB(t)

	mode, err := db.JournalMode()
	if err != nil {
		t.Fatal(err)
	}
	// modernc 驅動對 journal_mode(WAL) 的回應可能是 "wal"
	if mode != "wal" {
		t.Errorf("journal_mode 應為 wal，得 %q", mode)
	}

	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys 應為 1，得 %d", fk)
	}

	var timeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout 應為 5000，得 %d", timeout)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	db := openTestDB(t)

	// 重複遷移不應報錯，也不應產生重複版本
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("重複遷移應冪等: %v", err)
	}

	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Fatal(err)
	}
	// 版本數應等於內嵌遷移檔數（新增遷移時不必再改這個測試）
	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if count != len(files) {
		t.Errorf("schema_migrations 應記錄 %d 個版本，得 %d", len(files), count)
	}

	// 0002：task_items.source_url（Telegraph 圖片來源）
	if _, err := db.Exec("SELECT source_url FROM task_items LIMIT 1"); err != nil {
		t.Errorf("task_items.source_url 應存在: %v", err)
	}

	// 首版與擴展核心表必須全部存在
	for _, table := range []string{
		"chats", "messages", "tasks", "task_items", "files",
		"extractions", "uploads", "passwords", "sessions",
		"auth_attempts", "events", "settings", "accounts",
		"channel_monitors", "account_chats",
	} {
		var name string
		err := db.QueryRow(
			"SELECT name FROM sqlite_master WHERE type='table' AND name = ?", table,
		).Scan(&name)
		if err != nil {
			t.Errorf("資料表 %s 應存在: %v", table, err)
		}
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	db := openTestDB(t)

	// task_items 引用不存在的 task_id 時應因外鍵約束失敗
	_, err := db.Exec(`INSERT INTO task_items
		(task_id, peer_type, peer_id, message_id, created_at, updated_at)
		VALUES (999, 'channel', 1, 1, 0, 0)`)
	if err == nil {
		t.Fatal("違反外鍵約束的插入應失敗")
	}
}

func TestTasksBasicCRUD(t *testing.T) {
	db := openTestDB(t)

	res, err := db.Exec(`INSERT INTO tasks
		(type, peer_type, peer_id, title, config, fingerprint, created_at, updated_at)
		VALUES ('media_download', 'channel', 100, '測試任務', '{}', 'fp-1', 1, 1)`)
	if err != nil {
		t.Fatalf("插入任務失敗: %v", err)
	}
	id, _ := res.LastInsertId()

	var title, status string
	if err := db.QueryRow("SELECT title, status FROM tasks WHERE id = ?", id).
		Scan(&title, &status); err != nil {
		t.Fatal(err)
	}
	if title != "測試任務" || status != "pending" {
		t.Errorf("讀回資料不符：title=%q status=%q", title, status)
	}

	// fingerprint 唯一約束：重複插入應失敗
	_, err = db.Exec(`INSERT INTO tasks
		(type, peer_type, peer_id, title, config, fingerprint, created_at, updated_at)
		VALUES ('media_download', 'channel', 100, '重複任務', '{}', 'fp-1', 2, 2)`)
	if err == nil {
		t.Fatal("重複 fingerprint 應被唯一約束拒絕")
	}
}

func TestChatCompositePrimaryKey(t *testing.T) {
	db := openTestDB(t)

	// 同 peer_id 但不同 peer_type 應為兩個獨立聊天（普通群組無 access_hash → NULL）
	for _, tc := range []struct {
		typ  string
		hash *int64 // nil = NULL
	}{{"chat", nil}, {"channel", ptr(42)}} {
		if _, err := db.Exec(`INSERT INTO chats
			(peer_type, peer_id, title, access_hash, created_at, updated_at)
			VALUES (?, 100, '聊天', ?, 1, 1)`, tc.typ, tc.hash); err != nil {
			t.Fatalf("插入 %s 型聊天失敗: %v", tc.typ, err)
		}
	}

	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("複合主鍵下應存在 2 筆聊天，得 %d", n)
	}
}

func TestWithTxRollbackOnPanic(t *testing.T) {
	db := openTestDB(t)

	// 模擬交易內發生 panic，驗證 defer 必回滾且不會鎖死單連線 SQLite
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = db.WithTx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('panic_key', '"v"', 1)`); err != nil {
				return err
			}
			panic("boom")
		})
	}()
	if !panicked {
		t.Fatal("預期交易內觸發 panic")
	}

	// 單連線必須已釋放，後續查詢與寫入可正常執行，且未提交寫入已回滾
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM settings WHERE key = 'panic_key'`).Scan(&count); err != nil {
		t.Fatalf("panic 後資料庫應可繼續查詢（不應死鎖）: %v", err)
	}
	if count != 0 {
		t.Errorf("panic 後交易應已回滾，不應殘留 panic_key，得 %d", count)
	}
}

func ptr(v int64) *int64 { return &v }
