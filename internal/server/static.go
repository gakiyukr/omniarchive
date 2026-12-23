package server

import (
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/gakiyukr/omniarchive/web"
)

// frontendMissingPage 為前端尚未構建時的提示頁（dist 僅有 .gitkeep）。
const frontendMissingPage = `<!doctype html>
<html lang="zh-Hant"><head><meta charset="utf-8"><title>omniarchive</title></head>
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
		// API 路徑不走靜態服務（含無尾斜線的 /api）
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "端點不存在")
			return
		}

		if _, err := fs.Stat(sub, "index.html"); err != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, frontendMissingPage)
			return
		}

		cleanPath := strings.Trim(r.URL.Path, "/")
		if cleanPath == "" {
			cleanPath = "index.html"
		}
		st, err := fs.Stat(sub, cleanPath)
		if err != nil || (cleanPath != "index.html" && st.IsDir()) {
			// SPA fallback：非帶副檔名的前端目錄路由（如 /tasks、/automation/parsers）
			// 一律改寫為根路徑回傳 index.html；帶副檔名的缺失靜態資源維持 404。
			lastSeg := cleanPath
			if idx := strings.LastIndex(cleanPath, "/"); idx >= 0 {
				lastSeg = cleanPath[idx+1:]
			}
			if !strings.Contains(lastSeg, ".") {
				r2 := r.Clone(r.Context())
				r2.URL.Path = "/"
				w.Header().Set("Cache-Control", "no-cache")
				fileServer.ServeHTTP(w, r2)
				return
			}
		}
		if cleanPath == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
}
