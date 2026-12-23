package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// telegramScanManager 回傳「當前掃描賬號」的卡片 ID 與 MTProto 管理器：
// 多賬號模式使用第一張啟用卡片（回傳其 ID 供存取 account_chats 專屬
// access_hash）；無卡片時回退舊單 session 路徑（accountID=0）。
func (s *Server) telegramScanManager(ctx context.Context) (int64, *telegram.Manager, error) {
	if s.accounts != nil {
		accID, mgr, err := s.accounts.PrimaryManagerWithID(ctx)
		if err != nil {
			return 0, nil, err
		}
		if mgr != nil {
			return accID, mgr, nil
		}
		// 一旦系統已建立過帳號卡片（含已綁定子節點或停用），禁止回退讀取舊版 session.enc，避免 AUTH_KEY_DUPLICATED
		if hasAny, herr := s.accounts.HasAnyAccount(ctx); herr == nil && hasAny {
			return 0, nil, errors.New("中控本機目前無可用的啟用 Telegram 帳號（請確認是否有帳號歸屬中控本機且已啟用）")
		}
	}
	creds, err := s.credStore.GetTelegramCredentials(ctx)
	if err != nil {
		return 0, nil, err
	}
	cfg := s.cfg.Telegram
	cfg.APIID = creds.APIID
	cfg.APIHash = creds.APIHash
	mgr, err := telegram.NewManager(cfg, s.cfg.Paths.Session, s.key, s.log)
	if err != nil {
		return 0, nil, err
	}
	return 0, mgr, nil
}

// telegramManagerFor 以憑證存儲構建 MTProto 管理器（不需要賬號 ID 的
// 一般操作使用；掃描類操作改用 telegramScanManager 以隔離 access_hash）。
func (s *Server) telegramManagerFor(ctx context.Context) (*telegram.Manager, error) {
	_, mgr, err := s.telegramScanManager(ctx)
	return mgr, err
}

// handleTelegramStatus Telegram 狀態：憑證設定、賬號卡片數、登入流程進行中。
func (s *Server) handleTelegramStatus(w http.ResponseWriter, r *http.Request) {
	accounts := 0
	if s.accounts != nil {
		n, err := s.accounts.CountEnabled(r.Context())
		if err == nil {
			accounts = n
		}
	}
	writeJSON(w, map[string]any{
		"credentials_set": s.credStore.CredentialsSet(r.Context()),
		"session_exists":  s.tgSessionExists(),
		"accounts":        accounts,
		"login_flow":      s.loginSvc.Snapshot(),
	})
}

