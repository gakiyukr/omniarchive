package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/notify"
	"github.com/gakiyukr/omniarchive/internal/plugins"
	"github.com/gakiyukr/omniarchive/internal/rules"
	"github.com/gakiyukr/omniarchive/internal/selfupdate"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/upload"
	"github.com/gakiyukr/omniarchive/internal/version"
)

// ── 1. 自動分類規則引擎（/api/rules）──

func (s *Server) handleRulesList(w http.ResponseWriter, r *http.Request) {
	list, err := s.rules.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"items": list})
}

func (s *Server) handleRulesCreate(w http.ResponseWriter, r *http.Request) {
	var req rules.Rule
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	created, err := s.rules.Create(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, created)
}

func (s *Server) handleRulesUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效規則 ID")
		return
	}
	var req rules.Rule
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	updated, err := s.rules.Update(r.Context(), id, req)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "規則不存在")
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, updated)
}

func (s *Server) handleRulesDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效規則 ID")
		return
	}
	if err := s.rules.Delete(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "規則不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleRulesImportPresets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetRemote string `json:"target_remote"`
		BasePath     string `json:"base_path"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	created, err := s.rules.ImportPresets(r.Context(), req.TargetRemote, req.BasePath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"items": created})
}

// ── 2. Rclone 遠端目錄瀏覽器 & 跨 Remote 互傳 ──

func (s *Server) handleRcloneBrowse(w http.ResponseWriter, r *http.Request) {
	remote := strings.TrimSpace(r.URL.Query().Get("remote"))
	dirPath := strings.TrimSpace(r.URL.Query().Get("path"))
	dirsOnly := r.URL.Query().Get("dirs_only") != "false"
	if err := upload.ValidateRemoteName(remote); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if strings.ContainsAny(dirPath, "\r\n\x00") {
		writeError(w, http.StatusBadRequest, "INVALID", "遠端路徑不可包含控制字元")
		return
	}
	for _, seg := range strings.Split(strings.ReplaceAll(dirPath, "\\", "/"), "/") {
		if seg == ".." {
			writeError(w, http.StatusBadRequest, "INVALID", "遠端路徑不可包含 '..'")
			return
		}
	}
	client, _, err := s.rcloneClientForCurrentMode(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	browseCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	entries, err := client.ListDir(browseCtx, remote, dirPath, dirsOnly)
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"remote":  remote,
		"path":    dirPath,
		"entries": entries,
	})
}

func (s *Server) handleRcloneTransferCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceRemote string `json:"source_remote"`
		TargetRemote string `json:"target_remote"`
		Filter       string `json:"filter"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	t, err := s.taskService().CreateTransfer(r.Context(), req.SourceRemote, req.TargetRemote, req.Filter)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, t)
}

// ── 3. 外部下載源（yt-dlp / HTTP 直鏈 / Aria2 / MediaFire）──

