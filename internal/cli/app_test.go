package cli

import (
	"testing"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// 回歸：rclone_config_path 過去只在 Web 的 /api/rclone/remotes 傳遞，
// CLI daemon / 前台任務 / remotes 指令都漏掉，導致「列表看得到 Remote，
// 實際上傳卻讀不到非預設位置的 rclone.conf」。改由 App.uploadConfig 統一組裝。
// 命令說明標示支援 --status，但過去從未註冊該旗標，
// 執行 `uploads list --status success` 會直接回 unknown flag。
func TestUploadsListStatusFlagRegistered(t *testing.T) {
	cmd := newUploadsListCmd(&globalFlags{})
	flag := cmd.Flags().Lookup("status")
	if flag == nil {
		t.Fatal("uploads list 應註冊 --status 旗標")
	}
	if flag.DefValue != "" {
		t.Errorf("--status 預設應為空（列出全部），得 %q", flag.DefValue)
	}
}

func TestUploadConfigCarriesRcloneConfigPath(t *testing.T) {
	cfg := config.Default()
	cfg.Upload.RclonePath = "/usr/bin/rclone"
	cfg.Upload.ConfigMode = upload.ModeUserConfig
	cfg.Upload.RcloneConfigPath = "/opt/tg/rclone.conf"
	cfg.Upload.Transfers = 6
	cfg.Upload.BWLimit = "10M"
	cfg.Upload.Retries = 7

	app := &App{Cfg: cfg}
	got := app.uploadConfig()

	if got.Path != cfg.Upload.RclonePath {
		t.Errorf("Path = %q", got.Path)
	}
	if got.Mode != upload.ModeUserConfig {
		t.Errorf("Mode = %q", got.Mode)
	}
	if got.RcloneConfigPath != "/opt/tg/rclone.conf" {
		t.Errorf("RcloneConfigPath 遺失，得 %q", got.RcloneConfigPath)
	}
	if got.Transfers != 6 || got.BWLimit != "10M" || got.Retries != 7 {
		t.Errorf("傳輸參數未完整帶入，得 %+v", got)
	}
}
