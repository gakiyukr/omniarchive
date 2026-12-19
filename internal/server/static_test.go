package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// 乾淨 clone 尚未構建前端時，二進位仍可編譯；訪問 Web 應得到明確提示，
// 而不是檔案伺服器的 404（使用者會以為服務壞了）。
func TestStaticHandlerMissingFrontend(t *testing.T) {
	h := staticHandler(fstest.MapFS{".gitkeep": &fstest.MapFile{Data: []byte("")}})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("未構建前端應回 503，得 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "前端尚未構建") {
		t.Errorf("應回傳構建提示，得 %s", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type 應為 text/html，得 %q", ct)
	}
}

func TestStaticHandlerServesBuiltFrontend(t *testing.T) {
	h := staticHandler(fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>built</html>")},
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("已構建前端應回 200，得 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "built") {
		t.Errorf("應回傳 index.html，得 %s", rec.Body.String())
	}
}

func TestStaticHandlerRejectsUnknownAPI(t *testing.T) {
	h := staticHandler(fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html>built</html>")},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/nope", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("未知 API 應回 404，得 %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Error("未知 API 應回 JSON 錯誤，不應落入 SPA fallback")
	}
}

func TestStaticHandlerSPAFallbackRoutes(t *testing.T) {
	h := staticHandler(fstest.MapFS{
		"index.html":       &fstest.MapFile{Data: []byte("<html>spa-shell</html>")},
		"assets/index.js":  &fstest.MapFile{Data: []byte("console.log('ok')")},
	})

	routes := []string{
		"/telegram",
		"/monitors",
		"/tasks",
		"/tasks/",
		"/archives",
		"/uploads",
		"/automation",
		"/automation/parsers",
		"/local-files",
		"/nodes",
		"/settings",
		"/settings/core",
		"/system",
		"/logs",
	}
	for _, route := range routes {
		req := httptest.NewRequest(http.MethodGet, route, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("前端路由 %q 應回 200，得 %d", route, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "spa-shell") {
			t.Errorf("前端路由 %q 應回 index.html，得 %q", route, rec.Body.String())
		}
	}

	// 存在的靜態檔案應直接服務
	req := httptest.NewRequest(http.MethodGet, "/assets/index.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console.log") {
		t.Errorf("存在的靜態檔應正常回傳，得 %d %q", rec.Code, rec.Body.String())
	}

	// 缺失的靜態檔案（帶副檔名）必須回 404，不可誤回 index.html
	req = httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("缺失靜態資源應回 404，得 %d", rec.Code)
	}
}
