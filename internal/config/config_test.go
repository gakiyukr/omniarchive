package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultNormalize(t *testing.T) {
	cfg := Default()
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize 失敗: %v", err)
	}

	if cfg.Upload.ConfigMode != ModeUserConfig {
		t.Errorf("預設上傳模式應為 user_config，得 %q", cfg.Upload.ConfigMode)
	}
	if cfg.Server.Listen != "127.0.0.1:8080" {
		t.Errorf("預設監聽應為 127.0.0.1:8080，得 %q", cfg.Server.Listen)
	}
	if !filepath.IsAbs(cfg.Storage.DataDir) {
		t.Errorf("Normalize 後 data_dir 應為絕對路徑，得 %q", cfg.Storage.DataDir)
	}
	// 派生路徑應位於 data_dir 之下
	if filepath.Dir(cfg.Paths.DB) != cfg.Storage.DataDir {
		t.Errorf("資料庫路徑應位於 data_dir 下，得 %q", cfg.Paths.DB)
	}
	if cfg.Paths.Session == "" || cfg.Paths.MasterKey == "" || cfg.Paths.Logs == "" {
		t.Error("派生路徑不可為空")
	}
}

func TestNormalizeInvalidUploadMode(t *testing.T) {
	cfg := Default()
	cfg.Upload.ConfigMode = "bogus"
	if err := cfg.Normalize(); err == nil {
		t.Fatal("無效的 config_mode 應回傳錯誤")
	}
}

func TestLoadYAMLKeepsDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// 只設定 download_workers：其餘欄位應保留預設值
	yamlContent := "limits:\n  download_workers: 7\n"
	if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path, Overrides{})
	if err != nil {
		t.Fatalf("Load 失敗: %v", err)
	}
	if cfg.Limits.DownloadWorkers != 7 {
		t.Errorf("download_workers 應為 7，得 %d", cfg.Limits.DownloadWorkers)
	}
	if cfg.Limits.UploadWorkers != 2 {
		t.Errorf("未設定的 upload_workers 應保留預設 2，得 %d", cfg.Limits.UploadWorkers)
	}
	if cfg.Paths.ConfigFile != path {
		t.Errorf("Paths.ConfigFile 應記錄來源路徑，得 %q", cfg.Paths.ConfigFile)
	}
}

func TestLoadEnvironmentOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envAPIID, "12345")
	t.Setenv(envAPIHash, "deadbeef")
	t.Setenv(envDataDir, dir)
	t.Setenv(envLogLevel, "debug")
	t.Setenv(envUploadMode, "isolated")

	cfg, err := Load("", Overrides{})
	if err != nil {
		t.Fatalf("Load 失敗: %v", err)
	}
	if cfg.Telegram.APIID != 12345 {
		t.Errorf("API ID 應由環境變數覆蓋為 12345，得 %d", cfg.Telegram.APIID)
	}
	if cfg.Telegram.APIHash != "deadbeef" {
		t.Errorf("API Hash 應由環境變數覆蓋，得 %q", cfg.Telegram.APIHash)
	}
	if cfg.Storage.DataDir != dir {
		t.Errorf("data_dir 應由環境變數覆蓋，得 %q", cfg.Storage.DataDir)
	}
	if cfg.Logging.Level != "debug" {
		t.Errorf("log level 應為 debug，得 %q", cfg.Logging.Level)
	}
	if cfg.Upload.ConfigMode != ModeIsolated {
		t.Errorf("上傳模式應為 isolated，得 %q", cfg.Upload.ConfigMode)
	}
}

func TestOverridesWinOverEnv(t *testing.T) {
	t.Setenv(envDataDir, "from-env")
	cfg, err := Load("", Overrides{DataDir: "from-flag"})
	if err != nil {
		t.Fatalf("Load 失敗: %v", err)
	}
	if !filepath.IsAbs(cfg.Storage.DataDir) || filepath.Base(cfg.Storage.DataDir) != "from-flag" {
		t.Errorf("旗標覆蓋應優先於環境變數，得 %q", cfg.Storage.DataDir)
	}
}

func TestRedacted(t *testing.T) {
	cfg := Default()
	cfg.Telegram.APIHash = "super-secret"
	cfg.Auth.AdminPassword = "hunter2"

	r := cfg.Redacted()
	if r.Telegram.APIHash != "***" {
		t.Errorf("API Hash 應被遮罩，得 %q", r.Telegram.APIHash)
	}
	if r.Auth.AdminPassword != "***" {
		t.Errorf("管理員密碼應被遮罩，得 %q", r.Auth.AdminPassword)
	}
	// 原物件不應被修改
	if cfg.Telegram.APIHash != "super-secret" {
		t.Error("Redacted 不應修改原配置")
	}
}

func TestSearchPathExplicit(t *testing.T) {
	if got := SearchPath("/tmp/x.yaml"); got != "/tmp/x.yaml" {
		t.Errorf("顯式路徑應原樣回傳，得 %q", got)
	}
	if got := SearchPath(""); got != "" {
		t.Errorf("無任何配置檔時應回傳空字串，得 %q", got)
	}
}
