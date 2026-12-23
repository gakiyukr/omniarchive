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

	"github.com/gakiyukr/omniarchive/internal/bot"
	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/notify"
	"github.com/gakiyukr/omniarchive/internal/plugins"
	"github.com/gakiyukr/omniarchive/internal/rules"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
)

func newSaveAnyTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "saveany-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	key, err := crypt.EnsureKey(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	taskSvc := tasks.NewService(db)
	rulesSvc := rules.NewService(db)
	pluginsSvc := plugins.NewService(db, log)
	helperBotsSvc := service.NewHelperBotService(db, key)
	notifySvc := notify.NewService(db, key, log)
	botCtrl := bot.NewController(bot.Deps{
		DB:      db,
		Key:     key,
		Tasks:   taskSvc,
		Rules:   rulesSvc,
		Plugins: pluginsSvc,
		Log:     log,
	})
	s := &Server{
		cfg:       cfg,
		log:       log,
		db:        db,
		key:       key,
		credStore: service.NewCredentialStore(db, key, cfg.Telegram),
	}
	s.SetTaskService(taskSvc)
	s.SetAutomationServices(rulesSvc, pluginsSvc, helperBotsSvc, notifySvc, botCtrl)
	return s
}

func doJSON(t *testing.T, h http.HandlerFunc, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		buf = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, buf)
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestSaveAnyAPIsRulesPluginsWebhooksBotAndSettings(t *testing.T) {
	s := newSaveAnyTestServer(t)

	// 1. 規則引擎：匯入預設 + 列表
	rec := doJSON(t, s.handleRulesImportPresets, http.MethodPost, "/api/rules/presets", map[string]any{"target_remote": "cloud"})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed-presets 失敗: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s.handleRulesList, http.MethodGet, "/api/rules", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rules list 失敗: %d %s", rec.Code, rec.Body.String())
	}

	// 2. JS 插件：建立內建 FxTwitter 範例 + 列表
	rec = doJSON(t, s.handleParsersSave, http.MethodPost, "/api/parsers", map[string]any{
		"script":  plugins.ExampleFXTwitterScript,
		"enabled": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("parsers create 失敗: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s.handleParsersList, http.MethodGet, "/api/parsers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("parsers list 失敗: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Webhooks：建立 + 列表
	rec = doJSON(t, s.handleWebhooksCreate, http.MethodPost, "/api/webhooks", map[string]any{
		"name":    "測試通知",
		"kind":    "webhook",
		"target":  "https://example.com/hook",
		"secret":  "sec123",
		"events":  []string{"task_completed"},
		"enabled": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("webhooks create 失敗: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Telegram Bot 設定儲存與讀取（Token 必須脫敏不回傳明文）
	rec = doJSON(t, s.handleBotConfigPut, http.MethodPut, "/api/bot/config", map[string]any{
		"enabled":        true,
		"notify_enabled": true,
		"token":          "123456:FAKE_TOKEN_FOR_TEST",
		"allowed_users":  []int64{10001, 10002},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("bot config put 失敗: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s.handleBotConfigGet, http.MethodGet, "/api/bot/config", nil)
	if rec.Code != http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("FAKE_TOKEN_FOR_TEST")) {
		t.Fatalf("bot config get 異常或洩漏 token: %d %s", rec.Code, rec.Body.String())
	}

	// 5. 跨雲互傳任務建立
	rec = doJSON(t, s.handleRcloneTransferCreate, http.MethodPost, "/api/rclone/transfer", map[string]any{
		"source_remote": "cloudA:src",
		"target_remote": "cloudB:dst",
		"filter":        `\.mp4$`,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rclone transfer 失敗: %d %s", rec.Code, rec.Body.String())
	}

	// 6. 外部下載任務建立（yt-dlp / direct_link）
	rec = doJSON(t, s.handleExternalTaskCreate, http.MethodPost, "/api/external/tasks", map[string]any{
		"type":      "direct_link",
		"dest_name": "external_demo",
		"urls":      []map[string]string{{"url": "https://example.com/file.zip", "file_name": "file.zip"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("external task create 失敗: %d %s", rec.Code, rec.Body.String())
	}

	// 7. 新增設定白名單寫入與讀回
	putSettings(t, s, map[string]any{
		"archive.save_metadata":     "true",
		"archive.filename_template": "{date}_{msg_id}_{name}{ext}",
		"archive.conflict_policy":   "overwrite",
		"relay.channel_id":          "-1001234567890",
		"relay.min_size_mb":         100,
		"ytdlp.path":                "/usr/local/bin/yt-dlp",
		"aria2.rpc_url":             "http://127.0.0.1:6800/jsonrpc",
	})
	got := getSettings(t, s)
	if !got.Archive.SaveMetadata || got.Archive.ConflictPolicy != "overwrite" || got.Relay.MinSizeMB != 100 {
		t.Fatalf("新增設定讀回不符: %+v", got)
	}
}
