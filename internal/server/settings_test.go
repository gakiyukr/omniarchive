package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/service"
)

// newSettingsTestServer 建立含完整 schema 的輕量 Server（不啟動 HTTP 服務、
// 不產生管理員密碼檔、不接觸 Telegram 網路）。
func newSettingsTestServer(t *testing.T) *Server {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "settings-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	var key [32]byte
	return &Server{
		cfg:       cfg,
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		db:        db,
		credStore: service.NewCredentialStore(db, key, cfg.Telegram),
	}
}

func putSettings(t *testing.T, s *Server, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	s.handleSettingsPut(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings 狀態 %d：%s", rec.Code, rec.Body.String())
	}
}

func getSettings(t *testing.T, s *Server) settingsData {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	rec := httptest.NewRecorder()
	s.handleSettingsGet(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings 狀態 %d：%s", rec.Code, rec.Body.String())
	}
	var view settingsData
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("解析 settingsView 失敗: %v", err)
	}
	return view
}

// 回歸：過去 GET /api/settings 只回啟動配置，導致上傳頁保存的預設目標
// 存得進 settings 表卻讀不回來（UI 顯示未保存、補上傳讀不到目標）。
func TestSettingsRoundTripPersistedValues(t *testing.T) {
	s := newSettingsTestServer(t)
	putSettings(t, s, map[string]any{
		settingDefaultRemote:      "R2",
		settingDefaultRemotePath:  "archive/2026",
		settingDefaultFolder:      "我的資料夾",
		"upload.transfers":        8,
		"upload.config_mode":      "user_config",
		"limits.download_workers": 5,
	})

	view := getSettings(t, s)
	if view.Upload.DefaultRemote != "R2" {
		t.Errorf("預設 Remote 未回讀，得 %q", view.Upload.DefaultRemote)
	}
	if view.Upload.DefaultRemotePath != "archive/2026" {
		t.Errorf("預設路徑未回讀，得 %q", view.Upload.DefaultRemotePath)
	}
	if view.Upload.DefaultFolder != "我的資料夾" {
		t.Errorf("預設資料夾名未回讀，得 %q", view.Upload.DefaultFolder)
	}
	if view.Upload.Transfers != 8 {
		t.Errorf("數字型設定未回讀，得 %d", view.Upload.Transfers)
	}
	if view.Limits.DownloadWorkers != 5 {
		t.Errorf("limits 設定未回讀，得 %d", view.Limits.DownloadWorkers)
	}
}

// 回歸：純 remote 名（未填路徑）必須正規化為含冒號的 rclone 目標，
// 否則 upload.Client 會以「不含 remote 前綴」拒絕上傳。
func TestNormalizeRemoteTarget(t *testing.T) {
	cases := []struct {
		name, remote, path, want string
	}{
		{"pure remote", "R2", "", "R2:"},
		{"remote and path", "R2", "archive/2026", "R2:archive/2026"},
		{"leading slash path", "R2", "/archive/2026/", "R2:archive/2026"},
		{"already colon", "R2:", "", "R2:"},
		{"colon plus path", "R2:", "archive", "R2:archive"},
		{"full target kept", "R2:archive/2026", "", "R2:archive/2026"},
		{"full target ignores extra path", "R2:archive/2026", "x", "R2:archive/2026"},
		{"trailing slash", "R2:archive/2026/", "", "R2:archive/2026"},
		{"empty", "", "archive", ""},
		{"whitespace", "  R2  ", " ", "R2:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeRemoteTarget(tc.remote, tc.path); got != tc.want {
				t.Errorf("normalizeRemoteTarget(%q, %q) = %q，預期 %q",
					tc.remote, tc.path, got, tc.want)
			}
		})
	}
}

// 任務建立：未指定目標時自動套用預設並啟用 auto_upload；
// 顯式指定時保留其目標（含已帶路徑者），且 auto_upload 語意不被覆寫。
func TestTaskTargetUsesSavedDefault(t *testing.T) {
	s := newSettingsTestServer(t)
	ctx := context.Background()

	if target, auto := s.taskTarget(ctx, "", nil); target != "" || auto {
		t.Fatalf("未設定預設時不應產生目標，得 (%q, %v)", target, auto)
	}

	putSettings(t, s, map[string]any{
		settingDefaultRemote:     "R2",
		settingDefaultRemotePath: "archive/2026",
	})

	target, auto := s.taskTarget(ctx, "", nil)
	if target != "R2:archive/2026" || !auto {
		t.Errorf("預設目標套用錯誤，得 (%q, %v)", target, auto)
	}

	f := false
	target, auto = s.taskTarget(ctx, "s3:backup", &f)
	if target != "s3:backup" || auto {
		t.Errorf("顯式 false 不應被覆寫，得 (%q, %v)", target, auto)
	}

	target, auto = s.taskTarget(ctx, "s3", nil)
	if target != "s3:" || !auto {
		t.Errorf("顯式 Remote 未帶 auto_upload 應自動上傳，得 (%q, %v)", target, auto)
	}
}

// 「補上傳」即使請求不帶 remote，也必須回退到保存的預設目標。
func TestUploadTargetFallsBackToDefault(t *testing.T) {
	s := newSettingsTestServer(t)
	ctx := context.Background()
	if got := s.uploadTarget(ctx, "", ""); got != "" {
		t.Errorf("未設定預設時應為空，得 %q", got)
	}

	putSettings(t, s, map[string]any{
		settingDefaultRemote:     "R2",
		settingDefaultRemotePath: "archive/2026",
	})

	if got := s.uploadTarget(ctx, "", ""); got != "R2:archive/2026" {
		t.Errorf("補上傳未回退預設目標，得 %q", got)
	}
	if got := s.uploadTarget(ctx, "gdrive", "backup"); got != "gdrive:backup" {
		t.Errorf("顯式目標應優先，得 %q", got)
	}
}