func (s *Server) handleMediaFireResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL       string   `json:"url"`
		URLs      []string `json:"urls"`
		ProxyMode string   `json:"proxy_mode"`
		ProxyID   string   `json:"proxy_id"`
		Engine    string   `json:"engine"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if !tasks.ValidProxyMode(req.ProxyMode) {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的代理模式（支援 direct / resolve_only / all）")
		return
	}
	engineOverride := strings.TrimSpace(req.Engine)
	if engineOverride != "" && external.NormalizeMediaFireEngine(engineOverride) == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的 MediaFire 下載引擎（支援 chrome / auto / http）")
		return
	}
	var rawList []string
	if strings.TrimSpace(req.URL) != "" {
		for _, ln := range strings.Split(strings.ReplaceAll(req.URL, "\r\n", "\n"), "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				rawList = append(rawList, t)
			}
		}
	}
	for _, u := range req.URLs {
		if t := strings.TrimSpace(u); t != "" {
			rawList = append(rawList, t)
		}
	}
	if len(rawList) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "請輸入至少一個 MediaFire 連結")
		return
	}
	extProxy, err := s.resolveProxyForMode(r.Context(), req.ProxyMode, req.ProxyID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	mfSettings := s.mediaFireSettings(r.Context())
	if eng := external.NormalizeMediaFireEngine(engineOverride); eng != "" {
		mfSettings.Engine = eng
	}
	mfOpt, closeBrowser := s.mediaFireResolveOptionsWithSettings(mfSettings, extProxy)
	defer closeBrowser()
	// 以瀏覽器解析時需容納 Chrome 啟動與頁面就緒，請求逾時跟著放寬
	rctx, cancel := context.WithTimeout(r.Context(), mfSettings.ResolveTimeout(30*time.Second))
	defer cancel()
	res, err := external.ResolveMediaFireMany(rctx, rawList, mfOpt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "MEDIAFIRE_RESOLVE_FAILED", err.Error())
		return
	}
	writeJSON(w, res)
}

// mediaFireResolveOptions 組裝預覽與建任務共用的 MediaFire 解析選項；引擎啟用瀏覽器時
// 一併建立工作階段，並回傳必須於請求結束時呼叫的清理函式。
func (s *Server) mediaFireResolveOptions(r *http.Request, proxyURL string) (external.MediaFireOptions, func()) {
	return s.mediaFireResolveOptionsWithSettings(s.mediaFireSettings(r.Context()), proxyURL)
}

func (s *Server) mediaFireResolveOptionsWithSettings(settings external.MediaFireBrowserSettings, proxyURL string) (external.MediaFireOptions, func()) {
	opt := external.MediaFireOptions{
		ProxyURL: proxyURL,
		Engine:   settings.Engine,
	}
	browser := settings.NewBrowser(proxyURL, s.cfg.Paths.Temp)
	if browser == nil {
		return opt, func() {}
	}
	// 只在非 nil 時指定，避免把 nil 指標包成「非 nil 的介面」
	opt.Browser = browser
	return opt, func() { _ = browser.Close() }
}

func (s *Server) handleExternalTaskCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type             string               `json:"type"` // ytdlp | direct_link | aria2 | mediafire
		Title            string               `json:"title"`
		URLs             []tasks.ExternalItem `json:"urls"`
		DestName         string               `json:"dest_name"`
		TargetRemote     string               `json:"target_remote"`
		AutoUpload                *bool                `json:"auto_upload"`
		KeepLocal                 *bool                `json:"keep_local"`
		Extract                   bool                 `json:"extract"`
		DeleteArchiveAfterExtract *bool                `json:"delete_archive_after_extract"`
		PasswordMode              string               `json:"password_mode"`
		PasswordIDs         []int64              `json:"password_ids"`
		ManualPasswords     []string             `json:"manual_passwords"`
		SaveToVault         bool                 `json:"save_to_vault"`
		SaveLabel           string               `json:"save_label"`
		SaveMetadata        bool                 `json:"save_metadata"`
		ConflictPolicy   string               `json:"conflict_policy"`
		FilenameTemplate string               `json:"filename_template"`
		ProxyMode           string               `json:"proxy_mode"`
		ProxyID             string               `json:"proxy_id"`
		MediaFireEngine     string               `json:"mediafire_engine"`
		MediaFireChromeMode string               `json:"mediafire_chrome_mode"`
		YtdlpFormat         string               `json:"ytdlp_format"`
		ExtractAudio     bool                 `json:"extract_audio"`
		AudioFormat      string               `json:"audio_format"`
		YtdlpArgs        []string             `json:"ytdlp_args"`
		Headers          map[string]string    `json:"headers"`
		NodePolicy       string               `json:"node_policy"`
		TargetNodeID     string               `json:"target_node_id"`
		TargetTags       []string             `json:"target_tags"`
		// SplitTasks 為 true 且傳入多筆連結時，自動拆分為多個獨立任務以便分散至多台子節點並行執行。
		SplitTasks bool `json:"split_tasks"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if !tasks.ValidProxyMode(req.ProxyMode) {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的代理模式（支援 direct / resolve_only / all）")
		return
	}
	nodePolicy, targetNodeID, targetTags, err := s.validateNodeRouting(
		r.Context(), req.NodePolicy, req.TargetNodeID, req.TargetTags)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	extProxy, err := s.resolveProxyForMode(r.Context(), req.ProxyMode, req.ProxyID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if req.Type == string(tasks.TypeYtdlp) {
		if err := external.ValidateYtdlpArgs(req.YtdlpArgs); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", err.Error())
			return
		}
	}
	mfEngine := strings.TrimSpace(req.MediaFireEngine)
	if mfEngine != "" && external.NormalizeMediaFireEngine(mfEngine) == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的 MediaFire 下載引擎（支援 chrome / auto / http）")
		return
	}
	mfChromeMode := strings.ToLower(strings.TrimSpace(req.MediaFireChromeMode))
	if mfChromeMode != "" && mfChromeMode != external.MediaFireChromeModeBrowser && mfChromeMode != external.MediaFireChromeModeHybrid {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的 Chrome 下載方式（支援 browser / hybrid）")
		return
	}
	// MediaFire 任務：若使用者直接送入資料夾或未展開連結，自動展開為具體單檔項目清單
	if req.Type == string(tasks.TypeMediaFire) {
		mfSettings := s.mediaFireSettings(r.Context())
		if eng := external.NormalizeMediaFireEngine(mfEngine); eng != "" {
			mfSettings.Engine = eng
		}
		mfOpt, closeBrowser := s.mediaFireResolveOptionsWithSettings(mfSettings, extProxy)
		defer closeBrowser()
		expanded := make([]tasks.ExternalItem, 0, len(req.URLs))
		for _, it := range req.URLs {
			u := strings.TrimSpace(it.URL)
			if u == "" {
				continue
			}
			kind, keys, ok := external.ParseMediaFireURL(u)
			if !ok {
				writeError(w, http.StatusBadRequest, "INVALID", "無效的 MediaFire 連結："+u)
				return
			}
			if kind == "folder" || kind == "auto" || len(keys) > 1 {
				rctx, cancel := context.WithTimeout(r.Context(), mfSettings.ResolveTimeout(30*time.Second))
				res, err := external.ResolveMediaFire(rctx, u, mfOpt)
				cancel()
				if err != nil {
					writeError(w, http.StatusBadRequest, "MEDIAFIRE_RESOLVE_FAILED", err.Error())
					return
				}
				for _, mf := range res.Items {
					expanded = append(expanded, tasks.ExternalItem{URL: mf.PageURL, FileName: mf.FileName})
				}
				continue
			}
			expanded = append(expanded, tasks.ExternalItem{URL: u, FileName: it.FileName})
		}
		req.URLs = expanded
	}
	if !rules.ValidConflictPolicy(req.ConflictPolicy) {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的衝突策略（支援 rename / overwrite / skip）")
		return
	}
	targetRemote, autoUpload := s.resolveUploadTarget(r.Context(), req.TargetRemote, req.AutoUpload)
	if autoUpload && targetRemote != "" {
		if _, _, err := upload.SplitRemotePath(targetRemote); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", "無效的上傳遠端目標："+err.Error())
			return
		}
	}
	keepLocal := true
	if req.KeepLocal != nil {
		keepLocal = *req.KeepLocal
	}
	// 外部下載啟用解壓與自動上傳且不保留本機檔案時，預設於上傳完成後一併清理原壓縮包（含全部分卷續卷），
	// 避免數 GB 壓縮包永久殘留佔用磁碟；呼叫端亦可透過 delete_archive_after_extract 顯式覆寫。
	deleteArchiveAfterExtract := req.Extract && autoUpload && !keepLocal
	if req.DeleteArchiveAfterExtract != nil {
		deleteArchiveAfterExtract = *req.DeleteArchiveAfterExtract
	}
	// 先過濾並預檢 URLs 與基本欄位，全部合法後再呼叫 prepareTaskPasswords（避免無效請求提前寫入密碼庫）
	cleanedURLs := make([]tasks.ExternalItem, 0, len(req.URLs))
	for _, it := range req.URLs {
		u := strings.TrimSpace(it.URL)
		if u == "" {
			continue
		}
		cleanedURLs = append(cleanedURLs, tasks.ExternalItem{URL: u, FileName: strings.TrimSpace(it.FileName)})
	}
	if len(cleanedURLs) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "請提供至少一個有效的下載連結")
		return
	}
	if strings.TrimSpace(req.DestName) == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "請填寫保存資料夾名（dest_name）")
		return
	}
	req.URLs = cleanedURLs

	pwCfg, err := s.prepareTaskPasswords(r.Context(), req.PasswordMode, req.PasswordIDs, req.ManualPasswords, req.SaveToVault, req.SaveLabel, req.DestName)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	baseCfg := tasks.Config{
		DestName:            req.DestName,
		TargetRemote:        targetRemote,
		AutoUpload:                autoUpload,
		KeepLocal:                 keepLocal,
		Extract:                   req.Extract,
		DeleteArchiveAfterExtract: deleteArchiveAfterExtract,
		PasswordMode:              pwCfg.mode,
		PasswordIDs:         pwCfg.ids,
		ManualPasswordsEnc:  pwCfg.manualEnc,
		ManualPasswordCount: pwCfg.manualCount,
		SaveMetadata:        req.SaveMetadata,
		ConflictPolicy:      req.ConflictPolicy,
		FilenameTemplate:    req.FilenameTemplate,
		ProxyMode:           strings.TrimSpace(req.ProxyMode),
		ProxyID:             strings.TrimSpace(req.ProxyID),
		MediaFireEngine:     external.NormalizeMediaFireEngine(mfEngine),
		MediaFireChromeMode: mfChromeMode,
		YtdlpFormat:         req.YtdlpFormat,
		ExtractAudio:        req.ExtractAudio,
		AudioFormat:         req.AudioFormat,
		YtdlpArgs:           req.YtdlpArgs,
		Headers:             req.Headers,
		NodePolicy:          nodePolicy,
		TargetNodeID:        targetNodeID,
		TargetTags:          targetTags,
	}

	// 大批量拆單模式：多筆連結自動拆成多個獨立任務，讓多台子節點依併發槽位並行領取；
	// 屬於同一分卷壓縮包組（如 .part1.rar/.part2.rar 或 .7z.001/.7z.002）的連結強制留在同一筆任務中，
	// 避免拆散到不同目錄或不同子節點導致無法合併解壓；同時以 usedNames 保證每筆子任務的 DestName 唯一。
	if req.SplitTasks && len(req.URLs) > 1 {
		groups := groupExternalItemsForSplit(req.URLs)
		if len(groups) > 1 {
			created := make([]*tasks.Task, 0, len(groups))
			usedNames := make(map[string]int, len(groups))
			cleanRoot := strings.TrimSpace(req.DestName)
			for idx, grp := range groups {
				cfg := baseCfg
				candName := fmt.Sprintf("%s_%02d", cleanRoot, idx+1)
				if repName := inferExternalItemFileName(grp[0]); repName != "" {
					if base := archive.TrimArchiveStem(repName); base != "" {
						candName = cleanRoot + "_" + base
					}
				}
				key := strings.ToLower(candName)
				usedNames[key]++
				if usedNames[key] > 1 {
					candName = fmt.Sprintf("%s_%02d", candName, usedNames[key])
				}
				cfg.DestName = candName
				title := strings.TrimSpace(req.Title)
				if title != "" {
					title = fmt.Sprintf("%s [%d/%d]", title, idx+1, len(groups))
				}
				t, err := s.taskService().CreateExternal(r.Context(), tasks.CreateExternalParams{
					Type:   tasks.TaskType(req.Type),
					Title:  title,
					URLs:   grp,
					Config: cfg,
				})
				if err != nil {
					writeError(w, http.StatusBadRequest, "INVALID", err.Error())
					return
				}
				t.Config.ManualPasswordsEnc = ""
				created = append(created, t)
			}
			writeJSON(w, map[string]any{
				"tasks": created,
				"count": len(created),
			})
			return
		}
	}

	t, err := s.taskService().CreateExternal(r.Context(), tasks.CreateExternalParams{
		Type:   tasks.TaskType(req.Type),
		Title:  req.Title,
		URLs:   req.URLs,
		Config: baseCfg,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	t.Config.ManualPasswordsEnc = ""
	writeJSON(w, t)
}

// inferExternalItemFileName 推導外部下載項目的檔名：優先取 FileName，缺省時從 URL 路徑段提取
// （相容 MediaFire 常見的 /file/<key>/<name>/file 格式）。
func inferExternalItemFileName(it tasks.ExternalItem) string {
	if fn := strings.TrimSpace(it.FileName); fn != "" {
		return fn
	}
	u, err := url.Parse(strings.TrimSpace(it.URL))
	if err != nil || u.Path == "" {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) == 0 {
		return ""
	}
	cand := segs[len(segs)-1]
	if strings.EqualFold(cand, "file") && len(segs) >= 2 {
		cand = segs[len(segs)-2]
	}
	if strings.Contains(strings.ToLower(u.Hostname()), "mediafire.com") {
		cand = strings.ReplaceAll(cand, "+", " ")
	}
	if unesc, uerr := url.PathUnescape(cand); uerr == nil {
		cand = unesc
	}
	return strings.TrimSpace(path.Base(cand))
}

// groupExternalItemsForSplit 在批量拆單前依分卷組鍵聚合項目：
// 同一個分卷壓縮包的各分卷維持在同一組，其餘普通檔案各自獨立成組，並保留原始出現順序。
func groupExternalItemsForSplit(items []tasks.ExternalItem) [][]tasks.ExternalItem {
	groups := make([][]tasks.ExternalItem, 0, len(items))
	groupIdx := make(map[string]int, len(items))
	for _, it := range items {
		name := inferExternalItemFileName(it)
		gk, _, _ := archive.VolumeGroupKeyForFile(name)
		if gk != "" {
			if idx, ok := groupIdx[gk]; ok {
				groups[idx] = append(groups[idx], it)
				continue
			}
			groupIdx[gk] = len(groups)
			groups = append(groups, []tasks.ExternalItem{it})
			continue
		}
		groups = append(groups, []tasks.ExternalItem{it})
	}
	return groups
}

func (s *Server) resolveUploadTarget(ctx context.Context, explicit string, autoUpload *bool) (string, bool) {
	target := strings.TrimSpace(explicit)
	if autoUpload != nil && !*autoUpload {
		return "", false
	}
	if target != "" {
		if !strings.Contains(target, ":") {
			target += ":"
		}
		if autoUpload != nil {
			return target, *autoUpload
		}
		return target, true
	}
	defRemote, defPath := s.defaultUploadTarget(ctx)
	if defRemote != "" {
		return normalizeRemoteTarget(defRemote, defPath), true
	}
	return "", false
}

// ── 4. JavaScript 解析器插件（/api/parsers）──

func (s *Server) handleParsersList(w http.ResponseWriter, r *http.Request) {
	list, err := s.parsers.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"items":          list,
		"example_script": plugins.ExampleFXTwitterScript,
	})
}

