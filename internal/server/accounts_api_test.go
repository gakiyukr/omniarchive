package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/omniarchive/internal/service"
)

// newAccountsTestServer 在輕量 Server 基礎上接入賬號服務（臨時 sessions 目錄）。
func newAccountsTestServer(t *testing.T) (*Server, *service.AccountService) {
	t.Helper()
	s := newSettingsTestServer(t)
	dir := t.TempDir()
	accSvc := service.NewAccountService(s.db, [32]byte{}, filepath.Join(dir, "sessions"),
		s.credStore, s.cfg.Telegram, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.accounts = accSvc
	return s, accSvc
}

func TestAccountsListAPI(t *testing.T) {
	s, accSvc := newAccountsTestServer(t)

	// 空列表：items 不為 null（前端 map 安全）
	req := httptest.NewRequest(http.MethodGet, "/api/telegram/accounts", nil)
	rec := httptest.NewRecorder()
	s.handleAccountsList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d：%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Accounts []service.Account `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Accounts == nil || len(out.Accounts) != 0 {
		t.Errorf("空列表應為 []，得 %s", rec.Body.String())
	}

	// 建卡後列表含卡片，且不暴露 session 路徑
	if _, err := accSvc.Create(t.Context(), service.CreateAccountParams{
		Data: makeSessionDataForAPI(555), Phone: "+886900", Name: "卡片甲",
	}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.handleAccountsList(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Accounts) != 1 || out.Accounts[0].Label != "卡片甲" {
		t.Fatalf("應含 1 張卡片，得 %s", rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(".enc")) ||
		bytes.Contains(rec.Body.Bytes(), []byte("session_path")) {
		t.Errorf("列表不得暴露 session 路徑：%s", rec.Body.String())
	}
}

func TestAccountToggleAndRemoveAPI(t *testing.T) {
	s, accSvc := newAccountsTestServer(t)
	acc, err := accSvc.Create(t.Context(), service.CreateAccountParams{
		Data: makeSessionDataForAPI(777),
	})
	if err != nil {
		t.Fatal(err)
	}

	// toggle 停用
	body := `{"enabled":false}`
	req := httptest.NewRequest(http.MethodPost, "/api/telegram/accounts/1/toggle", bytes.NewBufferString(body))
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	s.handleAccountToggle(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle 狀態 %d：%s", rec.Code, rec.Body.String())
	}
	got, _ := accSvc.Get(t.Context(), acc.ID)
	if got.Enabled {
		t.Error("停用後 enabled 應為 false")
	}

	// 缺 enabled 欄位 → 400
	req = httptest.NewRequest(http.MethodPost, "/api/telegram/accounts/1/toggle", bytes.NewBufferString(`{}`))
	req.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	s.handleAccountToggle(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("缺 enabled 應 400，得 %d", rec.Code)
	}

	// DELETE 移除
	req = httptest.NewRequest(http.MethodDelete, "/api/telegram/accounts/1", nil)
	req.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	s.handleAccountRemove(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove 狀態 %d：%s", rec.Code, rec.Body.String())
	}
	if _, err := accSvc.Get(t.Context(), acc.ID); err != service.ErrAccountNotFound {
		t.Errorf("移除後應 NotFound，得 %v", err)
	}

	// 重複移除 → 404
	req = httptest.NewRequest(http.MethodDelete, "/api/telegram/accounts/1", nil)
	req.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	s.handleAccountRemove(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("重複移除應 404，得 %d", rec.Code)
	}
}

func TestAccountCredentialsAPI(t *testing.T) {
	s, accSvc := newAccountsTestServer(t)
	acc, err := accSvc.Create(t.Context(), service.CreateAccountParams{
		Data: makeSessionDataForAPI(888),
	})
	if err != nil {
		t.Fatal(err)
	}

	body := `{"api_id":4242,"api_hash":"acc-hash"}`
	req := httptest.NewRequest(http.MethodPut, "/api/telegram/accounts/1/credentials", bytes.NewBufferString(body))
	req.SetPathValue("id", "1")
	rec := httptest.NewRecorder()
	s.handleAccountCredentials(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("credentials 狀態 %d：%s", rec.Code, rec.Body.String())
	}
	got, _ := accSvc.Get(t.Context(), acc.ID)
	if !got.HasOwnCredentials {
		t.Error("設置後應標記 has_own_credentials")
	}

	// 清除（空 hash）
	req = httptest.NewRequest(http.MethodPut, "/api/telegram/accounts/1/credentials", bytes.NewBufferString(`{"api_id":0,"api_hash":""}`))
	req.SetPathValue("id", "1")
	rec = httptest.NewRecorder()
	s.handleAccountCredentials(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("清除狀態 %d：%s", rec.Code, rec.Body.String())
	}
	got, _ = accSvc.Get(t.Context(), acc.ID)
	if got.HasOwnCredentials {
		t.Error("清除後應回退共用全局憑證")
	}
}

// makeSessionDataForAPI 構造 API 測試用的合法 session。
func makeSessionDataForAPI(userID int64) session.Data {
	return session.Data{
		DC:        2,
		AuthKey:   make([]byte, 256),
		AuthKeyID: make([]byte, 8),
		UserID:    userID,
	}
}
