package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegraph"
)

// ── Telegraph 圖片下載（telegra.ph）──
//
// 與 t.me 連結下載不同：Telegraph 頁面是公開 HTML/JSON，不需要 Telegram 帳號，
// 因此後端直接呼叫 api.telegra.ph 解析頁面、收集圖片 URL，再建立 type=telegraph
// 的任務由 Worker 以 HTTP 下載（同一套狀態機、上傳階段與本地檔案管理）。

// telegraphPreviewLimit 限制解析回應中的圖片預覽筆數（頁面可能有上百張）。
const telegraphPreviewLimit = 60

// telegraphClient 建立 Telegraph 客戶端（測試可覆蓋 API 前綴；依本次代理模式與指定代理決定是否走外部下載代理）。
func (s *Server) telegraphClient(ctx context.Context, proxyMode, proxyID string) (*telegraph.Client, error) {
	c := telegraph.NewClient()
	if s.telegraphAPIBase != "" {
		c.APIBase = s.telegraphAPIBase
		return c, nil
	}
	proxyURL, err := s.resolveProxyForMode(ctx, proxyMode, proxyID)
	if err != nil {
		return nil, err
	}
	if proxyURL != "" {
		if hc, err := external.NewSafeHTTPClientWithProxy(30*time.Second, false, proxyURL, false, true); err == nil {
			c.HTTP = hc
		}
	}
	return c, nil
}

// handleTelegraphResolve 解析頁面但不建立任務：回傳標題、圖片數量與建議資料夾名。
func (s *Server) handleTelegraphResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL       string `json:"url"`
		ProxyMode string `json:"proxy_mode"`
		ProxyID   string `json:"proxy_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if !tasks.ValidProxyMode(req.ProxyMode) {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的代理模式（支援 direct / resolve_only / all）")
		return
	}

	pagePath, err := telegraph.ParsePath(req.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	tc, err := s.telegraphClient(r.Context(), req.ProxyMode, req.ProxyID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	page, err := tc.GetPage(r.Context(), pagePath)
	if err != nil {
		writeError(w, http.StatusBadGateway, "FETCH_FAILED", err.Error())
		return
	}

	images := page.Images
	if len(images) > telegraphPreviewLimit {
		images = images[:telegraphPreviewLimit]
	}
	writeJSON(w, map[string]any{
		"path":             page.Path,
		"url":              page.URL,
		"title":            page.Title,
		"author":           page.Author,
		"image_count":      len(page.Images),
		"images":           images,
		"suggested_folder": telegraph.SuggestFolder(page),
	})
}

// handleTelegraphCreate 建立 Telegraph 圖片下載任務。
// 圖片清單以伺服器端重新解析的結果為準（不信任客戶端提交的清單）。
func (s *Server) handleTelegraphCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL    string `json:"url"`
		Config struct {
			DestName     string `json:"dest_name"`
			TargetRemote string `json:"target_remote"`
			AutoUpload   *bool  `json:"auto_upload"`
			KeepLocal    *bool  `json:"keep_local"`
			ProxyMode    string   `json:"proxy_mode"`
			ProxyID      string   `json:"proxy_id"`
			NodePolicy   string   `json:"node_policy"`
			TargetNodeID string   `json:"target_node_id"`
			TargetTags   []string `json:"target_tags"`
		} `json:"config"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if !tasks.ValidProxyMode(req.Config.ProxyMode) {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的代理模式（支援 direct / resolve_only / all）")
		return
	}
	nodePolicy, targetNodeID, targetTags, err := s.validateNodeRouting(
		r.Context(), req.Config.NodePolicy, req.Config.TargetNodeID, req.Config.TargetTags)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	pagePath, err := telegraph.ParsePath(req.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	tc, err := s.telegraphClient(r.Context(), req.Config.ProxyMode, req.Config.ProxyID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	page, err := tc.GetPage(r.Context(), pagePath)
	if err != nil {
		writeError(w, http.StatusBadGateway, "FETCH_FAILED", err.Error())
		return
	}
	if len(page.Images) == 0 {
		writeError(w, http.StatusBadRequest, "NO_IMAGES", "這個頁面沒有圖片可下載")
		return
	}

	// 資料夾名：使用者填寫優先，留空則用頁面標題（保證非空，避免本機產物
	// 落到 <downloads>/<task_id>/、上傳時平鋪到雲端根目錄）。
	destName := strings.TrimSpace(req.Config.DestName)
	if destName == "" {
		destName = telegraph.SuggestFolder(page)
	}

	targetRemote, autoUpload := s.taskTarget(r.Context(), req.Config.TargetRemote, req.Config.AutoUpload)
	keepLocal := true
	if req.Config.KeepLocal != nil {
		keepLocal = *req.Config.KeepLocal
	}

	images := make([]tasks.TelegraphImage, 0, len(page.Images))
	for _, img := range page.Images {
		images = append(images, tasks.TelegraphImage{URL: img.URL, FileName: img.FileName})
	}

	task, err := s.taskService().CreateTelegraph(r.Context(), tasks.CreateTelegraphParams{
		PagePath: page.Path,
		PageURL:  page.URL,
		Title:    page.Title,
		Images:   images,
		Config: tasks.Config{
			TargetRemote: targetRemote,
			AutoUpload:   autoUpload,
			KeepLocal:    keepLocal,
			DestName:     destName,
			ProxyMode:    strings.TrimSpace(req.Config.ProxyMode),
			ProxyID:      strings.TrimSpace(req.Config.ProxyID),
			NodePolicy:   nodePolicy,
			TargetNodeID: targetNodeID,
			TargetTags:   targetTags,
		},
	})
	if errors.Is(err, tasks.ErrDuplicate) {
		writeError(w, http.StatusConflict, "DUPLICATE",
			"相同頁面與資料夾的任務已存在（換個資料夾名或先刪除舊任務）")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	task.Config.ManualPasswordsEnc = ""
	writeJSON(w, task)
}
