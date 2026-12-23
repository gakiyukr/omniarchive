package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// rcloneClientForCurrentMode 以最新 settings 表中的 upload.config_mode 建立 rclone 客戶端。
func (s *Server) rcloneClientForCurrentMode(ctx context.Context) (*upload.Client, string, error) {
	mode := s.cfg.Upload.ConfigMode
	if v := s.settingString(ctx, "upload.config_mode"); v != "" {
		mode = v
	}
	client, err := upload.NewClient(upload.Config{
		Path:             s.effectiveRclonePath(ctx),
		Mode:             mode,
		RcloneConfigPath: s.cfg.Upload.RcloneConfigPath,
	})
	return client, mode, err
}

// rcloneConfigSnapshot 封裝回傳給前端的 rclone 配置總覽（敏感欄位已脫敏）。
type rcloneConfigSnapshot struct {
	ConfigMode string              `json:"config_mode"`
	ConfigPath string              `json:"config_path"`
	Exists     bool                `json:"exists"`
	Editable   bool                `json:"editable"`
	Encrypted  bool                `json:"encrypted"`
	Notice     string              `json:"notice,omitempty"`
	Remotes    []upload.RemoteView `json:"remotes"`
}

// checkPathWritable 檢查目標配置檔（或其父目錄）是否具備寫入權限，
// 讓前端提前呈現清晰提示（例如服務帳號無權寫入某個系統目錄時）。
func checkPathWritable(path string, exists bool) (bool, string) {
	if exists {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return false, fmt.Sprintf("目前服務帳號對配置檔 %s 沒有寫入權限（%v）", path, err)
		}
		_ = f.Close()
		return true, ""
	}
	dir := filepath.Dir(path)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		f, err := os.CreateTemp(dir, ".omniarchive-rw-check-*")
		if err != nil {
			return false, fmt.Sprintf("目前服務帳號對目錄 %s 沒有寫入權限（%v）", dir, err)
		}
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return true, ""
	}
	return true, ""
}

// buildRcloneConfigSnapshot 讀取並構建當前 rclone 配置的脫敏總覽。
func (s *Server) buildRcloneConfigSnapshot(ctx context.Context) (*rcloneConfigSnapshot, error) {
	client, mode, err := s.rcloneClientForCurrentMode(ctx)
	if err != nil {
		return nil, err
	}
	snap := &rcloneConfigSnapshot{
		ConfigMode: mode,
		Remotes:    []upload.RemoteView{},
	}
	if mode == upload.ModeIsolated {
		snap.Editable = false
		snap.Notice = "目前為 isolated（環境變數隔離）模式，不使用實體 rclone.conf；如需可視化編輯請於「設定」頁切回 user_config 模式。"
		return snap, nil
	}
	cfgPath, err := client.ConfigFilePath(ctx)
	if err != nil {
		return nil, err
	}
	snap.ConfigPath = cfgPath

	raw, exists, err := upload.LoadConfigFile(cfgPath)
	if err != nil {
		return nil, err
	}
	snap.Exists = exists

	doc, parseErr := upload.ParseConfigINI(raw)
	if parseErr != nil {
		if errors.Is(parseErr, upload.ErrEncryptedConfig) {
			snap.Encrypted = true
			snap.Editable = false
			snap.Notice = parseErr.Error()
			return snap, nil
		}
		return nil, parseErr
	}
	snap.Remotes = doc.ListViews()

	writable, reason := checkPathWritable(cfgPath, exists)
	snap.Editable = writable
	if !writable {
		snap.Notice = reason
	}
	return snap, nil
}

// handleRcloneConfigGet 回傳脫敏後的 rclone 配置檔結構化總覽。
func (s *Server) handleRcloneConfigGet(w http.ResponseWriter, r *http.Request) {
	snap, err := s.buildRcloneConfigSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	writeJSON(w, snap)
}

// rcloneRemoteUpsertReq 為新增／編輯單個 Remote 的請求格式。
type rcloneRemoteUpsertReq struct {
	Name        string               `json:"name"`
	Type        string               `json:"type"`
	Fields      []upload.ConfigField `json:"fields"`
	KeepSecrets []string             `json:"keep_secrets"`
	ObscureKeys []string             `json:"obscure_keys"`
}

