package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/external"
)

func (s *Server) toolManager() *external.ToolInstallerManager {
	s.toolInstallersMu.Lock()
	defer s.toolInstallersMu.Unlock()
	if s.toolInstallers == nil {
		s.toolInstallers = external.NewToolInstallerManager()
	}
	return s.toolInstallers
}

func (s *Server) aria2DaemonMgr() *external.ManagedAria2Daemon {
	s.aria2DaemonMu.Lock()
	defer s.aria2DaemonMu.Unlock()
	if s.aria2Daemon == nil {
		s.aria2Daemon = external.NewManagedAria2Daemon(s.log)
	}
	return s.aria2Daemon
}

// effectiveRclonePath 解析目前生效的 rclone 執行檔路徑（settings 熱設定 → 託管路徑 → 啟動配置）。
func (s *Server) effectiveRclonePath(ctx context.Context) string {
	configured := strings.TrimSpace(s.settingString(ctx, "upload.rclone_path"))
	if configured == "" && s.cfg != nil {
		configured = strings.TrimSpace(s.cfg.Upload.RclonePath)
	}
	if eff, ok := external.ResolveEffectiveToolPath(external.ToolRclone, s.chromeDataDir(), configured); ok {
		return eff
	}
	return configured
}

// effectiveSevenZipPath 解析目前生效的 7z 執行檔路徑（settings 熱設定 → 託管路徑 → 啟動配置）。
func (s *Server) effectiveSevenZipPath(ctx context.Context) string {
	configured := strings.TrimSpace(s.settingString(ctx, "extract.sevenzip_path"))
	if configured == "" && s.cfg != nil {
		configured = strings.TrimSpace(s.cfg.Extract.SevenZipPath)
	}
	if eff, ok := external.ResolveEffectiveToolPath(external.Tool7z, s.chromeDataDir(), configured); ok {
		return eff
	}
	return configured
}

func (s *Server) configuredToolPath(ctx context.Context, tool string) string {
	switch tool {
	case external.Tool7z:
		if v := strings.TrimSpace(s.settingString(ctx, "extract.sevenzip_path")); v != "" {
			return v
		}
		if s.cfg != nil {
			return strings.TrimSpace(s.cfg.Extract.SevenZipPath)
		}
	case external.ToolRclone:
		if v := strings.TrimSpace(s.settingString(ctx, "upload.rclone_path")); v != "" {
			return v
		}
		if s.cfg != nil {
			return strings.TrimSpace(s.cfg.Upload.RclonePath)
		}
	case external.ToolYtdlp:
		if v := strings.TrimSpace(s.settingString(ctx, "ytdlp.path")); v != "" {
			return v
		}
		return "yt-dlp"
	case external.ToolAria2:
		return ""
	}
	return ""
}

func (s *Server) inspectTool(ctx context.Context, tool string) external.ToolStatusView {
	view := external.InspectToolEnvironment(
		tool,
		s.chromeDataDir(),
		s.configuredToolPath(ctx, tool),
		s.toolManager().Status(tool),
	)
	if tool == external.ToolAria2 {
		st := s.aria2DaemonMgr().Status()
		view.DaemonRunning = st.Running
		view.DaemonPID = st.PID
		view.DaemonRPCURL = st.RPCURL
		view.DaemonError = st.Error
	}
	return view
}

// readAria2SecretPlain 解密並回傳目前的 Aria2 RPC 密鑰（若無則回空字串）。
func (s *Server) readAria2SecretPlain(ctx context.Context) string {
	if enc := strings.TrimSpace(s.settingString(ctx, "aria2.secret_enc")); enc != "" {
		if plain, err := crypt.DecryptBase64(s.key, enc); err == nil {
			return strings.TrimSpace(string(plain))
		}
	}
	return strings.TrimSpace(s.settingString(ctx, "aria2.secret"))
}

