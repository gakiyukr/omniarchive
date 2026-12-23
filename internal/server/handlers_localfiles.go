package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/upload"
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
		Folder                    string   `json:"folder"`
		Folders                   []string `json:"folders"`
		OnlyUnuploaded            bool     `json:"only_unuploaded"`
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
	selectedFolders := make(map[string]bool)
	hasFolderSelection := false
	if strings.TrimSpace(req.Folder) != "" {
		selectedFolders[strings.TrimSpace(req.Folder)] = true
		hasFolderSelection = true
	}
	for _, fn := range req.Folders {
		selectedFolders[strings.TrimSpace(fn)] = true
		hasFolderSelection = true
	}
	if len(req.IDs) == 0 && !hasFolderSelection {
		writeError(w, http.StatusBadRequest, "INVALID", "請至少選擇一個本地檔案或資料夾")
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
	appendSafeFile := func(f service.LocalFile, strict bool) bool {
		if seen[f.ID] {
			return true
		}
		if req.OnlyUnuploaded && f.UploadStatus == "uploaded" {
			return true
		}
		if !f.Exists || strings.TrimSpace(f.EffectivePath) == "" {
			if strict {
				writeError(w, http.StatusBadRequest, "INVALID", "所選檔案不存在於磁碟："+f.FileName)
				return false
			}
			return true
		}
		if strings.Contains(f.Reason, "路徑不安全") {
			if strict {
				writeError(w, http.StatusBadRequest, "INVALID", "拒絕處理路徑不安全的檔案："+f.FileName)
				return false
			}
			return true
		}
		seen[f.ID] = true
		items = append(items, tasks.LocalProcessItem{
			Kind:      f.Kind,
			FileName:  f.FileName,
			FileSize:  f.FileSize,
			MediaKey:  f.MediaKey,
			LocalPath: f.EffectivePath,
			Folder:    f.Folder,
		})
		return true
	}

	for _, id := range req.IDs {
		f, ok := byID[id]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID", "所選本地檔案已不存在，請重新整理列表後再試")
			return
		}
		if !appendSafeFile(f, true) {
			return
		}
	}
	if hasFolderSelection {
		for _, f := range list.Items {
			if selectedFolders[f.Folder] {
				appendSafeFile(f, false)
			}
		}
	}
	if len(items) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "所選範圍內沒有可處理的磁碟檔案（可能已全部上傳或檔案不存在）")
		return
	}

	keepLocal := true
	if req.KeepLocal != nil {
		keepLocal = *req.KeepLocal
	}
	remoteFolder := strings.TrimSpace(req.RemoteFolder)
	if remoteFolder == "" && len(selectedFolders) == 1 {
		for name := range selectedFolders {
			if name != "" {
				remoteFolder = name
			}
		}
	}
	fallbackLabel := remoteFolder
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

	title := strings.TrimSpace(req.Title)
	if title == "" && len(selectedFolders) == 1 {
		for name := range selectedFolders {
			if name != "" {
				action := "本地上傳"
				if req.Extract && autoUpload {
					action = "本地解壓並上傳"
				} else if req.Extract {
					action = "本地解壓"
				}
				title = fmt.Sprintf("%s：%s（%d 個項目）", action, name, len(items))
			}
		}
	}

	t, err := s.taskService().CreateLocalProcess(r.Context(), tasks.CreateLocalProcessParams{
		Title: title,
		Items: items,
		Config: tasks.Config{
			TargetRemote:              targetRemote,
			AutoUpload:                autoUpload,
			KeepLocal:                 keepLocal,
			RemoteFolder:              remoteFolder,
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
