package tasks

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// 回歸：Web「設定」頁保存的 rclone 參數寫入 settings 表後，運行中的
// Worker 必須即時套用（過去只有啟動配置生效，保存看似成功卻不影響上傳）。
func TestEffectiveUploadConfigReadsRuntimeSettings(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "upload-runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	base := upload.Config{
		Path:             "rclone",
		Mode:             upload.ModeUserConfig,
		RcloneConfigPath: "/opt/tg/rclone.conf",
		Transfers:        4,
		Retries:          3,
	}
	w := &Worker{svc: NewService(db), uploadCfg: base}
	ctx := context.Background()

	// 無 settings 覆寫時沿用啟動配置；Path 會被 effectiveDataDir 的託管工具
	// 解析成絕對路徑（ResolveEffectiveToolPath 的正常行為），因此只比對其餘欄位。
	got := w.effectiveUploadConfig(ctx)
	got.Path = base.Path
	if !reflect.DeepEqual(got, base) {
		t.Fatalf("無覆寫時應沿用啟動配置，得 %+v", got)
	}

	for key, value := range map[string]string{
		"upload.config_mode": `"isolated"`,
		"upload.transfers":   `8`,
		"upload.bwlimit":     `"10M"`,
		"upload.retries":     `5`,
	} {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)", key, value); err != nil {
			t.Fatal(err)
		}
	}

	got = w.effectiveUploadConfig(ctx)
	if got.Mode != upload.ModeIsolated {
		t.Errorf("config_mode 未熱更新，得 %q", got.Mode)
	}
	if got.Transfers != 8 || got.BWLimit != "10M" || got.Retries != 5 {
		t.Errorf("傳輸參數未熱更新，得 %+v", got)
	}
	if got.RcloneConfigPath != "/opt/tg/rclone.conf" {
		t.Errorf("啟動引導項不應被 settings 覆寫，得 %q", got.RcloneConfigPath)
	}

	// 清空 bwlimit 應視為取消限速，而非沿用舊值
	if _, err := db.ExecContext(ctx,
		"UPDATE settings SET value = ? WHERE key = ?", `""`, "upload.bwlimit"); err != nil {
		t.Fatal(err)
	}
	if got := w.effectiveUploadConfig(ctx); got.BWLimit != "" {
		t.Errorf("清空 bwlimit 應取消限速，得 %q", got.BWLimit)
	}
}