func (s *Server) handleParsersSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Script  string `json:"script"`
		Enabled *bool  `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	en := true
	if req.Enabled != nil {
		en = *req.Enabled
	}
	saved, err := s.parsers.Save(r.Context(), req.Script, en)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, saved)
}

func (s *Server) handleParsersToggle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效插件 ID")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.parsers.Toggle(r.Context(), id, req.Enabled); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "插件不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleParsersDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效插件 ID")
		return
	}
	if err := s.parsers.Delete(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "插件不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleParsersResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL       string `json:"url"`
		Script    string `json:"script"` // 可選：未保存腳本即時試跑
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
	if strings.TrimSpace(req.URL) == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "請輸入欲解析的 URL")
		return
	}
	pctx := r.Context()
	if strings.TrimSpace(req.ProxyMode) != "" {
		extProxy, err := s.resolveProxyForMode(r.Context(), req.ProxyMode, req.ProxyID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", err.Error())
			return
		}
		pctx = plugins.WithProxyOverride(pctx, extProxy)
	}
	if strings.TrimSpace(req.Script) != "" {
		res, handled, err := s.parsers.Engine().Execute(pctx, req.Script, req.URL)
		if err != nil {
			writeError(w, http.StatusBadRequest, "PARSE_FAILED", err.Error())
			return
		}
		if !handled {
			writeError(w, http.StatusBadRequest, "NOT_HANDLED", "此插件的 canHandle(url) 回傳 false")
			return
		}
		writeJSON(w, res)
		return
	}
	res, err := s.parsers.ResolveURL(pctx, req.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, "PARSE_FAILED", err.Error())
		return
	}
	writeJSON(w, res)
}

// ── 5. Helper Bots 中轉加速池（/api/telegram/helper-bots）──

func (s *Server) handleHelperBotsList(w http.ResponseWriter, r *http.Request) {
	list, err := s.helperBots.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	opt := s.helperBots.RelayOptions(r.Context())
	writeJSON(w, map[string]any{
		"items":         list,
		"channel_id":    opt.ChannelID,
		"min_size_mb":   opt.MinSizeBytes >> 20,
		"keep_messages": opt.KeepMessages,
	})
}

func (s *Server) handleHelperBotsCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Label  string `json:"label"` // 向下相容舊欄位名
		Token  string `json:"token"`
		Verify *bool  `json:"verify"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	botName := strings.TrimSpace(req.Name)
	if botName == "" {
		botName = strings.TrimSpace(req.Label)
	}
	verify := true
	if req.Verify != nil {
		verify = *req.Verify
	}
	row, err := s.helperBots.Create(r.Context(), botName, req.Token, verify)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, row)
}