// resolveEditableRcloneConfig 驗證當前模式可編輯並回傳客戶端、路徑與已解析文件。
func (s *Server) resolveEditableRcloneConfig(ctx context.Context) (*upload.Client, string, *upload.ConfigDocument, error) {
	client, mode, err := s.rcloneClientForCurrentMode(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	if mode == upload.ModeIsolated {
		return nil, "", nil, errors.New("isolated 模式不支援編輯實體 rclone.conf")
	}
	cfgPath, err := client.ConfigFilePath(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	raw, _, err := upload.LoadConfigFile(cfgPath)
	if err != nil {
		return nil, "", nil, err
	}
	doc, err := upload.ParseConfigINI(raw)
	if err != nil {
		return nil, "", nil, err
	}
	return client, cfgPath, doc, nil
}

// obscureRequestedFields 對請求中標記為需混淆的欄位呼叫 `rclone obscure -`（僅在值非空時執行）。
func obscureRequestedFields(ctx context.Context, client *upload.Client, fields []upload.ConfigField, obscureKeys []string) ([]upload.ConfigField, error) {
	if len(obscureKeys) == 0 {
		return fields, nil
	}
	want := make(map[string]bool, len(obscureKeys))
	for _, k := range obscureKeys {
		want[strings.TrimSpace(k)] = true
	}
	out := make([]upload.ConfigField, len(fields))
	copy(out, fields)
	for i := range out {
		key := strings.TrimSpace(out[i].Key)
		val := strings.TrimSpace(out[i].Value)
		if want[key] && val != "" {
			obscured, err := client.Obscure(ctx, val)
			if err != nil {
				return nil, fmt.Errorf("混淆欄位 %q 失敗: %w", key, err)
			}
			out[i].Value = obscured
		}
	}
	return out, nil
}

// recordRcloneConfigEvent 將配置變更寫入事件流供「日誌」頁審計（絕不包含任何密鑰值）。
func (s *Server) recordRcloneConfigEvent(ctx context.Context, action, remoteName, remoteType string) {
	if s.db == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"action": action,
		"remote": remoteName,
		"type":   remoteType,
	})
	_, _ = s.db.ExecContext(ctx,
		"INSERT INTO events (ts, level, type, payload) VALUES (?, 'info', 'rclone_config', ?)",
		time.Now().UnixMilli(), string(payload))
}

// handleRcloneRemoteCreate 新增一個 Remote 到 rclone.conf。
func (s *Server) handleRcloneRemoteCreate(w http.ResponseWriter, r *http.Request) {
	var req rcloneRemoteUpsertReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	s.rcloneMu.Lock()
	defer s.rcloneMu.Unlock()

	client, cfgPath, doc, err := s.resolveEditableRcloneConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	fields, err := obscureRequestedFields(r.Context(), client, req.Fields, req.ObscureKeys)
	if err != nil {
		writeError(w, http.StatusBadRequest, "OBSCURE_FAILED", err.Error())
		return
	}
	if err := doc.UpsertRemote("", req.Name, req.Type, fields, nil); err != nil {
		status := http.StatusBadRequest
		code := "INVALID"
		if errors.Is(err, upload.ErrRemoteExists) {
			status = http.StatusConflict
			code = "EXISTS"
		}
		writeError(w, status, code, err.Error())
		return
	}
	if err := upload.SaveConfigFile(cfgPath, doc.Render()); err != nil {
		writeError(w, http.StatusInternalServerError, "SAVE_FAILED", err.Error())
		return
	}
	s.recordRcloneConfigEvent(r.Context(), "create", req.Name, req.Type)
	snap, err := s.buildRcloneConfigSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, snap)
}

