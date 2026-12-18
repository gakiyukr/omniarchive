package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// telegraphStub 啟動假的 telegra.ph API，回傳固定頁面（含 3 張圖片）。
func telegraphStub(t *testing.T, content string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/getPage/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"path":"demo-01-01","url":"https://telegra.ph/demo-01-01",
			"title":"Demo / Page","content":` + content + `}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, h http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestTelegraphResolve(t *testing.T) {
	content := `[{"tag":"figure","children":[{"tag":"img","attrs":{"src":"/file/1.jpg"}}]},
		{"tag":"figure","children":[{"tag":"img","attrs":{"src":"/file/2.png"}},
		{"tag":"figcaption","children":[]}]},
		{"tag":"img","attrs":{"src":"/file/3.gif"}}]`
	srv := telegraphStub(t, content)

	s := newSettingsTestServer(t)
	s.telegraphAPIBase = srv.URL + "/getPage/"

	rec := postJSON(t, s.handleTelegraphResolve, "/api/telegraph/resolve", `{"url":"https://telegra.ph/demo-01-01"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d：%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Title           string `json:"title"`
		ImageCount      int    `json:"image_count"`
		SuggestedFolder string `json:"suggested_folder"`
		Images          []struct {
			URL      string `json:"url"`
			FileName string `json:"file_name"`
		} `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ImageCount != 3 || len(resp.Images) != 3 {
		t.Fatalf("應解析出 3 張圖片，得 %d / %d", resp.ImageCount, len(resp.Images))
	}
	if resp.Images[0].URL != "https://telegra.ph/file/1.jpg" {
		t.Errorf("圖片 URL 未正規化：%q", resp.Images[0].URL)
	}
	if resp.SuggestedFolder != "Demo_Page" {
		t.Errorf("建議資料夾名 = %q，want Demo_Page", resp.SuggestedFolder)
	}

	// 非 telegra.ph 連結 → 400
	bad := postJSON(t, s.handleTelegraphResolve, "/api/telegraph/resolve", `{"url":"https://t.me/x/1"}`)
	if bad.Code != http.StatusBadRequest {
		t.Errorf("非 telegra.ph 連結應回 400，得 %d", bad.Code)
	}
}

func TestTelegraphCreateTask(t *testing.T) {
	srv := telegraphStub(t, `[{"tag":"img","attrs":{"src":"/file/1.jpg"}},
		{"tag":"img","attrs":{"src":"/file/2.jpg"}}]`)

	s := newSettingsTestServer(t)
	s.telegraphAPIBase = srv.URL + "/getPage/"

	rec := postJSON(t, s.handleTelegraphCreate, "/api/telegraph/tasks",
		`{"url":"https://telegra.ph/demo-01-01","config":{}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("狀態 %d：%s", rec.Code, rec.Body.String())
	}

	var cfg, taskType, peerType string
	var total int
	if err := s.db.QueryRow(`SELECT config, type, COALESCE(peer_type,''), total_items
		FROM tasks ORDER BY id DESC LIMIT 1`).Scan(&cfg, &taskType, &peerType, &total); err != nil {
		t.Fatal(err)
	}
	if taskType != "telegraph" || peerType != "telegraph" {
		t.Errorf("任務類型/peer 應為 telegraph，得 %s/%s", taskType, peerType)
	}
	if total != 2 {
		t.Errorf("total_items = %d，want 2", total)
	}
	// 未填資料夾名時回退頁面標題，避免產物落到 <downloads>/<task_id>/
	if !strings.Contains(cfg, `"dest_name":"Demo_Page"`) {
		t.Errorf("config 應帶建議資料夾名，得 %s", cfg)
	}

	// 相同頁面 + 相同資料夾 → 409
	dup := postJSON(t, s.handleTelegraphCreate, "/api/telegraph/tasks",
		`{"url":"https://telegra.ph/demo-01-01","config":{}}`)
	if dup.Code != http.StatusConflict {
		t.Errorf("重複任務應回 409，得 %d：%s", dup.Code, dup.Body.String())
	}
}

func TestTelegraphCreateNoImages(t *testing.T) {
	srv := telegraphStub(t, `[{"tag":"p","children":[]}]`)
	s := newSettingsTestServer(t)
	s.telegraphAPIBase = srv.URL + "/getPage/"

	rec := postJSON(t, s.handleTelegraphCreate, "/api/telegraph/tasks",
		`{"url":"https://telegra.ph/demo-01-01","config":{}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "NO_IMAGES") {
		t.Fatalf("無圖片頁面應回 400 NO_IMAGES，得 %d：%s", rec.Code, rec.Body.String())
	}
}
