package server

import (
	"errors"
	"net/http"

	"github.com/gakiyukr/tg-archive/internal/service"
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
