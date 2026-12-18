package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newRcloneConfigTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newSettingsTestServer(t)
	cfgPath := filepath.Join(t.TempDir(), "rclone.conf")
	s.cfg.Upload.RcloneConfigPath = cfgPath
	s.cfg.Upload.ConfigMode = "user_config"
	return s, cfgPath
}

func TestRcloneConfigCRUDAndSecretRedaction(t *testing.T) {
	s, cfgPath := newRcloneConfigTestServer(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/rclone/config", s.handleRcloneConfigGet)
	mux.HandleFunc("POST /api/rclone/config/remotes", s.handleRcloneRemoteCreate)
	mux.HandleFunc("PUT /api/rclone/config/remotes/{name}", s.handleRcloneRemoteUpdate)
	mux.HandleFunc("DELETE /api/rclone/config/remotes/{name}", s.handleRcloneRemoteDelete)
	mux.HandleFunc("GET /api/rclone/config/raw", s.handleRcloneConfigRawGet)
	mux.HandleFunc("PUT /api/rclone/config/raw", s.handleRcloneConfigRawPut)

	// 1. 初始檔案不存在時應回 editable=true、空列表
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/rclone/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config 應回 200，得 %d: %s", rec.Code, rec.Body.String())
	}
	var snap rcloneConfigSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.Editable || snap.Exists || len(snap.Remotes) != 0 {
		t.Fatalf("初始快照異常: %+v", snap)
	}

	// 2. 新增 Remote（含敏感密鑰），回傳必須脫敏
	createBody := `{"name":"R2","type":"s3","fields":[
		{"key":"provider","value":"Cloudflare"},
		{"key":"access_key_id","value":"AK_123"},
		{"key":"secret_access_key","value":"MY_TOP_SECRET_999"},
		{"key":"endpoint","value":"https://r2.example.com"}
	]}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/rclone/config/remotes", bytes.NewBufferString(createBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST remote 應回 200，得 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "MY_TOP_SECRET_999") {
		t.Fatal("回應不可洩漏明文 secret_access_key")
	}

	// 設定預設上傳目標為 R2，驗證改名時同步更新
	putSettings(t, s, map[string]any{settingDefaultRemote: "R2"})

	// 3. 更新並改名 R2 -> R2Main，保留原 secret_access_key
	updateBody := `{"name":"R2Main","type":"s3","fields":[
		{"key":"provider","value":"Cloudflare"},
		{"key":"access_key_id","value":""},
		{"key":"secret_access_key","value":""},
		{"key":"endpoint","value":"https://r2-new.example.com"}
	],"keep_secrets":["access_key_id","secret_access_key"]}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/rclone/config/remotes/R2", bytes.NewBufferString(updateBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT remote 應回 200，得 %d: %s", rec.Code, rec.Body.String())
	}
	rawDisk, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawDisk), "[R2Main]") || !strings.Contains(string(rawDisk), "secret_access_key = MY_TOP_SECRET_999") {
		t.Fatalf("檔案未正確改名並保留密鑰:\n%s", string(rawDisk))
	}
	if gotDef := s.settingString(httptest.NewRequest(http.MethodGet, "/", nil).Context(), settingDefaultRemote); gotDef != "R2Main" {
		t.Errorf("改名後預設上傳目標應同步更新為 R2Main，得 %q", gotDef)
	}

	// 4. 原始 INI 讀取與非法內容拒絕
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/rclone/config/raw", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "R2Main") {
		t.Fatalf("GET raw 失敗: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/rclone/config/raw", bytes.NewBufferString(`{"content":"[-bad]\ntype=s3\n"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法 INI 應回 400，得 %d: %s", rec.Code, rec.Body.String())
	}

	// 5. 刪除 Remote 並檢查事件審計不含密鑰
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/rclone/config/remotes/R2Main", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE remote 應回 200，得 %d: %s", rec.Code, rec.Body.String())
	}
	var eventCount int
	var payloads string
	if err := s.db.QueryRow("SELECT COUNT(*), COALESCE(GROUP_CONCAT(payload),'') FROM events WHERE type='rclone_config'").
		Scan(&eventCount, &payloads); err != nil {
		t.Fatal(err)
	}
	if eventCount != 3 {
		t.Errorf("應記錄 3 筆 rclone_config 審計事件，得 %d", eventCount)
	}
	if strings.Contains(payloads, "MY_TOP_SECRET_999") {
		t.Fatal("審計事件絕不可包含密鑰明文")
	}
}

func TestRcloneConfigIsolatedModeIsReadOnly(t *testing.T) {
	s, _ := newRcloneConfigTestServer(t)
	s.cfg.Upload.ConfigMode = "isolated"

	rec := httptest.NewRecorder()
	s.handleRcloneConfigGet(rec, httptest.NewRequest(http.MethodGet, "/api/rclone/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 應回 200，得 %d", rec.Code)
	}
	var snap rcloneConfigSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Editable {
		t.Error("isolated 模式不可編輯實體配置檔")
	}

	rec = httptest.NewRecorder()
	s.handleRcloneRemoteCreate(rec, httptest.NewRequest(http.MethodPost, "/api/rclone/config/remotes",
		bytes.NewBufferString(`{"name":"R2","type":"s3"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("isolated 模式寫入應回 400，得 %d", rec.Code)
	}
}