// ensureManagedAria2Running 確保託管 Aria2 本機 RPC 守護進程處於運行狀態，
// 並在尚未設定密鑰／RPC 位址時自動補齊（寫入 SQLite settings 表）。
func (s *Server) ensureManagedAria2Running(ctx context.Context) (external.ManagedAria2Status, error) {
	dataDir := s.chromeDataDir()
	binPath, ok := external.ResolveEffectiveToolPath(external.ToolAria2, dataDir, "")
	if !ok || strings.TrimSpace(binPath) == "" {
		return s.aria2DaemonMgr().Status(), errors.New("尚未安裝 Aria2 Next，請先點「一鍵安裝並自動配置」")
	}

	secret := s.readAria2SecretPlain(ctx)
	generatedSecret := false
	if secret == "" {
		secret = external.GenerateAria2Secret()
		generatedSecret = true
	}

	dlDir := filepath.Join(dataDir, "downloads")
	if s.cfg != nil && strings.TrimSpace(s.cfg.Paths.Downloads) != "" {
		dlDir = s.cfg.Paths.Downloads
	}
	stateDir := filepath.Join(external.ToolManagedDir(dataDir, external.ToolAria2), "state")

	st, err := s.aria2DaemonMgr().Start(binPath, dlDir, stateDir, secret, external.DefaultManagedAria2Port)
	if err != nil {
		return st, err
	}

	// 將託管 RPC URL、密鑰與 managed 標記同步寫入 settings 表，使任務熱讀取即可直接連線
	now := time.Now().UnixMilli()
	rpcJSON, _ := json.Marshal(st.RPCURL)
	managedJSON, _ := json.Marshal("true")
	if txErr := s.db.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.rpc_url', ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			string(rpcJSON), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.managed', ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			string(managedJSON), now); err != nil {
			return err
		}
		if generatedSecret {
			encB64, err := crypt.EncryptBase64(s.key, []byte(secret))
			if err != nil {
				return err
			}
			encJSON, err := json.Marshal(encB64)
			if err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `DELETE FROM settings WHERE key = 'aria2.secret'`)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.secret_enc', ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				string(encJSON), now); err != nil {
				return err
			}
		}
		return nil
	}); txErr != nil {
		return st, txErr
	}
	return st, nil
}

// autoStartManagedAria2 於服務啟動時檢查 aria2.managed，若已啟用則自動拉起託管 Aria2 RPC。
func (s *Server) autoStartManagedAria2() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !strings.EqualFold(s.settingString(ctx, "aria2.managed"), "true") {
		return
	}
	st, err := s.ensureManagedAria2Running(ctx)
	if err != nil {
		if s.log != nil {
			s.log.Warn("自動啟動託管 Aria2 RPC 失敗", "error", err)
		}
		return
	}
	if s.log != nil {
		s.log.Info("託管 Aria2 RPC 已自動啟動", "pid", st.PID, "rpc_url", st.RPCURL)
	}
}

// stopManagedAria2 優雅終止託管 Aria2 進程（服務關閉或移除託管工具時呼叫）。
func (s *Server) stopManagedAria2() {
	s.aria2DaemonMu.Lock()
	d := s.aria2Daemon
	s.aria2DaemonMu.Unlock()
	if d != nil {
		d.Stop()
	}
}

// applyInstalledToolSettings 於單一工具安裝成功後自動寫入對應 settings 鍵（即時生效免重啟）。
func (s *Server) applyInstalledToolSettings(ctx context.Context, tool, execPath string, info external.ManagedToolInfo) error {
	now := time.Now().UnixMilli()
	var settingKey string
	switch tool {
	case external.Tool7z:
		settingKey = "extract.sevenzip_path"
	case external.ToolRclone:
		settingKey = "upload.rclone_path"
	case external.ToolYtdlp:
		settingKey = "ytdlp.path"
	}

	if err := s.db.WithTx(func(tx *sql.Tx) error {
		if settingKey != "" {
			pathJSON, err := json.Marshal(strings.TrimSpace(execPath))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				settingKey, string(pathJSON), now); err != nil {
				return err
			}
		}
		evPayload, _ := json.Marshal(map[string]any{
			"action":   "install",
			"tool":     tool,
			"version":  info.Version,
			"platform": info.Platform,
			"path":     execPath,
		})
		_, _ = tx.ExecContext(ctx,
			`INSERT INTO events (ts, level, type, payload) VALUES (?, 'info', 'tool_install', ?)`,
			now, string(evPayload))
		return nil
	}); err != nil {
		return err
	}

	// Aria2 Next 安裝完成後自動補齊密鑰並拉起本機託管 RPC 守護進程
	if tool == external.ToolAria2 {
		if _, err := s.ensureManagedAria2Running(ctx); err != nil {
			return fmt.Errorf("Aria2 Next 已安裝但啟動託管 RPC 失敗: %w", err)
		}
	}
	return nil
}

// handleSettingsToolsList 回傳全部受管依賴工具（7z / aria2 / ytdlp / rclone）的狀態總覽。
func (s *Server) handleSettingsToolsList(w http.ResponseWriter, r *http.Request) {
	items := make(map[string]external.ToolStatusView, len(external.AllManagedTools))
	for _, name := range external.AllManagedTools {
		items[name] = s.inspectTool(r.Context(), name)
	}
	writeJSON(w, map[string]any{"items": items})
}

// handleSettingsToolStatus 回傳單一依賴工具的偵測狀態、託管資訊與即時安裝進度。
func (s *Server) handleSettingsToolStatus(w http.ResponseWriter, r *http.Request) {
	tool := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !external.ValidManagedTool(tool) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "不支援的工具模組："+tool)
		return
	}
	writeJSON(w, s.inspectTool(r.Context(), tool))
}

