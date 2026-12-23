package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gakiyukr/omniarchive/internal/errcode"
)

// writeJSON 序列化回應（統一 Content-Type）。
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeError 統一錯誤格式（保留既有 code 欄位向後相容，並附加標準 TGA 錯誤碼與自動化元資料）：
// {"error":{"code":"...","error_code":"TGA-XXX-NNNN","category":"...","retryable":false,"resume_action":"...","title":"...","message":"..."}}。
func writeError(w http.ResponseWriter, status int, code, message string) {
	resolved := errcode.FromAPI(code, message, status)
	meta := errcode.MetaOf(resolved)
	legacyCode := strings.TrimSpace(code)
	if legacyCode == "" {
		legacyCode = string(meta.Code)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"error": map[string]any{
			"code":          legacyCode,
			"error_code":    string(meta.Code),
			"category":      string(meta.Category),
			"retryable":     meta.Retryable,
			"resume_action": string(meta.ResumeAction),
			"title":         meta.Title,
			"message":       message,
		},
	})
}

// readJSON 解析請求主體（大小上限 1MB，防濫用）。
func readJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
}

// writePage 統一分頁包裝：{"items":[...],"total":n,"page":p,"page_size":s}。
func writePage(w http.ResponseWriter, items any, total, page, pageSize int) {
	writeJSON(w, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

// countRows 回傳符合查詢的總筆數；失敗回 0（呼叫方仍可正常回傳分頁內容）。
// 分頁端點的 total 必須是全套資料的筆數，不能用 len(page)+offset 估算——
// 那樣只有在「最後一頁」才正確，其它頁會低估 total。
func (s *Server) countRows(r *http.Request, query string, args ...any) int {
	var n int
	_ = s.db.QueryRowContext(r.Context(), query, args...).Scan(&n)
	return n
}

// paginate 解析 page/page_size 查詢參數（上限 200）。
func paginate(r *http.Request) (page, pageSize, offset int) {
	page = queryInt(r, "page", 1)
	pageSize = queryInt(r, "page_size", 50)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	offset = (page - 1) * pageSize
	return page, pageSize, offset
}

// queryInt 解析整數查詢參數（缺失/非法回傳預設值）。
func queryInt(r *http.Request, key string, def int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n < 0 {
		return def
	}
	return n
}

// queryInt64 解析 int64 查詢參數（缺失回傳 0）。
func queryInt64(r *http.Request, key string) int64 {
	var n int64
	if _, err := fmt.Sscanf(r.URL.Query().Get(key), "%d", &n); err != nil {
		return 0
	}
	return n
}

// taskPathID 解析路徑中的任務 ID；非法回傳錯誤。
func taskPathID(r *http.Request) (int64, error) {
	var id int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &id); err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid id")
	}
	return id, nil
}

// ptrCookie 回傳 Cookie 指標（http.SetCookie 簽名）。
func ptrCookie(c http.Cookie) *http.Cookie {
	return &c
}
