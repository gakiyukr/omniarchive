package upload

import (
	"errors"
	"strings"
	"testing"
)

func TestParseStatsLine(t *testing.T) {
	// 實測樣本（rclone v1.75.0，--use-json-log）
	sample := `{"time":"2026-11-14T21:17:16.4121574+08:00","level":"notice","msg":"\nTransferred:   \t         38 B / 38 B, 100%, 0 B/s, ETA -\n","stats":{"bytes":38,"checks":0,"deletedDirs":0,"deletes":0,"elapsedTime":0.0020717,"errors":0,"eta":null,"fatalError":false,"listed":0,"renames":0,"retryError":false,"serverSideCopies":0,"serverSideCopyBytes":0,"serverSideMoveBytes":0,"serverSideMoves":0,"speed":0,"totalBytes":38,"totalChecks":0,"totalTransfers":1,"transferTime":0.0020717,"transfers":1},"source":"accounting/stats.go:551"}`

	st := parseStatsLine([]byte(sample))
	if st == nil {
		t.Fatal("實測 stats 行應可解析")
	}
	if st.Bytes != 38 || st.TotalBytes != 38 {
		t.Errorf("位元組數解析錯誤：done=%d total=%d", st.Bytes, st.TotalBytes)
	}
	if st.ElapsedTime < 0 {
		t.Error("elapsedTime 應非負")
	}
}

func TestParseStatsLineNonStats(t *testing.T) {
	if parseStatsLine([]byte(`{"time":"...","level":"info","msg":"starting"}`)) != nil {
		t.Error("無 stats 欄位的日誌行應回 nil")
	}
	if parseStatsLine([]byte("NOTICE: plain text")) != nil {
		t.Error("非 JSON 行應回 nil")
	}
	if parseStatsLine(nil) != nil {
		t.Error("空行應回 nil")
	}
}

func TestSplitRemotePath(t *testing.T) {
	remote, path, err := SplitRemotePath("gdrive:archive/media/2026.zip")
	if err != nil {
		t.Fatal(err)
	}
	if remote != "gdrive" || path != "archive/media/2026.zip" {
		t.Errorf("拆分錯誤：%q %q", remote, path)
	}
	if _, _, err := SplitRemotePath("C:/local/path.zip"); err == nil {
		t.Error("無 remote 前綴的路徑應報錯（防誤傳本地）")
	}
	if _, _, err := SplitRemotePath(":noremote"); err == nil {
		t.Error("空 remote 名應報錯")
	}
}

func TestNewClientModeValidation(t *testing.T) {
	if _, err := NewClient(Config{Path: "rclone", Mode: "bogus"}); err == nil {
		t.Error("無效模式應報錯")
	}
	c, err := NewClient(Config{Path: "rclone"})
	if err != nil {
		t.Fatal(err)
	}
	if c.cfg.Mode != ModeUserConfig {
		t.Errorf("預設模式應為 user_config，得 %q", c.cfg.Mode)
	}
	// user_config 模式的 baseArgs 不應含 --config（保證既有 Remote 可用）
	args := c.baseArgs()
	for _, a := range args {
		if a == "--config" {
			t.Error("user_config 模式不得傳 --config")
		}
	}
	// isolated 模式必須傳 --config ""
	iso, _ := NewClient(Config{Path: "rclone", Mode: ModeIsolated})
	args = iso.baseArgs()
	if len(args) < 2 || args[0] != "--config" || args[1] != "" {
		t.Errorf("isolated 模式應以 --config \"\" 開頭，得 %v", args)
	}
	// 環境變數最小化：PATH/HOME + Windows 定位 rclone.conf 所需變數 + 注入項
	t.Setenv("RCLONE_CONFIG_TEST_TYPE", "s3")
	env := iso.env()
	sawInjected := false
	for _, kv := range env {
		key := strings.SplitN(kv, "=", 2)[0]
		if strings.HasPrefix(key, "RCLONE_CONFIG_") {
			sawInjected = true
			continue
		}
		switch key {
		case "PATH", "HOME",
			"APPDATA", "LOCALAPPDATA", "USERPROFILE", "SystemRoot", "ComSpec", "TEMP", "TMP":
		default:
			t.Errorf("環境變數超出白名單：%s", key)
		}
	}
	if !sawInjected {
		t.Error("isolated 模式應沿用進程環境的 RCLONE_CONFIG_* 憑證變數")
	}
}

