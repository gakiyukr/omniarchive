// Package database 封裝 SQLite（modernc.org/sqlite，純 Go、無 CGO）連線、
// PRAGMA 與版本遷移。
//
// 併發約定（架構文件 §8 風險 #5）：整個程序共用單一 *sql.DB，並將連線數
// 限制為 1，使寫入天然串行化；配合 WAL 與 busy_timeout(5000) 避免
// 純 Go 驅動常見的 SQLITE_BUSY。本系統為任務資料庫，讀寫量低，
// 串行化不構成效能瓶頸。
package database

import (
	"database/sql"
	"fmt"
	"path/filepath"

	_ "modernc.org/sqlite" // 註冊 "sqlite" 驅動（純 Go，無 CGO）
)

// DB 為 omniarchive 的 SQLite 控制代碼。
type DB struct {
	*sql.DB
	path string
}

// Open 開啟（必要時建立）SQLite 資料庫並套用 PRAGMA（WAL、busy_timeout、外鍵）。
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, fmt.Errorf("database: 資料庫路徑不可為空")
	}
	sqlDB, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("database: 開啟資料庫失敗: %w", err)
	}
	// 單一連線：寫入串行化，避免多連線寫鎖衝突（見包註釋）
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("database: 連線測試失敗: %w", err)
	}
	return &DB{DB: sqlDB, path: path}, nil
}

// buildDSN 組裝帶 PRAGMA 的 DSN。
// modernc 驅動以 "_pragma=name(value)" 查詢參數套用連線期指示；
// 路徑統一轉為斜線分隔（Windows 磁碟機代號「C:/...」不含 file:// 前綴，
// 驅動以 '?' 分離參數後將其直接視為檔名）。
func buildDSN(path string) string {
	const pragmas = "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	return filepath.ToSlash(path) + pragmas
}

// Path 回傳資料庫檔案路徑。
func (db *DB) Path() string { return db.path }

// JournalMode 回傳目前 journal_mode（診斷與測試用）。
func (db *DB) JournalMode() (string, error) {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return "", fmt.Errorf("database: 查詢 journal_mode 失敗: %w", err)
	}
	return mode, nil
}

// WithTx 在單一事務中執行 fn；fn 回傳錯誤或發生 panic 時皆必回滾，
// 避免 MaxOpenConns(1) 單連線資料庫被未關閉事務永久鎖死。
func (db *DB) WithTx(fn func(tx *sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("database: 開啟事務失敗: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("database: 提交事務失敗: %w", err)
	}
	committed = true
	return nil
}
