package server

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gakiyukr/omniarchive/internal/service"
)

func (s *Server) handleMonitorsList(w http.ResponseWriter, r *http.Request) {
	items, err := s.monitors.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"items": items})
}

func (s *Server) handleMonitorsCreate(w http.ResponseWriter, r *http.Request) {
	var req service.CreateMonitorParams
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	m, err := s.monitors.Create(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleMonitorsUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的監聽 ID")
		return
	}
	var req service.UpdateMonitorParams
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	m, err := s.monitors.Update(r.Context(), id, req)
	if errors.Is(err, service.ErrMonitorNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleMonitorsToggle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的監聽 ID")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	m, err := s.monitors.Toggle(r.Context(), id, req.Enabled)
	if errors.Is(err, service.ErrMonitorNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, m)
}

func (s *Server) handleMonitorsCheck(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的監聽 ID")
		return
	}
	res, err := s.monitors.CheckNow(r.Context(), id)
	if errors.Is(err, service.ErrMonitorNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "CHECK_FAILED", err.Error())
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleMonitorsDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的監聽 ID")
		return
	}
	err = s.monitors.Delete(r.Context(), id)
	if errors.Is(err, service.ErrMonitorNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}