// isolated 模式：ExtraEnv 覆寫進程環境同名 RCLONE_CONFIG_*，且不可重複。
func TestIsolatedEnvOverrideNoDuplicate(t *testing.T) {
	t.Setenv("RCLONE_CONFIG_TEST_TYPE", "s3")
	c, err := NewClient(Config{
		Path: "rclone", Mode: ModeIsolated,
		ExtraEnv: []string{"RCLONE_CONFIG_TEST_TYPE=webdav"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, kv := range c.env() {
		if strings.HasPrefix(kv, "RCLONE_CONFIG_TEST_TYPE=") {
			values = append(values, kv)
		}
	}
	if len(values) != 1 || values[0] != "RCLONE_CONFIG_TEST_TYPE=webdav" {
		t.Errorf("ExtraEnv 應覆寫且不出現重複項，得 %v", values)
	}
}

// 位置參數（src/dst）必須位於 -- 之後，避免以 - 開頭的 remote 被當旗標。
func TestUploadArgsTerminateFlagsBeforePositional(t *testing.T) {
	c, err := NewClient(Config{Path: "rclone"})
	if err != nil {
		t.Fatal(err)
	}
	args := c.uploadArgs("copyto", "/tmp/a.bin", "-evil:path")
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		t.Fatalf("upload args 缺少 -- 終止旗標：%v", args)
	}
	if sep+2 >= len(args) || args[sep+1] != "/tmp/a.bin" || args[sep+2] != "-evil:path" {
		t.Errorf("src/dst 應緊接在 -- 之後，得 %v", args)
	}
	for _, a := range args[:sep] {
		if a == "/tmp/a.bin" || a == "-evil:path" {
			t.Errorf("位置參數不可出現在 -- 之前：%v", args)
		}
	}
}

// user_config 模式下若明確指定配置檔路徑，所有 rclone 命令都要帶
// --config <path>；isolated 模式仍以 --config "" 優先。
func TestRcloneConfigPathArgv(t *testing.T) {
	c, err := NewClient(Config{Path: "rclone", RcloneConfigPath: "/opt/tg/rclone.conf"})
	if err != nil {
		t.Fatal(err)
	}
	args := c.baseArgs()
	if len(args) != 2 || args[0] != "--config" || args[1] != "/opt/tg/rclone.conf" {
		t.Fatalf("user_config + 明確配置路徑應帶 --config <path>，得 %v", args)
	}
	iso, err := NewClient(Config{
		Path: "rclone", Mode: ModeIsolated, RcloneConfigPath: "/opt/tg/rclone.conf",
	})
	if err != nil {
		t.Fatal(err)
	}
	args = iso.baseArgs()
	if len(args) != 2 || args[0] != "--config" || args[1] != "" {
		t.Errorf("isolated 模式應優先使用 --config \"\"，得 %v", args)
	}
}

func TestExitErrorUnwrapAndDetail(t *testing.T) {
	base := errors.New("exit status 1")
	ee := &ExitError{Exit: 1, Err: base, Detail: "Failed to copy: access denied"}
	if !errors.Is(ee, base) {
		t.Error("ExitError.Unwrap 應保留底層錯誤鏈")
	}
	if !strings.Contains(ee.Error(), "access denied") {
		t.Errorf("ExitError.Error 應帶出 stderr 錯誤詳情，得 %q", ee.Error())
	}

	if got := extractErrorDetail([]byte(`{"level":"error","msg":"quota exceeded"}`)); got != "quota exceeded" {
		t.Errorf("應擷取 JSON error 訊息，得 %q", got)
	}
	if got := extractErrorDetail([]byte(`{"level":"notice","msg":"ignore me"}`)); got != "" {
		t.Errorf("notice 等級 JSON 不應視為錯誤詳情，得 %q", got)
	}
	if got := extractErrorDetail([]byte("plain error text")); got != "plain error text" {
		t.Errorf("非 JSON 純文字 stderr 應保留，得 %q", got)
	}
}