// handleTelegramCredentialsPut 填寫 API 憑證（Web 表單；API Hash 加密落庫）。
func (s *Server) handleTelegramCredentialsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		APIID   int    `json:"api_id"`
		APIHash string `json:"api_hash"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.credStore.SetTelegramCredentials(r.Context(), req.APIID, req.APIHash); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLoginPhone 啟動手機號登入（發送驗證碼）。
func (s *Server) handleTelegramLoginPhone(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	if err := readJSON(r, &req); err != nil || req.Phone == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少手機號（國際格式，如 +886912345678）")
		return
	}
	if err := s.loginSvc.StartPhone(r.Context(), req.Phone); err != nil {
		writeLoginFlowError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLoginQR 啟動掃碼登入。
func (s *Server) handleTelegramLoginQR(w http.ResponseWriter, r *http.Request) {
	if err := s.loginSvc.StartQR(r.Context()); err != nil {
		writeLoginFlowError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLoginState 輪詢登入流程狀態。
func (s *Server) handleTelegramLoginState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"flow": s.loginSvc.Snapshot()})
}

// handleTelegramLoginCode 提交驗證碼。
func (s *Server) handleTelegramLoginCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := readJSON(r, &req); err != nil || req.Code == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少驗證碼")
		return
	}
	if err := s.loginSvc.SubmitCode(req.Code); err != nil {
		writeLoginFlowError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLoginPassword 提交 2FA 密碼。
func (s *Server) handleTelegramLoginPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil || req.Password == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 2FA 密碼")
		return
	}
	if err := s.loginSvc.SubmitPassword(req.Password); err != nil {
		writeLoginFlowError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLoginCancel 取消登入流程。
func (s *Server) handleTelegramLoginCancel(w http.ResponseWriter, r *http.Request) {
	if err := s.loginSvc.Cancel(); err != nil {
		writeLoginFlowError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramLogout 登出「當前賬號」：多賬號模式下登出第一張啟用卡片
// 並移除卡片（session 檔刪除、伺服器端授權撤銷）；無卡片時走舊單 session 路徑。
// 個別卡片登出走 DELETE /api/telegram/accounts/{id}。
func (s *Server) handleTelegramLogout(w http.ResponseWriter, r *http.Request) {
	if s.accounts != nil {
		accs, err := s.accounts.EnabledAccounts(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		if len(accs) > 0 {
			if rmErr := s.accounts.Remove(r.Context(), accs[0].ID); rmErr != nil {
				writeAccountError(w, rmErr)
				return
			}
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		if hasAny, herr := s.accounts.HasAnyAccount(r.Context()); herr == nil && hasAny {
			writeError(w, http.StatusBadRequest, "NO_LOCAL_ACCOUNT", "中控本機目前無啟用的帳號可登出（遠端節點帳號請於帳號卡片直接移除）")
			return
		}
	}
	mgr, err := s.telegramManagerFor(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	authSvc := service.NewAuthService(mgr, mgr.Storage(), s.log)
	if err := authSvc.Logout(r.Context()); err != nil {
		writeError(w, http.StatusBadGateway, "LOGOUT_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleTelegramQRImage 以 PNG 回傳目前 QR token 圖像（img src 直接引用）。
func (s *Server) handleTelegramQRImage(w http.ResponseWriter, r *http.Request) {
	snap := s.loginSvc.Snapshot()
	if snap == nil || snap.QRURL == "" {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "目前無有效的 QR token")
		return
	}
	pngBytes, err := telegram.QRTokenImage(snap.QRURL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(pngBytes)
}

// handleRcloneRemotes 列出當前 rclone 配置模式下可用的 Remote
// （前端上傳目標選擇用）。只讀操作，不修改用戶配置。
func (s *Server) handleRcloneRemotes(w http.ResponseWriter, r *http.Request) {
	// config_mode 可由「設定」頁熱更新；列舉 Remote 時與 Worker 使用同一份值，
	// 避免 UI 顯示的 Remote 與實際上傳可用的 Remote 不一致。
	mode := s.cfg.Upload.ConfigMode
	if v := s.settingString(r.Context(), "upload.config_mode"); v != "" {
		mode = v
	}
	client, err := upload.NewClient(upload.Config{
		Path:             s.effectiveRclonePath(r.Context()),
		Mode:             mode,
		RcloneConfigPath: s.cfg.Upload.RcloneConfigPath,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	remotes, err := client.ListRemotes(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "RCLONE_FAILED", err.Error())
		return
	}
	// rclone 無任何配置時 ListRemotes 回 nil——JSON 序列化為 null，
	// 前端下拉對其 map 會崩潰；一律歸一為空陣列。
	if remotes == nil {
		remotes = []string{}
	}
	writeJSON(w, map[string]any{
		"remotes":     remotes,
		"config_mode": mode,
	})
}

// writeLoginFlowError 將登入流程錯誤映射為 HTTP 狀態碼。
func writeLoginFlowError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrLoginFlowBusy):
		writeError(w, http.StatusConflict, "BUSY", err.Error())
	case errors.Is(err, service.ErrNoLoginFlow):
		writeError(w, http.StatusConflict, "NO_FLOW", err.Error())
	case errors.Is(err, service.ErrCredentialsNotSet):
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
	}
}

// handleTelegramResolveLink 解析 t.me 連結並落庫目標消息。
func (s *Server) handleTelegramResolveLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Link string `json:"link"`
	}
	if err := readJSON(r, &req); err != nil || req.Link == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 link")
		return
	}
	accID, mgr, err := s.telegramScanManager(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	svc := service.NewScanServiceForAccount(accID, mgr, s.db, s.log)
	result, err := svc.ResolveLink(r.Context(), req.Link)
	if err != nil {
		writeError(w, http.StatusBadGateway, "RESOLVE_FAILED", err.Error())
		return
	}
	writeJSON(w, result)
}

// handleTelegramScanComments 拉取頻道帖評論區全部媒體並落庫。
func (s *Server) handleTelegramScanComments(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DiscPeerRef string   `json:"disc_peer_ref"`
		AnchorID    int64    `json:"anchor_id"`
		MediaKinds  []string `json:"media_types"`
	}
	if err := readJSON(r, &req); err != nil || req.DiscPeerRef == "" || req.AnchorID <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 disc_peer_ref / anchor_id")
		return
	}
	accID, mgr, err := s.telegramScanManager(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	var kinds []telegram.MediaKind
	for _, k := range req.MediaKinds {
		parsed, perr := telegram.MediaKindFromString(k)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "INVALID", perr.Error())
			return
		}
		kinds = append(kinds, parsed...)
	}
	svc := service.NewScanServiceForAccount(accID, mgr, s.db, s.log)
	result, err := svc.ScanLinkComments(r.Context(), req.DiscPeerRef, req.AnchorID, kinds)
	if err != nil {
		writeError(w, http.StatusBadGateway, "SCAN_FAILED", err.Error())
		return
	}
	writeJSON(w, result)
}

// handleTaskUpload 對已完成任務的產物發起純上傳（rclone）。
// 目標 remote 來自請求（前端上傳頁預設目標）；僅上傳、絕不重新下載。
func (s *Server) handleTaskUpload(w http.ResponseWriter, r *http.Request) {
	id, err := taskPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	var req struct {
		Remote string `json:"remote"`
		Path   string `json:"path"`
		// Folder 為雲端資料夾名；省略時用上傳頁設定，再省略則與本機
		// 下載產物資料夾同名（絕不自動生成任務號 / 日期目錄）。
		Folder string `json:"folder"`
		// KeepLocal 省略時預設 true：補上傳是對既有產物的再傳輸，
		// 不應因上傳成功就刪除使用者已下載的檔案。
		KeepLocal *bool `json:"keep_local"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	// 請求未帶 remote 時回退「上傳」頁保存的預設目標；一律正規化為 remote:path，
	// 避免純 remote 名被 rclone 當作本地路徑而導致上傳失敗。
	target := s.uploadTarget(r.Context(), req.Remote, req.Path)
	if target == "" {
		writeError(w, http.StatusBadRequest, "INVALID",
			"缺少 remote，且尚未設定預設上傳目標（請先於上傳頁保存 Remote）")
		return
	}

	svc := s.taskService()
	src, err := svc.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "任務不存在")
		return
	}
	if src.Status != "completed" && src.Status != "failed" && src.Status != "cancelled" {
		writeError(w, http.StatusConflict, "CONFLICT",
			fmt.Sprintf("來源任務狀態為 %s（僅完成/失敗/取消的任務可補上傳）", src.Status))
		return
	}

	keepLocal := true
	if req.KeepLocal != nil {
		keepLocal = *req.KeepLocal
	}
	folder := req.Folder
	if folder == "" {
		folder = s.settingString(r.Context(), settingDefaultFolder)
	}
	uploadTask, err := svc.CreateUpload(r.Context(), id, target, keepLocal, folder)
	if errors.Is(err, tasks.ErrDuplicate) {
		writeError(w, http.StatusConflict, "DUPLICATE", "相同產物與目標的上傳任務已存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, uploadTask)
}

// handleInspectForward 反查轉發副本的原始消息與其評論區。
// 反查成敗取決於原頻道可達性（chats 表命中 / 公開頻道）；鏈路結果
// （含不可達原因）以 200 返回，僅參數錯誤與無憑證為 4xx。
func (s *Server) handleInspectForward(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PeerRef    string   `json:"peer_ref"`
		MessageID  int64    `json:"message_id"`
		MediaKinds []string `json:"media_types"`
	}
	if err := readJSON(r, &req); err != nil || req.PeerRef == "" || req.MessageID <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 peer_ref 或 message_id")
		return
	}
	var kinds []telegram.MediaKind
	for _, k := range req.MediaKinds {
		parsed, perr := telegram.MediaKindFromString(k)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "INVALID", perr.Error())
			return
		}
		kinds = append(kinds, parsed...)
	}
	accID, mgr, err := s.telegramScanManager(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	svc := service.NewScanServiceForAccount(accID, mgr, s.db, s.log)
	result, err := svc.InspectForwarded(r.Context(), req.PeerRef, req.MessageID, kinds)
	if err != nil {
		writeError(w, http.StatusBadGateway, "INSPECT_FAILED", err.Error())
		return
	}
	writeJSON(w, result)
}
