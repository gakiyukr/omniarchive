package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gakiyukr/tg-archive/internal/service"
	"github.com/gakiyukr/tg-archive/internal/tasks"
	"github.com/gakiyukr/tg-archive/internal/upload"
)

// handleLocalFilesList 列出本地檔案與「已確認上傳完成」的可清理統計。
func (s *Server) handleLocalFilesList(w http.ResponseWriter, r *http.Request) {
	list, err := s.localFiles.List(r.Context(), r.URL.Query().Get("folder"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, list)
}

// handleLocalFilesCleanup 清理已上傳的本地檔案。
// 服務層仍會強制要求 confirm=true（或 dry_run=true），此處僅做錯誤映射，
// 避免任何「自動刪除」的路徑存在。
func (s *Server) handleLocalFilesCleanup(w http.ResponseWriter, r *http.Request) {
	var p service.CleanupParams
	if err := readJSON(r, &p); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	res, err := s.localFiles.Cleanup(r.Context(), p)
	if errors.Is(err, service.ErrCleanupConfirmRequired) {
		writeError(w, http.StatusBadRequest, "CONFIRM_REQUIRED", err.Error())
		return
	}
	if errors.Is(err, service.ErrUnuploadedConfirmRequired) {
		writeError(w, http.StatusBadRequest, "UNUPLOADED_CONFIRM_REQUIRED", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, res)
}

// handleLocalFilesCreateTask 針對「本地檔案」頁所勾選的檔案／解壓目錄建立單獨解壓或上傳任務。
// 僅允許經 LocalFileService 驗證存在且安全的項目 ID，絕不信任前端直接提交磁碟路徑。
func (s *Server) handleLocalFilesCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs                       []int64  `json:"ids"`
		Title                     string   `json:"title"`
		Extract                   bool     `json:"extract"`
		PasswordMode              string   `json:"password_mode"`
		PasswordIDs               []int64  `json:"password_ids"`
		ManualPasswords           []string `json:"manual_passwords"`
		SaveToVault               bool     `json:"save_to_vault"`
		SaveLabel                 string   `json:"save_label"`
		DeleteArchiveAfterExtract bool     `json:"delete_archive_after_extract"`
		AutoUpload                *bool    `json:"auto_upload"`
		TargetRemote              string   `json:"target_remote"`
		RemoteFolder              string   `json:"remote_folder"`
		KeepLocal                 *bool    `json:"keep_local"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "請至少選擇一個本地檔案或目錄")
		return
	}

	targetRemote, autoUpload := s.resolveUploadTarget(r.Context(), req.TargetRemote, req.AutoUpload)
	if autoUpload && targetRemote != "" {
		if _, _, err := upload.SplitRemotePath(targetRemote); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", "無效的上傳遠端目標："+err.Error())
			return
		}
	}
	if !req.Extract && (!autoUpload || targetRemote == "") {
		writeError(w, http.StatusBadRequest, "INVALID", "請至少勾選「解壓壓縮包」或「上傳至雲端」（並指定有效上傳目標）")
		return
	}

	list, err := s.localFiles.List(r.Context(), "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	byID := make(map[int64]service.LocalFile, len(list.Items))
	for _, it := range list.Items {
		byID[it.ID] = it
	}

	seen := make(map[int64]bool, len(req.IDs))
	items := make([]tasks.LocalProcessItem, 0, len(req.IDs))
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		f, ok := byID[id]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID", "所選本地檔案已不存在，請重新整理列表後再試")
			return
		}
		if !f.Exists || strings.TrimSpace(f.EffectivePath) == "" {
			writeError(w, http.StatusBadRequest, "INVALID", "所選檔案不存在於磁碟："+f.FileName)
			return
		}
		if strings.Contains(f.Reason, "路徑不安全") {
			writeError(w, http.StatusBadRequest, "INVALID", "拒絕處理路徑不安全的檔案："+f.FileName)
			return
		}
		items = append(items, tasks.LocalProcessItem{
			Kind:      f.Kind,
			FileName:  f.FileName,
			FileSize:  f.FileSize,
			MediaKey:  f.MediaKey,
			LocalPath: f.EffectivePath,
			Folder:    f.Folder,
		})
	}

	keepLocal := true
	if req.KeepLocal != nil {
		keepLocal = *req.KeepLocal
	}
	fallbackLabel := strings.TrimSpace(req.RemoteFolder)
	if fallbackLabel == "" && len(items) > 0 {
		fallbackLabel = items[0].Folder
		if fallbackLabel == "" {
			fallbackLabel = items[0].FileName
		}
	}
	pwCfg, err := s.prepareTaskPasswords(r.Context(), req.PasswordMode, req.PasswordIDs, req.ManualPasswords, req.SaveToVault, req.SaveLabel, fallbackLabel)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	t, err := s.taskService().CreateLocalProcess(r.Context(), tasks.CreateLocalProcessParams{
		Title: req.Title,
		Items: items,
		Config: tasks.Config{
			TargetRemote:              targetRemote,
			AutoUpload:                autoUpload,
			KeepLocal:                 keepLocal,
			RemoteFolder:              strings.TrimSpace(req.RemoteFolder),
			Extract:                   req.Extract,
			PasswordMode:              pwCfg.mode,
			PasswordIDs:               pwCfg.ids,
			ManualPasswordsEnc:        pwCfg.manualEnc,
			ManualPasswordCount:       pwCfg.manualCount,
			DeleteArchiveAfterExtract: req.DeleteArchiveAfterExtract,
			NodePolicy:                tasks.NodePolicyLocal,
		},
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	t.Config.ManualPasswordsEnc = ""
	writeJSON(w, t)
}