// handleRcloneRemoteUpdate 更新既有 Remote（支援改名與保留未修改的敏感欄位）。
func (s *Server) handleRcloneRemoteUpdate(w http.ResponseWriter, r *http.Request) {
	oldName := r.PathValue("name")
	if err := upload.ValidateRemoteName(oldName); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	var req rcloneRemoteUpsertReq
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	targetName := strings.TrimSpace(req.Name)
	if targetName == "" {
		targetName = oldName
	}

	s.rcloneMu.Lock()
	defer s.rcloneMu.Unlock()

	client, cfgPath, doc, err := s.resolveEditableRcloneConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	fields, err := obscureRequestedFields(r.Context(), client, req.Fields, req.ObscureKeys)
	if err != nil {
		writeError(w, http.StatusBadRequest, "OBSCURE_FAILED", err.Error())
		return
	}
	keep := make(map[string]bool, len(req.KeepSecrets))
	for _, k := range req.KeepSecrets {
		keep[strings.TrimSpace(k)] = true
	}
	if err := doc.UpsertRemote(oldName, targetName, req.Type, fields, keep); err != nil {
		status := http.StatusBadRequest
		code := "INVALID"
		switch {
		case errors.Is(err, upload.ErrRemoteNotFound):
			status = http.StatusNotFound
			code = "NOT_FOUND"
		case errors.Is(err, upload.ErrRemoteExists):
			status = http.StatusConflict
			code = "EXISTS"
		}
		writeError(w, status, code, err.Error())
		return
	}
	if err := upload.SaveConfigFile(cfgPath, doc.Render()); err != nil {
		writeError(w, http.StatusInternalServerError, "SAVE_FAILED", err.Error())
		return
	}

	// 若該 Remote 原本是預設上傳目標且被改名，同步更新 settings 表避免指向失效名稱
	if targetName != oldName && s.settingString(r.Context(), settingDefaultRemote) == oldName {
		if encoded, mErr := json.Marshal(targetName); mErr == nil {
			_, _ = s.db.ExecContext(r.Context(),
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				settingDefaultRemote, string(encoded), time.Now().UnixMilli())
		}
	}

	s.recordRcloneConfigEvent(r.Context(), "update", targetName, req.Type)
	snap, err := s.buildRcloneConfigSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, snap)
}

// handleRcloneRemoteDelete 刪除指定 Remote。
func (s *Server) handleRcloneRemoteDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := upload.ValidateRemoteName(name); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	s.rcloneMu.Lock()
	defer s.rcloneMu.Unlock()

	_, cfgPath, doc, err := s.resolveEditableRcloneConfig(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	if err := doc.DeleteRemote(name); err != nil {
		if errors.Is(err, upload.ErrRemoteNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if err := upload.SaveConfigFile(cfgPath, doc.Render()); err != nil {
		writeError(w, http.StatusInternalServerError, "SAVE_FAILED", err.Error())
		return
	}
	s.recordRcloneConfigEvent(r.Context(), "delete", name, "")
	snap, err := s.buildRcloneConfigSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, snap)
}

// handleRcloneRemoteTest 測試指定 Remote 的連線與憑證有效性。
func (s *Server) handleRcloneRemoteTest(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := upload.ValidateRemoteName(name); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	client, _, err := s.rcloneClientForCurrentMode(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	testCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	res, err := client.TestRemote(testCtx, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if res != nil && !res.OK && res.Error != "" && res.ErrorCode == "" {
		res.ErrorCode = string(errcode.ClassifyMessage(res.Error, "upload"))
	}
	writeJSON(w, res)
}

// handleRcloneConfigRawGet 明確請求時回傳 rclone.conf 原始純文字（供進階 INI 模式編輯）。
func (s *Server) handleRcloneConfigRawGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	client, mode, err := s.rcloneClientForCurrentMode(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if mode == upload.ModeIsolated {
		writeError(w, http.StatusBadRequest, "ISOLATED_MODE", "isolated 模式不使用實體 rclone.conf")
		return
	}
	cfgPath, err := client.ConfigFilePath(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	raw, exists, err := upload.LoadConfigFile(cfgPath)
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	if _, err := upload.ParseConfigINI(raw); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_CONFIG", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"config_path": cfgPath,
		"exists":      exists,
		"content":     raw,
	})
}

// handleRcloneConfigRawPut 驗證並原子寫入完整的 rclone.conf 純文字內容。
func (s *Server) handleRcloneConfigRawPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	s.rcloneMu.Lock()
	defer s.rcloneMu.Unlock()

	client, mode, err := s.rcloneClientForCurrentMode(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if mode == upload.ModeIsolated {
		writeError(w, http.StatusBadRequest, "ISOLATED_MODE", "isolated 模式不支援寫入實體 rclone.conf")
		return
	}
	cfgPath, err := client.ConfigFilePath(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_CONFIG_ERROR", err.Error())
		return
	}
	// 先驗證語法合法與未加密
	if _, err := upload.ParseConfigINI(req.Content); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_CONFIG", err.Error())
		return
	}
	if err := upload.SaveConfigFile(cfgPath, req.Content); err != nil {
		writeError(w, http.StatusInternalServerError, "SAVE_FAILED", err.Error())
		return
	}
	s.recordRcloneConfigEvent(r.Context(), "save_raw", "*", "")
	snap, err := s.buildRcloneConfigSnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, snap)
}
