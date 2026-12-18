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
		if err := db.WithTx(func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				return fmt.Errorf("database: 執行遷移 %s 失敗: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
				version, time.Now().UnixMilli(),
			); err != nil {
				return fmt.Errorf("database: 記錄遷移版本 %d 失敗: %w", version, err)
			}
			return nil
		}); err != nil {
			return err
		}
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
