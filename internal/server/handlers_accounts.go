package server

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gakiyukr/omniarchive/internal/service"
)

// ── 賬號卡片 API（多賬號管理與下載分流）──
//
// 卡片 = 一個 Telegram 賬號（獨立加密 session + 可選獨立 API 憑證）。
// 啟用中的卡片組成逐任務輪詢池：每個下載任務開始時選定一張卡，
// 整個任務的下載由該賬號執行，攤平單賬號的 API 調用量。

// accountPathID 解析路徑中的賬號 ID。
func accountPathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid account id")
	}
	return id, nil
}

// handleAccountsList 列出全部賬號卡片（無敏感欄位；session 路徑不暴露）。
func (s *Server) handleAccountsList(w http.ResponseWriter, r *http.Request) {
	accs, err := s.accounts.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if accs == nil {
		accs = []service.Account{}
	}
	writeJSON(w, map[string]any{"accounts": accs})
}

// handleAccountToggle 啟用/停用卡片（停用 = 退出下載分流池，session 保留）。
func (s *Server) handleAccountToggle(w http.ResponseWriter, r *http.Request) {
	id, err := accountPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效賬號 ID")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 enabled 欄位")
		return
	}
	if err := s.accounts.SetEnabled(r.Context(), id, *req.Enabled); err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleAccountRemove 登出並移除卡片（盡力撤銷伺服器端授權 + 刪 session 檔）。
func (s *Server) handleAccountRemove(w http.ResponseWriter, r *http.Request) {
	id, err := accountPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效賬號 ID")
		return
	}
	if err := s.accounts.Remove(r.Context(), id); err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleAccountCredentials 設置賬號級 API 憑證；兩欄皆空 = 清除（回退共用全局憑證）。
// API Hash 以 AES-GCM 加密落庫，永不回顯明文。
func (s *Server) handleAccountCredentials(w http.ResponseWriter, r *http.Request) {
	id, err := accountPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效賬號 ID")
		return
	}
	var req struct {
		APIID   int    `json:"api_id"`
		APIHash string `json:"api_hash"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.accounts.SetCredentials(r.Context(), id, req.APIID, req.APIHash); err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleAccountSyncChats 以指定賬號執行聊天同步（寫入全域 chats 表）。
func (s *Server) handleAccountSyncChats(w http.ResponseWriter, r *http.Request) {
	id, err := accountPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效賬號 ID")
		return
	}
	if _, err := s.accounts.Get(r.Context(), id); err != nil {
		writeAccountError(w, err)
		return
	}
	mgr, err := s.accounts.ManagerByID(r.Context(), id)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	svc := service.NewChatService(mgr, s.db, s.log)
	n, err := svc.SyncForAccount(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusBadGateway, "SYNC_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "synced": n})
}

// handleAccountBindNode 手動將指定 Telegram 帳號分配給唯一執行節點（空字串或 "local" 表示歸還中控本機）。
// 每個帳號僅能歸屬一個節點，分配給子節點後中控本機將自動避開此帳號，徹底避免 AUTH_KEY_DUPLICATED 衝突。
func (s *Server) handleAccountBindNode(w http.ResponseWriter, r *http.Request) {
	id, err := accountPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效賬號 ID")
		return
	}
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.accounts.SetBoundNode(r.Context(), id, req.NodeID); err != nil {
		writeAccountError(w, err)
		return
	}
	acc, err := s.accounts.Get(r.Context(), id)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "account": acc})
}

// writeAccountError 將賬號服務錯誤映射為 HTTP 狀態碼。
func writeAccountError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrAccountNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, service.ErrAccountBusy), errors.Is(err, service.ErrAccountBoundRemote):
		writeError(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, service.ErrCredentialsNotSet):
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
	}
}
