package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// handleInspectForward 的參數驗證：缺 peer_ref / message_id 或無效 media_types 一律 400
// （不需要 Telegram 憑證，參數檢查在 manager 構建之前）。
func TestInspectForwardParamValidation(t *testing.T) {
	s := newSettingsTestServer(t)

	cases := []struct {
		name string
		body string
	}{
		{"missing both", `{}`},
		{"missing peer_ref", `{"message_id":100}`},
		{"missing message_id", `{"peer_ref":"channel:123"}`},
		{"bad message_id", `{"peer_ref":"channel:123","message_id":0}`},
		{"negative message_id", `{"peer_ref":"channel:123","message_id":-5}`},
		{"invalid media_types", `{"peer_ref":"channel:123","message_id":10,"media_types":["bogus"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/telegram/inspect-forward", bytes.NewBufferString(tc.body))
			rec := httptest.NewRecorder()
			s.handleInspectForward(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("狀態 %d，預期 400：%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// 合法 media_types 通過參數驗證，進入後續憑證檢查（無憑證測試環境回 400 NO_CREDENTIALS）。
func TestInspectForwardValidMediaTypesPassesParamCheck(t *testing.T) {
	s := newSettingsTestServer(t)
	body := `{"peer_ref":"channel:123","message_id":10,"media_types":["photo","video","animation"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/telegram/inspect-forward", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	s.handleInspectForward(rec, req)

	var resp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("回應非 JSON (%d): %s", rec.Code, rec.Body.String())
	}
	if resp.Error.Code != "NO_CREDENTIALS" {
		t.Errorf("error.code = %q，預期 NO_CREDENTIALS（不應觸發 INVALID）", resp.Error.Code)
	}
}