func (s *Server) handleHelperBotsToggle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效 Helper Bot ID")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.helperBots.Toggle(r.Context(), id, req.Enabled); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Helper Bot 不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleHelperBotsTest(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效 Helper Bot ID")
		return
	}
	username, err := s.helperBots.Test(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusBadGateway, "BOT_TEST_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "username": username})
}

func (s *Server) handleHelperBotsDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效 Helper Bot ID")
		return
	}
	if err := s.helperBots.Delete(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Helper Bot 不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// ── 6. Webhook / Exec Hook 通知（/api/webhooks）──

func (s *Server) handleWebhooksList(w http.ResponseWriter, r *http.Request) {
	list, err := s.notifier.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"items": list})
}

func (s *Server) handleWebhooksCreate(w http.ResponseWriter, r *http.Request) {
	var req notify.HookInput
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	row, err := s.notifier.Create(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, row)
}

func (s *Server) handleWebhooksUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效通知 ID")
		return
	}
	var req notify.HookInput
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	row, err := s.notifier.Update(r.Context(), id, req)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "通知設定不存在")
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, row)
}

func (s *Server) handleWebhooksDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效通知 ID")
		return
	}
	if err := s.notifier.Delete(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "通知設定不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) handleWebhooksTest(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效通知 ID")
		return
	}
	if err := s.notifier.Test(r.Context(), id); err != nil {
		writeError(w, http.StatusBadGateway, "NOTIFY_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// ── 7. Telegram Bot 遙控器設定（/api/bot/config）──

func (s *Server) handleBotConfigGet(w http.ResponseWriter, r *http.Request) {
	if s.botCtrl == nil {
		writeJSON(w, map[string]any{"enabled": false, "token_set": false, "allowed_users": []int64{}, "notify_enabled": false})
		return
	}
	view, _ := s.botCtrl.ReadConfig(r.Context())
	writeJSON(w, view)
}

func (s *Server) handleBotConfigPut(w http.ResponseWriter, r *http.Request) {
	if s.botCtrl == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Bot 控制器未初始化")
		return
	}
	var req struct {
		Enabled       bool    `json:"enabled"`
		NotifyEnabled bool    `json:"notify_enabled"`
		Token         string  `json:"token"`
		AllowedUsers  []int64 `json:"allowed_users"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.botCtrl.SaveConfig(r.Context(), req.Enabled, req.NotifyEnabled, req.Token, req.AllowedUsers); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	view, _ := s.botCtrl.ReadConfig(r.Context())
	writeJSON(w, view)
}

// ── 8. 系統資訊、重啟與 Web 一鍵自我更新（/api/system/*）──

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	started := s.startedAt
	if started.IsZero() {
		started = time.Now()
	}
	var activeTasks, pendingTasks, totalTasks int
	_ = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&totalTasks)
	_ = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status IN ('scanning','downloading','extracting','uploading')").Scan(&activeTasks)
	_ = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE status = 'pending'").Scan(&pendingTasks)

	workers := s.settingInt(ctx, "limits.download_workers", s.cfg.Limits.DownloadWorkers)
	writeJSON(w, map[string]any{
		"version":         version.Version,
		"commit":          version.Commit,
		"go_version":      runtime.Version(),
		"goos":            runtime.GOOS,
		"goarch":          runtime.GOARCH,
		"started_at":      started.UnixMilli(),
		"uptime_seconds":  int64(time.Since(started).Seconds()),
		"data_dir":        s.cfg.Storage.DataDir,
		"db_path":         s.cfg.Paths.DB,
		"listen":          s.cfg.Server.Listen,
		"tasks_total":     totalTasks,
		"tasks_active":    activeTasks,
		"tasks_pending":   pendingTasks,
		"download_workers": workers,
	})
}

func (s *Server) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"ok":      true,
		"message": "服務將於 1 秒後優雅重啟",
	})
	s.triggerRestart(w)
}

func (s *Server) handleSystemUpdateCheck(w http.ResponseWriter, r *http.Request) {
	u := &selfupdate.Updater{CurrentVersion: version.Version}
	res, err := u.Check(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPDATE_CHECK_FAILED", err.Error())
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleSystemUpdateApply(w http.ResponseWriter, r *http.Request) {
	u := &selfupdate.Updater{CurrentVersion: version.Version}
	res, err := u.Apply(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "UPDATE_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok":             true,
		"latest_version": res.LatestVersion,
		"message":        "新版二進位已驗證並替換，服務將於 1 秒後優雅重啟生效",
	})
	s.triggerRestart(w)
}

// 確保 context 導入不被誤刪
var _ context.Context
