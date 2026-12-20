package database

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate 依序應用尚未執行的版本遷移；冪等，可重複呼叫。
// 每個遷移檔在單一事務中執行並記錄版本，半失敗不會留下部分應用的 schema。
func (db *DB) Migrate(ctx context.Context) error {
	// 版本表自身以 CREATE IF NOT EXISTS 建立即可，不需納入版本管理
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("database: 建立 schema_migrations 失敗: %w", err)
	}

	applied, err := db.appliedVersions(ctx)
	if err != nil {
		return err
	}

	entries, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("database: 列舉遷移檔失敗: %w", err)
	}
	// 檔名前綴 NNNN_ 保證字典序即版本序
	sort.Strings(entries)

	for _, name := range entries {
		version, err := parseVersion(name)
		if err != nil {
			return err
		}
		if applied[version] {
			continue
		}
		body, err := migrationsFS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("database: 讀取遷移檔 %s 失敗: %w", name, err)
		}
		// 版本清單在事務外讀取，兩個程序同時啟動（例如 systemd 重啟服務的同時
		// 執行任一 CLI，所有 CLI 都會呼叫 Migrate）時可能都判定未套用。
		// 因此在事務內重新檢查，已套用就跳過；INSERT 用 OR IGNORE 容忍競態敗方。
		skipped := false
		if err := db.WithTx(func(tx *sql.Tx) error {
			var done int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version).Scan(&done); err != nil {
				return err
			}
			if done > 0 {
				skipped = true
				return nil
			}
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				// 另一程序可能剛在同一秒套用完成：版本已記錄則視為成功
				var done2 int
				if qerr := tx.QueryRowContext(ctx,
					"SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version).Scan(&done2); qerr == nil && done2 > 0 {
					skipped = true
					return nil
				}
				return fmt.Errorf("database: 執行遷移 %s 失敗: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
				version, time.Now().UnixMilli(),
			); err != nil {
				// UNIQUE 衝突代表另一程序已記錄同一版本，屬可接受的競態結果
				var done3 int
				if qerr := tx.QueryRowContext(ctx,
					"SELECT COUNT(*) FROM schema_migrations WHERE version = ?", version).Scan(&done3); qerr == nil && done3 > 0 {
					return nil
				}
				return fmt.Errorf("database: 記錄遷移版本 %d 失敗: %w", version, err)
			}
			return nil
		}); err != nil {
			return err
		}
		_ = skipped
	}
	return nil
}

// appliedVersions 讀取已應用的版本集合。
func (db *DB) appliedVersions(ctx context.Context) (map[int]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("database: 查詢遷移版本失敗: %w", err)
	}
	defer rows.Close()

	versions := make(map[int]bool)
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("database: 讀取遷移版本失敗: %w", err)
		}
		versions[v] = true
	}
	return versions, rows.Err()
}

// parseVersion 從遷移檔名解析版本號（"0001_init.sql" → 1）。
func parseVersion(name string) (int, error) {
	base := name[strings.LastIndex(name, "/")+1:]
	prefix, _, ok := strings.Cut(base, "_")
	if !ok {
		return 0, fmt.Errorf("database: 遷移檔名 %s 缺少版本前綴", name)
	}
	v, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, fmt.Errorf("database: 遷移檔名 %s 的版本前綴非法", name)
	}
	return v, nil
}