// handleSettingsToolInstall 啟動指定工具的背景一鍵下載安裝。
func (s *Server) handleSettingsToolInstall(w http.ResponseWriter, r *http.Request) {
	tool := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !external.ValidManagedTool(tool) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "不支援的工具模組："+tool)
		return
	}
	var req struct {
		ProxyID string `json:"proxy_id"`
	}
	// 允許空請求體（不走代理時可不傳 JSON）
	if r.ContentLength != 0 {
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
			return
		}
	}
	proxyURL := ""
	if id := strings.TrimSpace(req.ProxyID); id != "" {
		entry, ok := external.ResolveProxyEntry(s.externalProxyEntries(r.Context()), id)
		if !ok {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "指定的外部代理不存在")
			return
		}
		proxyURL = entry.URL
	}

	// 若重裝 aria2 且守護進程正在跑，先停止避免覆寫執行中二進位檔失敗（ETXTBSY）
	if tool == external.ToolAria2 {
		s.stopManagedAria2()
	}

	state, err := s.toolManager().Start(tool, external.ToolInstallRequest{
		DataDir:  s.chromeDataDir(),
		ProxyURL: proxyURL,
		OnConfigured: func(ctx context.Context, execPath string, info external.ManagedToolInfo) error {
			return s.applyInstalledToolSettings(ctx, tool, execPath, info)
		},
	})
	if errors.Is(err, external.ErrToolInstallInProgress) {
		writeError(w, http.StatusConflict, "IN_PROGRESS", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok":      true,
		"install": state,
	})
}

// handleSettingsToolInstallCancel 取消指定工具進行中的背景安裝作業。
func (s *Server) handleSettingsToolInstallCancel(w http.ResponseWriter, r *http.Request) {
	tool := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !external.ValidManagedTool(tool) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "不支援的工具模組："+tool)
		return
	}
	cancelled := s.toolManager().Cancel(tool)
	writeJSON(w, map[string]any{
		"ok":        true,
		"cancelled": cancelled,
		"install":   s.toolManager().Status(tool),
	})
}

// handleSettingsToolManagedDelete 移除指定工具的程式託管目錄，並清理指向該目錄的設定項。
func (s *Server) handleSettingsToolManagedDelete(w http.ResponseWriter, r *http.Request) {
	tool := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if !external.ValidManagedTool(tool) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "不支援的工具模組："+tool)
		return
	}
	if s.toolManager().IsRunning(tool) {
		writeError(w, http.StatusConflict, "IN_PROGRESS", "該工具正在安裝中，請先取消或等待完成後再移除")
		return
	}

	if tool == external.ToolAria2 {
		s.stopManagedAria2()
	}

	dataDir := s.chromeDataDir()
	managedRoot := filepath.Clean(external.ToolManagedDir(dataDir, tool))
	if err := external.RemoveManagedTool(dataDir, tool); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "移除託管工具失敗："+err.Error())
		return
	}

	ctx := r.Context()
	now := time.Now().UnixMilli()
	clearIfManaged := func(key string) {
		cur := strings.TrimSpace(s.settingString(ctx, key))
		if cur == "" {
			return
		}
		cleanCur := filepath.Clean(cur)
		if cleanCur == managedRoot || strings.HasPrefix(cleanCur, managedRoot+string(filepath.Separator)) {
			emptyJSON, _ := json.Marshal("")
			_, _ = s.db.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				key, string(emptyJSON), now)
		}
	}

	switch tool {
	case external.Tool7z:
		clearIfManaged("extract.sevenzip_path")
	case external.ToolRclone:
		clearIfManaged("upload.rclone_path")
	case external.ToolYtdlp:
		clearIfManaged("ytdlp.path")
	case external.ToolAria2:
		falseJSON, _ := json.Marshal("false")
		_, _ = s.db.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.managed', ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			string(falseJSON), now)
		defaultLocalRPC := fmt.Sprintf("http://127.0.0.1:%d/jsonrpc", external.DefaultManagedAria2Port)
		if strings.EqualFold(strings.TrimSpace(s.settingString(ctx, "aria2.rpc_url")), defaultLocalRPC) {
			emptyJSON, _ := json.Marshal("")
			_, _ = s.db.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.rpc_url', ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				string(emptyJSON), now)
		}
	}

	writeJSON(w, s.inspectTool(ctx, tool))
}

// handleSettingsAria2Daemon 手動啟動或停止內建託管 Aria2 RPC 守護進程。
func (s *Server) handleSettingsAria2Daemon(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"` // start | stop
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	ctx := r.Context()
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "start":
		if _, err := s.ensureManagedAria2Running(ctx); err != nil {
			writeError(w, http.StatusBadRequest, "ARIA2_START_FAILED", err.Error())
			return
		}
	case "stop":
		s.stopManagedAria2()
		falseJSON, _ := json.Marshal("false")
		_, _ = s.db.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.managed', ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			string(falseJSON), time.Now().UnixMilli())
	default:
		writeError(w, http.StatusBadRequest, "INVALID", "action 僅支援 start 或 stop")
		return
	}
	writeJSON(w, s.inspectTool(ctx, external.ToolAria2))
}
