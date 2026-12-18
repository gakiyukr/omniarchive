package server

import (
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/gakiyukr/tg-archive/web"
)

// frontendMissingPage 為前端尚未構建時的提示頁（dist 僅有 .gitkeep）。
const frontendMissingPage = `<!doctype html>
<html lang="zh-Hant"><head><meta charset="utf-8"><title>tg-archive</title></head>
<body style="font-family:system-ui,sans-serif;max-width:40rem;margin:4rem auto;line-height:1.7">
<h1>前端尚未構建</h1>
<p>此二進位未包含 Web UI。請於專案根目錄執行 <code>make web</code>
（或 <code>cd web &amp;&amp; npm ci &amp;&amp; npm run build</code>），
再重新編譯 Go 二進位。</p>
<p>HTTP API 仍可使用，例如 <code>GET /api/health</code>。</p>
</body></html>`

// handleStatic 服務嵌入的前端靜態資源（SPA fallback 到 index.html）。
// 前端未構建（web/dist 僅有佔位檔）時回傳提示頁，而非檔案伺服器的 404。
func (s *Server) handleStatic() http.Handler {
	sub, err := fs.Sub(web.DistFS, "dist")
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "靜態資源掛載失敗")
		})
	}
	return staticHandler(sub)
}

// staticHandler 接受已去除 dist 前綴的檔案系統，便於以 fstest.MapFS 測試
// 「前端未構建」與正常服務兩種路徑。
func staticHandler(sub fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// API 路徑不走靜態服務
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "端點不存在")
			return
		}

		if _, err := fs.Stat(sub, "index.html"); err != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, frontendMissingPage)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		if _, err := fs.Stat(sub, path); err != nil {
			// SPA fallback：非檔案請求一律回 index.html（前端路由）
			if !strings.Contains(path, ".") {
				r.URL.Path = "/"
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}
