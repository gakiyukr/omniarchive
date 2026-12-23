package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/oidc"
)

// writeCLIConfig 寫出指向暫存資料目錄與測試 redirect_uri 的 config.yaml。
func writeCLIConfig(t *testing.T, extra string) (configPath, dataDir string) {
	t.Helper()
	dir := t.TempDir()
	dataDir = filepath.Join(dir, "data")
	cfgYAML := `
storage:
  data_dir: ` + filepath.ToSlash(dataDir) + `
auth:
  oidc:
    enabled: false
    redirect_url: https://archive.example.com/api/auth/oidc/callback
` + extra
	configPath = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return configPath, dataDir
}

// runRootCapture 執行 CLI 並擷取標準輸出（命令內部以 fmt.Printf 輸出）。
func runRootCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	root := NewRootCmd()
	root.SetArgs(args)
	root.SilenceErrors = true
	root.SilenceUsage = true
	execErr := root.Execute()
	w.Close()
	os.Stdout = old
	out := <-done
	r.Close()
	return out, execErr
}

func hashOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// emergency-login 產生 base64url 無填充 token，資料庫只存 SHA-256 雜湊與時間，不存明文。
func TestEmergencyLoginTokenPayload(t *testing.T) {
	cfgPath, dataDir := writeCLIConfig(t, "")
	out, err := runRootCapture(t, "--config", cfgPath, "admin", "emergency-login", "--ttl", "5m")
	if err != nil {
		t.Fatalf("emergency-login 應成功: %v", err)
	}
	if !strings.Contains(out, "單次有效") || !strings.Contains(out, "TTL") {
		t.Fatalf("輸出應提醒單次有效與 TTL：%s", out)
	}
	re := regexp.MustCompile(`https://archive\.example\.com/emergency#([A-Za-z0-9_-]+)`)
	m := re.FindStringSubmatch(out)
	if len(m) != 2 {
		t.Fatalf("輸出應包含由 redirect_uri 推導的應急連結，得：%s", out)
	}
	raw := m[1]
	if strings.ContainsAny(raw, "=") {
		t.Fatalf("token 應為 base64url 無填充，得 %q", raw)
	}
	db, err := database.Open(filepath.Join(dataDir, "omniarchive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var stored string
	if err := db.QueryRow("SELECT value FROM settings WHERE key = ?", oidc.SettingEmergencyToken).Scan(&stored); err != nil {
		t.Fatalf("應寫入 auth.emergency_token: %v", err)
	}
	if strings.Contains(stored, raw) {
		t.Fatal("資料庫不得保存明文應急 token")
	}
	if strings.Contains(stored, "https://") {
		t.Fatal("資料庫不得保存連結")
	}
	var rec emergencyTokenPayload
	if err := json.Unmarshal([]byte(stored), &rec); err != nil {
		t.Fatalf("auth.emergency_token 應為單一 JSON 物件: %v", err)
	}
	if rec.SHA256 != hashOf(raw) {
		t.Fatalf("sha256 欄位應等於 token 雜湊，得 %q", rec.SHA256)
	}
	if rec.ExpiresAt-rec.CreatedAt != (5 * time.Minute).Milliseconds() {
		t.Fatalf("expires_at - created_at 應為 5 分鐘，得 %d", rec.ExpiresAt-rec.CreatedAt)
	}
	if rec.CreatedAt <= 0 {
		t.Fatalf("created_at 應有值，得 %d", rec.CreatedAt)
	}
}

// --base-url 可覆蓋由 redirect_uri 推導的站點基底。
func TestEmergencyLoginBaseURLOverride(t *testing.T) {
	cfgPath, _ := writeCLIConfig(t, "")
	out, err := runRootCapture(t, "--config", cfgPath, "admin", "emergency-login",
		"--base-url", "https://archive.example.org/", "--ttl", "2m")
	if err != nil {
		t.Fatalf("emergency-login 應成功: %v", err)
	}
	if !strings.Contains(out, "https://archive.example.org/emergency#") {
		t.Fatalf("應使用 --base-url 覆蓋，得：%s", out)
	}
}

// 重複產生連結會直接覆蓋舊的未使用 token（只保留最新一個）。
func TestStoreEmergencyTokenOverwritesOld(t *testing.T) {
	_, dataDir := writeCLIConfig(t, "")
	db, err := database.Open(filepath.Join(dataDir, "omniarchive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw1, _, err := newEmergencyToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := storeEmergencyToken(t.Context(), db, raw1, time.Minute, now); err != nil {
		t.Fatal(err)
	}
	raw2, _, err := newEmergencyToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeEmergencyToken(t.Context(), db, raw2, 2*time.Minute, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.QueryRow("SELECT value FROM settings WHERE key = ?", oidc.SettingEmergencyToken).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var rec emergencyTokenPayload
	if err := json.Unmarshal([]byte(stored), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.SHA256 != hashOf(raw2) || rec.SHA256 == hashOf(raw1) {
		t.Fatalf("應覆蓋為最新 token 的雜湊，得 %q", rec.SHA256)
	}
	if strings.Contains(stored, raw2) || strings.Contains(stored, raw1) {
		t.Fatal("不得保存任何明文 token")
	}
}

// deriveBaseURL：由 redirect_uri 取 scheme+host，或使用 --base-url；拒絕無效值。
func TestDeriveBaseURL(t *testing.T) {
	got, err := deriveBaseURL("", "https://archive.example.com/api/auth/oidc/callback")
	if err != nil || got != "https://archive.example.com" {
		t.Fatalf("應由 redirect_uri 推導 scheme+host，得 %q err=%v", got, err)
	}
	got, err = deriveBaseURL("https://custom.example.org/", "")
	if err != nil || got != "https://custom.example.org" {
		t.Fatalf("--base-url 應去除尾斜線，得 %q err=%v", got, err)
	}
	if _, err := deriveBaseURL("", ""); err == nil {
		t.Fatal("沒有 redirect_uri 且未給 --base-url 應回錯")
	}
	if _, err := deriveBaseURL("ftp://example.com", ""); err == nil {
		t.Fatal("非 http(s) base URL 應回錯")
	}
}

// emergency-revoke：刪除未使用的 token 並撤銷所有應急會話，不動 SSO 會話。
func TestEmergencyRevokeCommand(t *testing.T) {
	cfgPath, dataDir := writeCLIConfig(t, "")
	db, err := database.Open(filepath.Join(dataDir, "omniarchive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, _, err := newEmergencyToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeEmergencyToken(t.Context(), db, raw, time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, tc := range []struct{ hash, method string }{
		{"emergency-hash", "emergency"},
		{"oidc-hash", "oidc"},
	} {
		if _, err := db.Exec(`INSERT INTO sessions
			(token_hash, csrf_token, created_ip, created_at, last_seen_at, expires_at, auth_method, subject, email)
			VALUES (?, 'csrf', '127.0.0.1', ?, ?, ?, ?, 'sub', 'owner@example.com')`,
			tc.hash, now, now, now+3600_000, tc.method); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runRootCapture(t, "--config", cfgPath, "admin", "emergency-revoke")
	if err != nil {
		t.Fatalf("emergency-revoke 應成功: %v", err)
	}
	if !strings.Contains(out, "已清除") || !strings.Contains(out, "1 個") {
		t.Fatalf("輸出應包含清除與撤銷數量：%s", out)
	}
	var tokenCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM settings WHERE key = ?", oidc.SettingEmergencyToken).Scan(&tokenCount); err != nil {
		t.Fatal(err)
	}
	if tokenCount != 0 {
		t.Fatal("應刪除未使用的 emergency token")
	}
	var emergencyRevoked int
	if err := db.QueryRow("SELECT COUNT(*) FROM sessions WHERE token_hash = 'emergency-hash' AND revoked_at IS NOT NULL").Scan(&emergencyRevoked); err != nil {
		t.Fatal(err)
	}
	if emergencyRevoked != 1 {
		t.Fatal("應撤銷 emergency 會話")
	}
	var oidcRevoked int
	if err := db.QueryRow("SELECT COUNT(*) FROM sessions WHERE token_hash = 'oidc-hash' AND revoked_at IS NOT NULL").Scan(&oidcRevoked); err != nil {
		t.Fatal(err)
	}
	if oidcRevoked != 0 {
		t.Fatal("不應撤銷一般 SSO 會話")
	}
}

// reset-sub：清除 owner_sub 並輸出舊值前 8 碼。
func TestResetSubCommand(t *testing.T) {
	cfgPath, dataDir := writeCLIConfig(t, "")
	db, err := database.Open(filepath.Join(dataDir, "omniarchive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, 0)`,
		oidc.SettingOwnerSub, mustJSONForTest("abcdef1234567890")); err != nil {
		t.Fatal(err)
	}
	out, err := runRootCapture(t, "--config", cfgPath, "admin", "reset-sub")
	if err != nil {
		t.Fatalf("reset-sub 應成功: %v", err)
	}
	if !strings.Contains(out, "abcdef12") {
		t.Fatalf("輸出應包含舊值前 8 碼，得：%s", out)
	}
	if strings.Contains(out, "abcdef1234567890") {
		t.Fatalf("不得輸出完整舊值，得：%s", out)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM settings WHERE key = ?", oidc.SettingOwnerSub).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("應清除 owner_sub")
	}
	out2, err := runRootCapture(t, "--config", cfgPath, "admin", "reset-sub")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2, "未鎖定") {
		t.Fatalf("再次執行應提示未鎖定，得：%s", out2)
	}
}

func mustJSONForTest(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// CLI 開啟 SQLite 時 DSN 已設 busy_timeout(5000)，伺服器常駐時寫入不會立刻被鎖死。
func TestCLIDatabaseBusyTimeout(t *testing.T) {
	_, dataDir := writeCLIConfig(t, "")
	db, err := database.Open(filepath.Join(dataDir, "omniarchive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ms int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil {
		t.Fatal(err)
	}
	if ms != 5000 {
		t.Fatalf("busy_timeout 應為 5000ms，得 %d", ms)
	}
}
