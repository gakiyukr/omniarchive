package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/oidc"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// ── 依賴延遲構建：Telegram / 任務服務在收到請求時組裝（憑證缺失時報教學錯誤）──

// telegramManager 構建 MTProto 管理器（憑證：settings 優先，回退啟動配置）。
func (s *Server) telegramManager() (*telegram.Manager, error) {
	return s.telegramManagerFor(context.Background())
}

// taskService 回傳 Server 共用的任務服務（延遲建立，確保同一 Server 內
// 所有請求看到同一份 activeRuns 取消註冊表）。
func (s *Server) taskService() *tasks.Service {
	s.taskSvcMu.Lock()
	defer s.taskSvcMu.Unlock()
	if s.taskSvc == nil {
		s.taskSvc = tasks.NewService(s.db)
	}
	return s.taskSvc
}

// handleHealth 健康檢查（無需認證）。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "time": time.Now().UnixMilli()})
}

// ── 聊天 ──

func (s *Server) handleChatsList(w http.ResponseWriter, r *http.Request) {
	search := r.URL.Query().Get("search")
	kind := r.URL.Query().Get("kind")
	// ChatService 不需要 mgr（純資料庫查詢）
	svc := service.NewChatService(nil, s.db, s.log)
	chats, err := svc.List(r.Context(), search, kind)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if chats == nil {
		chats = []service.ChatRow{}
	}
	page, size, _ := paginate(r)
	total := len(chats)
	lo := (page - 1) * size
	if lo > total {
		lo = total
	}
	hi := lo + size
	if hi > total {
		hi = total
	}
	writePage(w, chats[lo:hi], total, page, size)
}

func (s *Server) handleChatsSync(w http.ResponseWriter, r *http.Request) {
	accID, mgr, err := s.telegramScanManager(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	svc := service.NewChatService(mgr, s.db, s.log)
	var n int
	if accID > 0 {
		// 主賬號卡片：access_hash 寫入該賬號 account_chats（不覆寫全域）
		n, err = svc.SyncForAccount(r.Context(), accID)
	} else {
		n, err = svc.Sync(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "SYNC_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"synced": n})
}

// ── 任務 ──

func (s *Server) handleTaskCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type       string  `json:"type"`
		PeerRef    string  `json:"peer_ref"`
		MessageIDs []int64 `json:"message_ids"`
		// Groups 支援混合 peer 的單一任務（如「訊息 + 評論區」）：
		// 每組 items 落各自的 peer，任務級 peer 取 peer_ref（主 peer）。
		Groups []struct {
			PeerRef    string  `json:"peer_ref"`
			MessageIDs []int64 `json:"message_ids"`
		} `json:"groups"`
		Config struct {
			TargetRemote string `json:"target_remote"`
			// AutoUpload 以指標區分「未指定」與「明確 false」：
			// 指定上傳目標卻未帶此欄位時，仍應進入上傳階段。
			AutoUpload *bool `json:"auto_upload"`
			// KeepLocal 省略時預設 true：上傳成功不應自動刪除使用者已下載的
			// 檔案，清理權交給「本地檔案」頁的顯式確認流程。
			KeepLocal        *bool    `json:"keep_local"`
			Extract          bool     `json:"extract"`
			PasswordMode     string   `json:"password_mode"`
			PasswordIDs      []int64  `json:"password_ids"`
			ManualPasswords  []string `json:"manual_passwords"`
			SaveToVault      bool     `json:"save_to_vault"`
			SaveLabel        string   `json:"save_label"`
			DestName         string   `json:"dest_name"`
			Stream           bool     `json:"stream"`
			SaveMetadata     bool     `json:"save_metadata"`
			ConflictPolicy   string   `json:"conflict_policy"`
			FilenameTemplate string   `json:"filename_template"`
			NodePolicy       string   `json:"node_policy"`
			TargetNodeID     string   `json:"target_node_id"`
			TargetTags       []string `json:"target_tags"`
			TargetAccountID  int64    `json:"target_account_id"`
		} `json:"config"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	taskType := tasks.TaskType(req.Type)
	if taskType == "" {
		taskType = tasks.TypeMediaDownload
	}
	switch taskType {
	case tasks.TypeMediaDownload, tasks.TypeArchive, tasks.TypeUpload, tasks.TypeTelegraph:
	default:
		writeError(w, http.StatusBadRequest, "INVALID",
			fmt.Sprintf("無效任務類型 %q（支援 media_download/archive/upload/telegraph）", req.Type))
		return
	}

	var groups []tasks.CreateGroup
	for _, g := range req.Groups {
		if strings.TrimSpace(g.PeerRef) == "" {
			writeError(w, http.StatusBadRequest, "INVALID", "groups 每組都需要 peer_ref")
			return
		}
		if len(g.MessageIDs) == 0 {
			writeError(w, http.StatusBadRequest, "INVALID", "groups 每組至少一個 message_id")
			return
		}
		groups = append(groups, tasks.CreateGroup{PeerRef: g.PeerRef, MessageIDs: g.MessageIDs})
	}

	// 上傳目標：請求未指定時套用「上傳頁」保存的預設目標（settings 表）。
	// 一律正規化為 remote:path，避免純 remote 名被 rclone 當作本地路徑。
	targetRemote, autoUpload := s.taskTarget(r.Context(), req.Config.TargetRemote, req.Config.AutoUpload)

	// 自動上傳必須有資料夾名：否則 uploadItem 會把檔案平鋪到目標根目錄，
	// 不同任務的同名檔案（如「1 (1).mp4」）還會互相覆蓋。資料夾名同時
	// 用於本機產物目錄，確保「本機 A 資料夾 → 雲端同名資料夾」。
	if autoUpload && strings.TrimSpace(req.Config.DestName) == "" {
		writeError(w, http.StatusBadRequest, "INVALID",
			"自動上傳請先填寫「保存資料夾名」：本機與雲端會使用同一個資料夾，避免檔案直接散落在目標根目錄")
		return
	}

	keepLocal := true
	if req.Config.KeepLocal != nil {
		keepLocal = *req.Config.KeepLocal
	}

	nodePolicy, targetNodeID, targetTags, err := s.validateNodeRouting(
		r.Context(), req.Config.NodePolicy, req.Config.TargetNodeID, req.Config.TargetTags)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if req.Config.TargetAccountID > 0 && s.accounts != nil {
		bound, berr := s.accounts.BoundNodeOf(r.Context(), req.Config.TargetAccountID)
		if berr != nil {
			writeError(w, http.StatusBadRequest, "INVALID", "指定的 Telegram 帳號不存在")
			return
		}
		if bound != "" {
			if nodePolicy == tasks.NodePolicyLocal || nodePolicy == tasks.NodePolicyTag ||
				(nodePolicy == tasks.NodePolicyPin && targetNodeID != "" && targetNodeID != bound) {
				writeError(w, http.StatusBadRequest, "INVALID",
					fmt.Sprintf("指定的 Telegram 帳號 #%d 已分配給節點 %s，無法在所選節點或標籤策略下執行", req.Config.TargetAccountID, bound))
				return
			}
			nodePolicy = tasks.NodePolicyPin
			targetNodeID = bound
			targetTags = nil
		} else {
			if nodePolicy == tasks.NodePolicyTag || (nodePolicy == tasks.NodePolicyPin && targetNodeID != "" && targetNodeID != "local") {
				writeError(w, http.StatusBadRequest, "INVALID",
					fmt.Sprintf("指定的 Telegram 帳號 #%d 歸屬中控本機，請先至「Telegram 帳號」頁將其分配給目標子節點", req.Config.TargetAccountID))
				return
			}
			// 歸屬中控本機的帳號：即使純中控模式開啟或選自動均衡，也明確收斂為中控本機執行，防止任務卡死於 pending
			nodePolicy = tasks.NodePolicyLocal
			targetNodeID = ""
			targetTags = nil
		}
	}

	pwCfg, err := s.prepareTaskPasswords(r.Context(), req.Config.PasswordMode, req.Config.PasswordIDs, req.Config.ManualPasswords, req.Config.SaveToVault, req.Config.SaveLabel, req.Config.DestName)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	svc := s.taskService()
	task, err := svc.Create(r.Context(), tasks.CreateParams{
		Type:       taskType,
		PeerRef:    req.PeerRef,
		MessageIDs: req.MessageIDs,
		Groups:     groups,
		Config: tasks.Config{
			TargetRemote:        targetRemote,
			AutoUpload:          autoUpload,
			KeepLocal:           keepLocal,
			Extract:             req.Config.Extract,
			PasswordMode:        pwCfg.mode,
			PasswordIDs:         pwCfg.ids,
			ManualPasswordsEnc:  pwCfg.manualEnc,
			ManualPasswordCount: pwCfg.manualCount,
			DestName:            req.Config.DestName,
			Stream:              req.Config.Stream,
			SaveMetadata:        req.Config.SaveMetadata,
			ConflictPolicy:      req.Config.ConflictPolicy,
			FilenameTemplate:    req.Config.FilenameTemplate,
			NodePolicy:          nodePolicy,
			TargetNodeID:        targetNodeID,
			TargetTags:          targetTags,
			TargetAccountID:     req.Config.TargetAccountID,
		},
	})
	if errors.Is(err, tasks.ErrDuplicate) {
		writeError(w, http.StatusConflict, "DUPLICATE", "相同內容的任務已存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	task.Config.ManualPasswordsEnc = ""
	writeJSON(w, task)
}

func (s *Server) handleTasksList(w http.ResponseWriter, r *http.Request) {
	svc := s.taskService()
	list, err := svc.List(r.Context(), r.URL.Query().Get("status"), r.URL.Query().Get("type"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if list == nil {
		list = []tasks.Task{}
	}
	page, size, _ := paginate(r)
	total := len(list)
	lo := (page - 1) * size
	if lo > total {
		lo = total
	}
	hi := lo + size
	if hi > total {
		hi = total
	}
	writePage(w, list[lo:hi], total, page, size)
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	id, err := taskPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	task, err := s.taskService().Get(r.Context(), id)
	if errors.Is(err, tasks.ErrNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "任務不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	task.Config.ManualPasswordsEnc = ""
	writeJSON(w, task)
}

func (s *Server) handleTaskItems(w http.ResponseWriter, r *http.Request) {
	id, err := taskPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	items, err := s.taskService().Items(r.Context(), id, r.URL.Query().Get("status"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if items == nil {
		items = []tasks.Item{}
	}
	writeJSON(w, map[string]any{"items": items})
}

// taskAction 共用任務動作（pause/resume/cancel/retry）；狀態衝突映射 409。
func (s *Server) taskAction(w http.ResponseWriter, r *http.Request, action func(context.Context, *tasks.Service, int64) error) {
	id, err := taskPathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	if err := action(r.Context(), s.taskService(), id); err != nil {
		if errors.Is(err, tasks.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "任務不存在")
			return
		}
		if errors.Is(err, tasks.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "task_id": id})
}

func (s *Server) handleTaskPause(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, func(ctx context.Context, svc *tasks.Service, id int64) error {
		return svc.Pause(ctx, id)
	})
}

func (s *Server) handleTaskResume(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, func(ctx context.Context, svc *tasks.Service, id int64) error {
		return svc.Resume(ctx, id)
	})
}

func (s *Server) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, func(ctx context.Context, svc *tasks.Service, id int64) error {
		return svc.Cancel(ctx, id)
	})
}

// handleTasksPurge 從資料庫徹底清除指定終態（completed / failed / cancelled）的歷史任務及關聯記錄，
// 並順帶清理其殘留的 .part 暫存目錄（不影響使用者保留的本機成品檔）。
func (s *Server) handleTasksPurge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Statuses []string `json:"statuses"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if len(req.Statuses) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "請指定要清除的任務狀態")
		return
	}
	statuses := make([]tasks.Status, 0, len(req.Statuses))
	for _, st := range req.Statuses {
		statuses = append(statuses, tasks.Status(strings.TrimSpace(st)))
	}
	res, err := s.taskService().PurgeByStatus(r.Context(), statuses)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	// 同步清理已刪除任務的暫存 .part 目錄，釋放殘留磁碟暫存
	if s.cfg != nil && strings.TrimSpace(s.cfg.Paths.Temp) != "" {
		for _, tid := range res.TaskIDs {
			_ = os.RemoveAll(filepath.Join(s.cfg.Paths.Temp, strconv.FormatInt(tid, 10)))
		}
	}
	writeJSON(w, map[string]any{
		"ok":               true,
		"deleted_tasks":    res.DeletedTasks,
		"deleted_items":    res.DeletedItems,
		"deleted_uploads":  res.DeletedUploads,
		"deleted_archives": res.DeletedArchives,
		"deleted_events":   res.DeletedEvents,
	})
}

type preparedPasswords struct {
	mode        string
	ids         []int64
	manualEnc   string
	manualCount int
}

// prepareTaskPasswords 統一處理手動輸入密碼（加密儲存、可選同步保存至密碼庫）與密碼庫勾選清單。
func (s *Server) prepareTaskPasswords(
	ctx context.Context,
	rawMode string,
	rawIDs []int64,
	manualList []string,
	saveToVault bool,
	saveLabel string,
	fallbackLabel string,
) (preparedPasswords, error) {
	seenID := make(map[int64]bool, len(rawIDs))
	ids := make([]int64, 0, len(rawIDs))
	for _, id := range rawIDs {
		if id <= 0 || seenID[id] {
			continue
		}
		seenID[id] = true
		ids = append(ids, id)
	}
	seenPass := make(map[string]bool, len(manualList))
	cleanedManual := make([]string, 0, len(manualList))
	for _, p := range manualList {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || seenPass[trimmed] {
			continue
		}
		seenPass[trimmed] = true
		cleanedManual = append(cleanedManual, trimmed)
	}

	if saveToVault && len(cleanedManual) > 0 {
		pwSvc := service.NewPasswordService(s.db, s.key, s.log)
		existing := map[string]bool{}
		if rows, err := pwSvc.List(ctx); err == nil {
			for _, row := range rows {
				if row.Password != "" {
					existing[row.Password] = true
				}
			}
		}
		baseLabel := strings.TrimSpace(saveLabel)
		if baseLabel == "" {
			baseLabel = strings.TrimSpace(fallbackLabel)
		}
		if baseLabel == "" {
			baseLabel = "手動新增密碼"
		}
		for i, pass := range cleanedManual {
			if existing[pass] {
				continue
			}
			lbl := baseLabel
			if len(cleanedManual) > 1 {
				lbl = fmt.Sprintf("%s #%d", baseLabel, i+1)
			}
			if _, err := pwSvc.Add(ctx, lbl, pass); err == nil {
				existing[pass] = true
			}
		}
	}

	enc, count, err := tasks.EncryptManualPasswords(s.key, cleanedManual)
	if err != nil {
		return preparedPasswords{}, fmt.Errorf("加密手動解壓密碼失敗: %w", err)
	}

	mode := strings.ToLower(strings.TrimSpace(rawMode))
	switch {
	case count > 0 && len(ids) > 0:
		mode = "mixed"
	case count > 0:
		mode = "manual"
	case len(ids) > 0:
		mode = "vault"
	case mode == "vault":
		// 使用者選了密碼庫但未勾選任何一條，視為不使用密碼
		mode = ""
	default:
		mode = ""
	}
	return preparedPasswords{
		mode:        mode,
		ids:         ids,
		manualEnc:   enc,
		manualCount: count,
	}, nil
}

func (s *Server) handleTaskRetry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UpdatePasswords bool     `json:"update_passwords"`
		PasswordMode    string   `json:"password_mode"`
		PasswordIDs     []int64  `json:"password_ids"`
		ManualPasswords []string `json:"manual_passwords"`
		SaveToVault     bool     `json:"save_to_vault"`
		SaveLabel       string   `json:"save_label"`
	}
	if r.Body != nil {
		err := readJSON(r, &req)
		if err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
			return
		}
	}
	s.taskAction(w, r, func(ctx context.Context, svc *tasks.Service, id int64) error {
		if !req.UpdatePasswords && len(req.ManualPasswords) == 0 && len(req.PasswordIDs) == 0 && strings.TrimSpace(req.PasswordMode) == "" {
			return svc.Retry(ctx, id)
		}
		fallbackLabel := fmt.Sprintf("任務 #%d", id)
		if t, gerr := svc.Get(ctx, id); gerr == nil && strings.TrimSpace(t.Config.DestName) != "" {
			fallbackLabel = t.Config.DestName
		}
		pwCfg, err := s.prepareTaskPasswords(ctx, req.PasswordMode, req.PasswordIDs, req.ManualPasswords, req.SaveToVault, req.SaveLabel, fallbackLabel)
		if err != nil {
			return err
		}
		return svc.RetryWithOptions(ctx, id, tasks.RetryOptions{
			UpdatePasswords:     true,
			PasswordMode:        pwCfg.mode,
			PasswordIDs:         pwCfg.ids,
			ManualPasswordsEnc:  pwCfg.manualEnc,
			ManualPasswordCount: pwCfg.manualCount,
		})
	})
}

// ── 統計（Dashboard）──

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	count := func(query string, args ...any) int {
		var n int
		_ = s.db.QueryRowContext(r.Context(), query, args...).Scan(&n)
		return n
	}
	stats := map[string]any{
		"tasks_total":     count("SELECT COUNT(*) FROM tasks"),
		"tasks_pending":   count("SELECT COUNT(*) FROM tasks WHERE status='pending'"),
		"tasks_active":    count("SELECT COUNT(*) FROM tasks WHERE status IN ('scanning','downloading','extracting','uploading')"),
		"tasks_completed": count("SELECT COUNT(*) FROM tasks WHERE status IN ('completed','cancelled')"),
		"tasks_cancelled": count("SELECT COUNT(*) FROM tasks WHERE status='cancelled'"),
		"tasks_failed":    count("SELECT COUNT(*) FROM tasks WHERE status='failed'"),
		"tasks_paused":    count("SELECT COUNT(*) FROM tasks WHERE status='paused'"),
		"chats":           count("SELECT COUNT(*) FROM chats"),
		"messages":        count("SELECT COUNT(*) FROM messages"),
		"files":           count("SELECT COUNT(*) FROM files"),
		"files_uploaded":  count("SELECT COUNT(*) FROM files WHERE upload_status='uploaded'"),
		"session": count("SELECT COUNT(*) FROM accounts WHERE enabled = 1") > 0 ||
			func() bool { _, err := os.Stat(s.cfg.Paths.Session); return err == nil }(),
	}
	// 當前上傳/下載速度：取最近 uploads 記錄的速度
	var speed float64
	_ = s.db.QueryRowContext(r.Context(),
		"SELECT COALESCE(MAX(speed_bps),0) FROM uploads WHERE updated_at > ?",
		time.Now().Add(-10*time.Second).UnixMilli()).Scan(&speed)
	stats["upload_speed_bps"] = speed
	// 磁碟可用空間
	if free, err := tasks.FreeSpace(s.cfg.Storage.DataDir); err == nil {
		stats["disk_free_bytes"] = free
	}
	writeJSON(w, stats)
}

// ── Archives / 密碼庫 ──

func (s *Server) handleArchivesList(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	page, size, offset := paginate(r)
	rows, err := s.db.QueryContext(r.Context(), `SELECT
		e.id, e.task_item_id, COALESCE(e.archive_format,''), e.status,
		COALESCE(e.password_id,0), COALESCE(e.extracted_dir,''),
		COALESCE(e.file_count,0), COALESCE(e.total_size,0), COALESCE(e.error,''), e.created_at
		FROM extractions e
		WHERE (? = '' OR e.status = ?)
		ORDER BY e.id DESC LIMIT ? OFFSET ?`, status, status, size, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	defer rows.Close()

	items := []map[string]any{}
	for rows.Next() {
		var (
			id, itemID, pwID, fileCount, totalSize, createdAt int64
			format, statusStr, dir, errMsg                    string
		)
		if err := rows.Scan(&id, &itemID, &format, &statusStr, &pwID, &dir,
			&fileCount, &totalSize, &errMsg, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		errCode := ""
		if errMsg != "" {
			errCode = string(errcode.ClassifyMessage(errMsg, "extract"))
		}
		items = append(items, map[string]any{
			"id": id, "task_item_id": itemID, "archive_format": format,
			"status": statusStr, "password_id": pwID, "extracted_dir": dir,
			"file_count": fileCount, "total_size": totalSize,
			"error": errMsg, "error_code": errCode, "created_at": createdAt,
		})
	}
	writePage(w, items, s.countRows(r,
		"SELECT COUNT(*) FROM extractions WHERE (? = '' OR status = ?)", status, status), page, size)
}

// handleArchivesDelete 刪除單筆壓縮包解壓歷史記錄（僅刪除資料庫紀錄，不觸碰磁碟檔案）。
func (s *Server) handleArchivesDelete(w http.ResponseWriter, r *http.Request) {
	var id int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &id); err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效解壓記錄 ID")
		return
	}
	res, err := s.db.ExecContext(r.Context(), "DELETE FROM extractions WHERE id = ?", id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "解壓記錄不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleArchivesPurge 批量清除壓縮包解壓歷史記錄（mode: "failed" 清除失敗與密碼錯誤；"all" 清空全部）。
func (s *Server) handleArchivesPurge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	var (
		res sql.Result
		err error
	)
	switch mode {
	case "failed":
		res, err = s.db.ExecContext(r.Context(),
			"DELETE FROM extractions WHERE status IN ('failed', 'wrong_password')")
	case "all":
		res, err = s.db.ExecContext(r.Context(), "DELETE FROM extractions")
	default:
		writeError(w, http.StatusBadRequest, "INVALID", "不支援的清除模式，僅允許 failed 或 all")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	deleted, _ := res.RowsAffected()
	if deleted > 0 {
		_, _ = s.db.ExecContext(r.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	writeJSON(w, map[string]any{"ok": true, "deleted": deleted})
}

func (s *Server) handlePasswordsList(w http.ResponseWriter, r *http.Request) {
	svc := service.NewPasswordService(s.db, s.key, s.log)
	list, err := svc.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"items": list})
}

func (s *Server) handlePasswordsAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label    string `json:"label"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	svc := service.NewPasswordService(s.db, s.key, s.log)
	id, err := svc.Add(r.Context(), req.Label, req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": id})
}

func (s *Server) handlePasswordsDelete(w http.ResponseWriter, r *http.Request) {
	var id int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &id); err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效密碼 ID")
		return
	}
	svc := service.NewPasswordService(s.db, s.key, s.log)
	if err := svc.Delete(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "密碼記錄不存在")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// ── Uploads ──

func (s *Server) handleUploadsList(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	page, size, offset := paginate(r)
	rows, err := s.db.QueryContext(r.Context(), `SELECT
		id, task_id, COALESCE(task_item_id,0), remote_name, remote_path, status,
		COALESCE(bytes_total,0), COALESCE(bytes_done,0), COALESCE(speed_bps,0),
		COALESCE(error,''), COALESCE(error_code,''), attempts, created_at
		FROM uploads
		WHERE (? = '' OR status = ?)
		ORDER BY id DESC LIMIT ? OFFSET ?`, status, status, size, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	defer rows.Close()

	items := []map[string]any{}
	for rows.Next() {
		var (
			id, taskID, itemID, total, done, attempts, createdAt int64
			speed                                                float64
			remoteName, remotePath, upStatus, errMsg, errCode    string
		)
		if err := rows.Scan(&id, &taskID, &itemID, &remoteName, &remotePath, &upStatus,
			&total, &done, &speed, &errMsg, &errCode, &attempts, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		if errMsg != "" && errCode == "" {
			errCode = string(errcode.ClassifyMessage(errMsg, "upload"))
		}
		items = append(items, map[string]any{
			"id": id, "task_id": taskID, "task_item_id": itemID,
			"remote_name": remoteName, "remote_path": remotePath, "status": upStatus,
			"bytes_total": total, "bytes_done": done, "speed_bps": speed,
			"error": errMsg, "error_code": errCode, "attempts": attempts, "created_at": createdAt,
		})
	}
	writePage(w, items, s.countRows(r,
		"SELECT COUNT(*) FROM uploads WHERE (? = '' OR status = ?)", status, status), page, size)
}

func (s *Server) handleUploadRetry(w http.ResponseWriter, r *http.Request) {
	var uploadID int64
	if _, err := fmt.Sscanf(r.PathValue("id"), "%d", &uploadID); err != nil || uploadID <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效上傳記錄 ID")
		return
	}
	// 只重試使用者點的這一筆上傳，不重跑任務內其他失敗項。
	svc := s.taskService()
	if err := svc.RetryUploadItem(r.Context(), uploadID); err != nil {
		switch {
		case errors.Is(err, tasks.ErrNotFound):
			writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		case errors.Is(err, tasks.ErrInvalidTransition):
			writeError(w, http.StatusConflict, "CONFLICT", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		}
		return
	}
	var taskID int64
	_ = s.db.QueryRowContext(r.Context(),
		"SELECT task_id FROM uploads WHERE id = ?", uploadID).Scan(&taskID)
	writeJSON(w, map[string]any{"ok": true, "task_id": taskID})
}

// ── Settings ──

// settings 表鍵名常數（與 Web「設定 / 上傳」頁送出的 key 一致）。
const (
	settingDefaultRemote     = "upload.default_remote"
	settingDefaultRemotePath = "upload.default_remote_path"
	settingDefaultFolder     = "upload.default_folder"
)

// settingString 讀取 settings 表的 JSON 值並還原為字串。
// PUT 以 json.RawMessage 原樣落庫：字串值帶引號、數字值不帶，兩者都要能讀回。
func (s *Server) settingString(ctx context.Context, key string) string {
	var raw string
	if err := s.db.QueryRowContext(ctx,
		"SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
		return ""
	}
	var v string
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		return v
	}
	return strings.Trim(raw, `"`)
}

func (s *Server) settingInt(ctx context.Context, key string, fallback int) int {
	if v := s.settingString(ctx, key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func (s *Server) settingInt64(ctx context.Context, key string, fallback int64) int64 {
	if v := s.settingString(ctx, key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

// defaultUploadTarget 回傳上傳頁保存的預設 Remote 與遠端路徑（可能皆為空）。
func (s *Server) defaultUploadTarget(ctx context.Context) (string, string) {
	return s.settingString(ctx, settingDefaultRemote),
		s.settingString(ctx, settingDefaultRemotePath)
}

// normalizeRemoteTarget 將「Remote 名 + 遠端路徑」或既有「remote:path」
// 正規化為 rclone 目標；非空回傳值必定含冒號（upload.Client 據此判別遠端）。
func normalizeRemoteTarget(remote, path string) string {
	r := strings.TrimSuffix(strings.TrimSpace(remote), "/")
	if r == "" {
		return ""
	}
	p := strings.Trim(strings.TrimSpace(path), "/")
	if strings.Contains(r, ":") {
		if !strings.HasSuffix(r, ":") {
			return r // 已含完整路徑，原樣保留
		}
		return r + p
	}
	return r + ":" + p
}

// taskTarget 解析任務的上傳目標：顯式指定優先，否則套用上傳頁預設，
// 並決定是否自動進入上傳階段。autoUpload 為 nil 表示請求未指定該欄位。
//
// 預設目標僅在「請求未指定 auto_upload」時隱含啟用自動上傳；
// 明確 false 表示使用者選擇不上傳，不得覆蓋（此時清掉預設目標，
// 避免任務 config 殘留 target_remote 造成 UI 誤解）。
func (s *Server) taskTarget(ctx context.Context, explicit string, autoUpload *bool) (string, bool) {
	auto := autoUpload != nil && *autoUpload
	target := strings.TrimSpace(explicit)
	if target == "" {
		r, p := s.defaultUploadTarget(ctx)
		target = normalizeRemoteTarget(r, p)
		switch {
		case target == "":
			// 無預設目標：不上傳（auto 保持請求值）
		case autoUpload == nil:
			auto = true // 未指定 → 隱含套用預設並自動上傳
		case !*autoUpload:
			target = "" // 明確不上傳：清掉預設目標
		}
		return target, auto
	}
	target = normalizeRemoteTarget(target, "")
	if autoUpload == nil {
		auto = true
	}
	return target, auto
}

// uploadTarget 解析「補上傳」端點的目標：請求未帶 remote 時回退上傳頁預設。
func (s *Server) uploadTarget(ctx context.Context, remote, path string) string {
	if strings.TrimSpace(remote) == "" {
		r, p := s.defaultUploadTarget(ctx)
		return normalizeRemoteTarget(r, p)
	}
	return normalizeRemoteTarget(remote, path)
}

// settingsData 為運行時設置視圖（敏感欄位脫敏；架構 §7.2）。
type settingsData struct {
	Upload struct {
		RclonePath        string `json:"rclone_path"`
		ConfigMode        string `json:"config_mode"`
		Transfers         int    `json:"transfers"`
		BWLimit           string `json:"bwlimit"`
		DefaultRemote     string `json:"default_remote"`
		DefaultRemotePath string `json:"default_remote_path"`
		DefaultFolder     string `json:"default_folder"`
	} `json:"upload"`
	Extract struct {
		SevenZipPath   string `json:"sevenzip_path"`
		MaxExtractSize int64  `json:"max_extract_size"`
		MaxFileCount   int    `json:"max_file_count"`
	} `json:"extract"`
	Limits struct {
		DownloadWorkers     int   `json:"download_workers"`
		MinFreeSpaceMB      int64 `json:"min_free_space_mb"`
		EventsRetentionDays int   `json:"events_retention_days"`
	} `json:"limits"`
	Telegram struct {
		// 以 CredentialStore（settings 優先）為準，與 Telegram 頁顯示一致
		CredentialsSet bool `json:"credentials_set"`
	} `json:"telegram"`
	// Auth 只暴露所有者信箱、owner_sub 鎖定狀態與 OIDC 設定（secret 僅回報是否已設定）。
	Auth struct {
		OwnerEmail           string         `json:"owner_email"`
		RequireEmailVerified bool           `json:"require_email_verified"`
		OwnerSubLocked       bool           `json:"owner_sub_locked"`
		OwnerSubPrefix       string         `json:"owner_sub_prefix"`
		OIDC                 oidcStatusView `json:"oidc"`
	} `json:"auth"`
	Archive struct {
		SaveMetadata     bool   `json:"save_metadata"`
		FilenameTemplate string `json:"filename_template"`
		ConflictPolicy   string `json:"conflict_policy"`
	} `json:"archive"`
	Relay struct {
		ChannelID    string `json:"channel_id"`
		MinSizeMB    int64  `json:"min_size_mb"`
		KeepMessages bool   `json:"keep_messages"`
	} `json:"relay"`
	External struct {
		YtdlpPath              string                `json:"ytdlp_path"`
		YtdlpProxies           string                `json:"ytdlp_proxies"`
		Aria2RPCURL            string                `json:"aria2_rpc_url"`
		Aria2HasSec            bool                  `json:"aria2_has_secret"`
		Aria2Managed           bool                  `json:"aria2_managed"`
		Proxies                []external.ProxyEntry `json:"proxies"`
		Proxy                  string                `json:"proxy"`
		ProxyDownload          bool                  `json:"proxy_download"`
		MediaFireProxy         string                `json:"mediafire_proxy"`
		MediaFireProxyDownload bool                  `json:"mediafire_proxy_download"`
		// MediaFire 以瀏覽器下載的設定（對應 mediafire.* 設定鍵）
		MediaFireEngine         string `json:"mediafire_engine"`
		MediaFireChromeMode     string `json:"mediafire_chrome_mode"`
		MediaFireChromePath     string `json:"mediafire_chrome_path"`
		MediaFireBrowserTimeout int    `json:"mediafire_browser_timeout_sec"`
		MediaFireHeadless       bool   `json:"mediafire_chrome_headless"`
	} `json:"external"`
}

// settingsView 以啟動配置為預設，再以 settings 表的熱更新值覆蓋。
// 過去 GET 只读啟動配置，導致「上傳頁保存的預設目標」與設定頁修改的值
// 存得進去卻讀不回來（UI 顯示未保存、補上傳讀不到目標）。
func (s *Server) settingsView(r *http.Request) settingsData {
	ctx := r.Context()
	var v settingsData
	v.Upload.RclonePath = s.cfg.Upload.RclonePath
	v.Upload.ConfigMode = s.cfg.Upload.ConfigMode
	v.Upload.Transfers = s.cfg.Upload.Transfers
	v.Upload.BWLimit = s.cfg.Upload.BWLimit
	v.Extract.SevenZipPath = s.cfg.Extract.SevenZipPath
	v.Extract.MaxExtractSize = s.cfg.Extract.MaxExtractSize
	v.Extract.MaxFileCount = s.cfg.Extract.MaxFileCount
	v.Limits.DownloadWorkers = s.cfg.Limits.DownloadWorkers
	v.Limits.MinFreeSpaceMB = s.cfg.Limits.MinFreeSpaceMB
	v.Limits.EventsRetentionDays = s.cfg.Limits.EventsRetentionDays

	if x := s.settingString(ctx, "upload.rclone_path"); x != "" {
		v.Upload.RclonePath = x
	}
	if x := s.settingString(ctx, "upload.config_mode"); x != "" {
		v.Upload.ConfigMode = x
	}
	v.Upload.Transfers = s.settingInt(ctx, "upload.transfers", v.Upload.Transfers)
	// upload.bwlimit 明確存過空字串 "" 代表使用者清空限速，不回退 YAML 預設值
	var bwRaw string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'upload.bwlimit'").Scan(&bwRaw); err == nil {
		var bw string
		if json.Unmarshal([]byte(bwRaw), &bw) == nil {
			v.Upload.BWLimit = bw
		} else {
			v.Upload.BWLimit = bwRaw
		}
	}
	v.Upload.DefaultRemote, v.Upload.DefaultRemotePath = s.defaultUploadTarget(ctx)
	v.Upload.DefaultFolder = s.settingString(ctx, settingDefaultFolder)

	if x := s.settingString(ctx, "extract.sevenzip_path"); x != "" {
		v.Extract.SevenZipPath = x
	}
	v.Extract.MaxExtractSize = s.settingInt64(ctx, "extract.max_extract_size", v.Extract.MaxExtractSize)
	v.Extract.MaxFileCount = s.settingInt(ctx, "extract.max_file_count", v.Extract.MaxFileCount)
	v.Limits.DownloadWorkers = s.settingInt(ctx, "limits.download_workers", v.Limits.DownloadWorkers)
	v.Limits.MinFreeSpaceMB = s.settingInt64(ctx, "limits.min_free_space_mb", v.Limits.MinFreeSpaceMB)
	v.Limits.EventsRetentionDays = s.settingInt(ctx, "limits.events_retention_days", v.Limits.EventsRetentionDays)

	v.Telegram.CredentialsSet = s.credStore.CredentialsSet(ctx)
	oidcCfg := s.oidcConfig(ctx)
	v.Auth.OwnerEmail = oidcCfg.OwnerEmail
	v.Auth.RequireEmailVerified = oidcCfg.RequireEmailVerified
	v.Auth.OIDC = s.oidcViewFor(ctx, oidcCfg)
	if sub := strings.TrimSpace(s.settingString(ctx, oidc.SettingOwnerSub)); sub != "" {
		v.Auth.OwnerSubLocked = true
		if r := []rune(sub); len(r) > 8 {
			v.Auth.OwnerSubPrefix = string(r[:8])
		} else {
			v.Auth.OwnerSubPrefix = sub
		}
	}
	v.Archive.SaveMetadata = strings.EqualFold(s.settingString(ctx, "archive.save_metadata"), "true")
	v.Archive.FilenameTemplate = s.settingString(ctx, "archive.filename_template")
	v.Archive.ConflictPolicy = s.settingString(ctx, "archive.conflict_policy")
	if v.Archive.ConflictPolicy == "" {
		v.Archive.ConflictPolicy = "rename"
	}
	v.Relay.ChannelID = s.settingString(ctx, "relay.channel_id")
	v.Relay.MinSizeMB = s.settingInt64(ctx, "relay.min_size_mb", 50)
	v.Relay.KeepMessages = strings.EqualFold(s.settingString(ctx, "relay.keep_messages"), "true")
	v.External.YtdlpPath = s.settingString(ctx, "ytdlp.path")
	if v.External.YtdlpPath == "" {
		v.External.YtdlpPath = "yt-dlp"
	}
	v.External.YtdlpProxies = s.settingString(ctx, "ytdlp.proxies")
	v.External.Aria2RPCURL = s.settingString(ctx, "aria2.rpc_url")
	v.External.Aria2HasSec = s.settingString(ctx, "aria2.secret_enc") != "" || s.settingString(ctx, "aria2.secret") != ""
	v.External.Aria2Managed = strings.EqualFold(s.settingString(ctx, "aria2.managed"), "true")
	extProxies := s.externalProxyEntries(ctx)
	extProxy := ""
	if len(extProxies) > 0 {
		extProxy = extProxies[0].URL
	}
	_, extProxyDownload := s.externalProxyConfig(ctx)
	v.External.Proxies = extProxies
	v.External.Proxy = extProxy
	v.External.ProxyDownload = extProxyDownload
	v.External.MediaFireProxy = extProxy
	v.External.MediaFireProxyDownload = extProxyDownload
	mfSettings := s.mediaFireSettings(ctx)
	v.External.MediaFireEngine = mfSettings.Engine
	v.External.MediaFireChromeMode = mfSettings.ChromeMode
	v.External.MediaFireChromePath = mfSettings.ExecPath
	v.External.MediaFireBrowserTimeout = int(mfSettings.ReadyTimeout / time.Second)
	v.External.MediaFireHeadless = mfSettings.Headless
	return v
}

// externalProxyEntries 讀取已命名的外部下載出口代理清單（向下相容舊單一 external.proxy / mediafire.proxy 鍵）。
func (s *Server) externalProxyEntries(ctx context.Context) []external.ProxyEntry {
	var rawList string
	_ = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'external.proxies'").Scan(&rawList)
	legacy := strings.TrimSpace(s.settingString(ctx, "external.proxy"))
	if legacy == "" {
		legacy = strings.TrimSpace(s.settingString(ctx, "mediafire.proxy"))
	}
	return external.ParseProxyListJSON(rawList, legacy)
}

// externalProxyConfig 讀取通用外部下載代理設定（供相容舊介面查詢）。
func (s *Server) externalProxyConfig(ctx context.Context) (string, bool) {
	entries := s.externalProxyEntries(ctx)
	proxyURL := ""
	if len(entries) > 0 {
		proxyURL = entries[0].URL
	}
	var proxyDownload bool
	if v := strings.TrimSpace(s.settingString(ctx, "external.proxy_download")); v != "" {
		proxyDownload = strings.EqualFold(v, "true")
	} else {
		proxyDownload = strings.EqualFold(strings.TrimSpace(s.settingString(ctx, "mediafire.proxy_download")), "true")
	}
	return proxyURL, proxyDownload
}

// resolveProxyForMode 依呼叫方指定的本次代理模式（direct / resolve_only / all）與 proxyID 回傳應使用的代理位址。
// 若明確指定 proxyID 卻在代理清單找不到，回傳錯誤以避免靜默退回其他節點或暴露本機 IP。
func (s *Server) resolveProxyForMode(ctx context.Context, mode, proxyID string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case tasks.ProxyModeResolveOnly, tasks.ProxyModeAll:
		entries := s.externalProxyEntries(ctx)
		id := strings.TrimSpace(proxyID)
		entry, ok := external.ResolveProxyEntry(entries, id)
		if !ok {
			if id != "" {
				return "", fmt.Errorf("指定的外部代理（%s）不存在或已刪除", id)
			}
			return "", nil
		}
		return entry.URL, nil
	default:
		return "", nil
	}
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, s.settingsView(r))
}

// handleSettingsProxyTest 透過 api.ip.sb/geoip 測試單一外部下載代理（或空值測本機直連），回傳延遲、IP 與 ASN 資訊。
func (s *Server) handleSettingsProxyTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	targetURL := strings.TrimSpace(req.URL)
	if id := strings.TrimSpace(req.ID); id != "" {
		entries := s.externalProxyEntries(r.Context())
		entry, ok := external.ResolveProxyEntry(entries, id)
		if !ok {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "指定的外部代理不存在")
			return
		}
		targetURL = entry.URL
	}
	if err := external.ValidateProxyURL(targetURL); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	tctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res := external.TestProxyViaIPSB(tctx, targetURL, "", false)
	if !res.OK && res.Error != "" && res.ErrorCode == "" {
		res.ErrorCode = string(errcode.ClassifyMessage(res.Error, "net"))
	}
	writeJSON(w, res)
}

// MediaFire 以瀏覽器下載的設定鍵。
const (
	keyMediaFireEngine       = "mediafire.engine"
	keyMediaFireChromeMode   = "mediafire.chrome_mode"
	keyMediaFireChromePath   = "mediafire.chrome_path"
	keyMediaFireReadyTimeout = "mediafire.browser_timeout_sec"
	keyMediaFireHeadless     = "mediafire.chrome_headless"
)

// mediaFireSettings 讀取 MediaFire 以下載引擎為主的執行期設定。
func (s *Server) mediaFireSettings(ctx context.Context) external.MediaFireBrowserSettings {
	return external.ParseMediaFireBrowserSettings(
		s.settingString(ctx, keyMediaFireEngine),
		s.settingString(ctx, keyMediaFireChromeMode),
		s.settingString(ctx, keyMediaFireChromePath),
		s.settingInt(ctx, keyMediaFireReadyTimeout, 0),
		s.settingString(ctx, keyMediaFireHeadless),
	)
}

// handleSettingsBrowserTest 啟動 Chrome 並以瀏覽器查詢網路出口，供設定頁確認執行檔、代理與代理認證皆可用。
// path 可帶入尚未保存的 Chrome 路徑；proxy_id 指定這次測試使用的代理清單項目，省略時為直連。
func (s *Server) handleSettingsBrowserTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		ProxyID string `json:"proxy_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	settings := s.mediaFireSettings(r.Context())
	if path := strings.TrimSpace(req.Path); path != "" {
		settings.ExecPath = path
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
	if err := external.ValidateProxyURL(proxyURL); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	tctx, cancel := context.WithTimeout(r.Context(), settings.ReadyTimeout+external.MediaFireBrowserStartupGrace)
	defer cancel()
	res := external.ProbeChrome(tctx, settings.BrowserOptions(proxyURL, s.cfg.Paths.Temp), external.ChromeExitProbeURL)
	if proxyURL != "" {
		res.Error = strings.ReplaceAll(res.Error, proxyURL, external.RedactProxyURL(proxyURL))
	}
	if !res.OK && res.Error != "" && res.ErrorCode == "" {
		res.ErrorCode = string(errcode.ClassifyMessage(res.Error, "external"))
	}
	writeJSON(w, res)
}

func (s *Server) chromeInstaller() *external.ChromeInstaller {
	s.browserInstallerMu.Lock()
	defer s.browserInstallerMu.Unlock()
	if s.browserInstaller == nil {
		s.browserInstaller = external.NewChromeInstaller()
	}
	return s.browserInstaller
}

func (s *Server) chromeDataDir() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.Storage.DataDir) != "" {
		return s.cfg.Storage.DataDir
	}
	if s.cfg != nil && strings.TrimSpace(s.cfg.Paths.Temp) != "" {
		return filepath.Dir(s.cfg.Paths.Temp)
	}
	return os.TempDir()
}

// handleSettingsBrowserStatus 回報目前 Chrome 偵測狀態、程式託管安裝資訊、缺漏共享庫與安裝進度。
func (s *Server) handleSettingsBrowserStatus(w http.ResponseWriter, r *http.Request) {
	configured := strings.TrimSpace(s.settingString(r.Context(), keyMediaFireChromePath))
	view := external.InspectChromeEnvironment(r.Context(), s.chromeDataDir(), configured, s.chromeInstaller().Status())
	writeJSON(w, view)
}

// handleSettingsBrowserInstall 啟動背景一鍵下載安裝 Chrome for Testing，完成後自動寫入設定並啟用 Chrome 引擎。
func (s *Server) handleSettingsBrowserInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Variant       string `json:"variant"`
		ProxyID       string `json:"proxy_id"`
		AutoConfigure *bool  `json:"auto_configure"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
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
	autoConfigure := true
	if req.AutoConfigure != nil {
		autoConfigure = *req.AutoConfigure
	}

	state, err := s.chromeInstaller().Start(external.ChromeInstallRequest{
		DataDir:       s.chromeDataDir(),
		Variant:       req.Variant,
		ProxyURL:      proxyURL,
		AutoConfigure: autoConfigure,
		OnConfigured: func(ctx context.Context, execPath string, info external.ManagedChromeInfo) error {
			return s.applyInstalledChromeSettings(ctx, execPath, info)
		},
	})
	if errors.Is(err, external.ErrChromeInstallInProgress) {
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

// applyInstalledChromeSettings 將一鍵安裝完成的 Chrome 路徑與引擎設定寫入 SQLite settings 表（即時生效免重啟）。
func (s *Server) applyInstalledChromeSettings(ctx context.Context, execPath string, info external.ManagedChromeInfo) error {
	pathJSON, err := json.Marshal(strings.TrimSpace(execPath))
	if err != nil {
		return err
	}
	engineJSON, _ := json.Marshal(external.MediaFireEngineChrome)
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			keyMediaFireChromePath, string(pathJSON), now); err != nil {
			return err
		}
		// 若尚未設定引擎或原為 http，自動切回 chrome 讓安裝完成即可使用
		var rawEngine string
		_ = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, keyMediaFireEngine).Scan(&rawEngine)
		var curEngine string
		_ = json.Unmarshal([]byte(rawEngine), &curEngine)
		if curEngine == "" || strings.EqualFold(strings.TrimSpace(curEngine), external.MediaFireEngineHTTP) {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				keyMediaFireEngine, string(engineJSON), now); err != nil {
				return err
			}
		}
		evPayload, _ := json.Marshal(map[string]any{
			"action":   "install",
			"variant":  info.Variant,
			"version":  info.Version,
			"platform": info.Platform,
			"path":     execPath,
		})
		_, _ = tx.ExecContext(ctx,
			`INSERT INTO events (ts, level, type, payload) VALUES (?, 'info', 'chrome_install', ?)`,
			now, string(evPayload))
		return nil
	})
}

// handleSettingsBrowserInstallCancel 取消進行中的 Chrome 背景安裝作業。
func (s *Server) handleSettingsBrowserInstallCancel(w http.ResponseWriter, r *http.Request) {
	cancelled := s.chromeInstaller().Cancel()
	writeJSON(w, map[string]any{
		"ok":        true,
		"cancelled": cancelled,
		"install":   s.chromeInstaller().Status(),
	})
}

// handleSettingsBrowserManagedDelete 移除程式託管於 <data_dir>/chrome 的瀏覽器安裝，並清理指向該目錄的設定路徑。
func (s *Server) handleSettingsBrowserManagedDelete(w http.ResponseWriter, r *http.Request) {
	if s.chromeInstaller().IsRunning() {
		writeError(w, http.StatusConflict, "IN_PROGRESS", "Chrome 正在安裝中，請先取消或等待完成後再移除")
		return
	}
	dataDir := s.chromeDataDir()
	managedRoot := filepath.Clean(external.ChromeManagedDir(dataDir))
	if err := external.RemoveManagedChrome(dataDir); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "移除託管 Chrome 失敗："+err.Error())
		return
	}
	configured := strings.TrimSpace(s.settingString(r.Context(), keyMediaFireChromePath))
	if configured != "" {
		cleanCfg := filepath.Clean(configured)
		if cleanCfg == managedRoot || strings.HasPrefix(cleanCfg, managedRoot+string(filepath.Separator)) {
			emptyJSON, _ := json.Marshal("")
			_, _ = s.db.ExecContext(r.Context(),
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				keyMediaFireChromePath, string(emptyJSON), time.Now().UnixMilli())
		}
	}
	configuredAfter := strings.TrimSpace(s.settingString(r.Context(), keyMediaFireChromePath))
	view := external.InspectChromeEnvironment(r.Context(), dataDir, configuredAfter, s.chromeInstaller().Status())
	writeJSON(w, view)
}

func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	// 運行時設置以 settings 表熱更新（YAML 僅啟動引導；架構 §2 決策 2）
	var req map[string]json.RawMessage
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if len(req) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "未提供任何設定項目")
		return
	}
	validated := make(map[string]string, len(req))
	for key, raw := range req {
		norm, err := validateSettingEntry(key, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "INVALID", err.Error())
			return
		}
		validated[key] = norm
	}

	now := time.Now().UnixMilli()
	err := s.db.WithTx(func(tx *sql.Tx) error {
		for key, val := range validated {
			// aria2.secret 須以 AES-256-GCM 加密存於 aria2.secret_enc，禁止明文落庫
			if key == "aria2.secret" {
				var plain string
				_ = json.Unmarshal([]byte(val), &plain)
				if _, err := tx.ExecContext(r.Context(), `DELETE FROM settings WHERE key = 'aria2.secret'`); err != nil {
					return err
				}
				if strings.TrimSpace(plain) == "" {
					if _, err := tx.ExecContext(r.Context(), `DELETE FROM settings WHERE key = 'aria2.secret_enc'`); err != nil {
						return err
					}
					continue
				}
				encB64, err := crypt.EncryptBase64(s.key, []byte(plain))
				if err != nil {
					return err
				}
				encJSON, err := json.Marshal(encB64)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(r.Context(),
					`INSERT INTO settings (key, value, updated_at) VALUES ('aria2.secret_enc', ?, ?)
					 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
					string(encJSON), now); err != nil {
					return err
				}
				continue
			}
			if key == "external.proxies" {
				if _, err := tx.ExecContext(r.Context(), `DELETE FROM settings WHERE key IN ('external.proxy', 'mediafire.proxy')`); err != nil {
					return err
				}
			}
			if key == "external.proxy" {
				if _, err := tx.ExecContext(r.Context(), `DELETE FROM settings WHERE key = 'mediafire.proxy'`); err != nil {
					return err
				}
			}
			if key == "external.proxy_download" {
				if _, err := tx.ExecContext(r.Context(), `DELETE FROM settings WHERE key = 'mediafire.proxy_download'`); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(r.Context(),
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				key, val, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "寫入設置失敗")
		return
	}
	writeJSON(w, s.settingsView(r))
}

// validateSettingEntry 校驗 PUT /api/settings 的鍵白名單與數值型別／範圍，
// 防止任意覆寫內部敏感設定（如加密憑證）或寫入非法數值。
func validateSettingEntry(key string, raw json.RawMessage) (string, error) {
	decodeString := func(allowEmpty bool) (string, error) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return "", fmt.Errorf("設定項 %q 不可包含控制字元", key)
		}
		v = strings.TrimSpace(v)
		if !allowEmpty && v == "" {
			return "", fmt.Errorf("設定項 %q 不可為空", key)
		}
		b, err := json.Marshal(v)
		return string(b), err
	}
	decodeInt64 := func(minVal, maxVal int64) (string, error) {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為整數", key)
		}
		if v < minVal || (maxVal > 0 && v > maxVal) {
			if maxVal > 0 {
				return "", fmt.Errorf("設定項 %q 超出允許範圍（%d–%d）", key, minVal, maxVal)
			}
			return "", fmt.Errorf("設定項 %q 不可小於 %d", key, minVal)
		}
		b, err := json.Marshal(v)
		return string(b), err
	}

	switch key {
	case "upload.config_mode":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		v = strings.TrimSpace(v)
		if v != "user_config" && v != "isolated" {
			return "", fmt.Errorf("設定項 %q 僅支援 user_config 或 isolated", key)
		}
		b, err := json.Marshal(v)
		return string(b), err
	case "upload.transfers":
		return decodeInt64(1, 16)
	case "upload.rclone_path", "upload.bwlimit", "upload.default_remote", "upload.default_remote_path", "upload.default_folder":
		return decodeString(true)
	case "extract.sevenzip_path":
		return decodeString(true)
	case "extract.max_extract_size":
		return decodeInt64(1, 0)
	case "extract.max_file_count":
		return decodeInt64(1, 0)
	case "limits.download_workers":
		return decodeInt64(1, 32)
	case "limits.min_free_space_mb":
		return decodeInt64(0, 0)
	case "limits.events_retention_days":
		return decodeInt64(1, 0)
	case "archive.save_metadata", "relay.keep_messages", "external.proxy_download", "mediafire.proxy_download", "mediafire.chrome_headless", "aria2.managed":
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			out, _ := json.Marshal(fmt.Sprint(b))
			return string(out), nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && (s == "true" || s == "false") {
			out, _ := json.Marshal(s)
			return string(out), nil
		}
		return "", fmt.Errorf("設定項 %q 必須為布林值 true/false", key)
	case "archive.conflict_policy":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		v = strings.TrimSpace(v)
		if v != "" && v != "rename" && v != "overwrite" && v != "skip" {
			return "", fmt.Errorf("設定項 %q 僅支援 rename / overwrite / skip", key)
		}
		out, _ := json.Marshal(v)
		return string(out), nil
	case "external.proxies":
		var list []external.ProxyEntry
		if err := json.Unmarshal(raw, &list); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為代理陣列", key)
		}
		norm, err := external.NormalizeProxyEntries(list)
		if err != nil {
			return "", err
		}
		out, err := json.Marshal(norm)
		return string(out), err
	case "external.proxy", "mediafire.proxy":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		v = strings.TrimSpace(v)
		if err := external.ValidateProxyURL(v); err != nil {
			return "", err
		}
		out, _ := json.Marshal(v)
		return string(out), nil
	case "archive.filename_template", "relay.channel_id", "ytdlp.path", "aria2.rpc_url", "aria2.secret":
		return decodeString(true)
	case "ytdlp.proxies":
		// 多行代理清單允許 \n，僅禁止 NUL 控制字元
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		if strings.ContainsRune(v, '\x00') {
			return "", fmt.Errorf("設定項 %q 不可包含控制字元", key)
		}
		out, _ := json.Marshal(strings.TrimSpace(v))
		return string(out), nil
	case "relay.min_size_mb":
		return decodeInt64(1, 4096)
	case "mediafire.engine", "mediafire.chrome_mode":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("設定項 %q 必須為字串", key)
		}
		v = strings.ToLower(strings.TrimSpace(v))
		valid := v == external.MediaFireEngineChrome || v == external.MediaFireEngineAuto || v == external.MediaFireEngineHTTP
		allowed := "chrome / auto / http"
		if key == keyMediaFireChromeMode {
			valid = v == external.MediaFireChromeModeBrowser || v == external.MediaFireChromeModeHybrid
			allowed = "browser / hybrid"
		}
		if !valid {
			return "", fmt.Errorf("設定項 %q 僅支援 %s", key, allowed)
		}
		out, _ := json.Marshal(v)
		return string(out), nil
	case "mediafire.chrome_path":
		return decodeString(true)
	case "mediafire.browser_timeout_sec":
		return decodeInt64(external.MediaFireMinReadyTimeoutSec, external.MediaFireMaxReadyTimeoutSec)
	default:
		return "", fmt.Errorf("不允許修改的設定項 %q", key)
	}
}

// ── Logs ──

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	level := r.URL.Query().Get("level")
	taskID := queryInt64(r, "task_id")
	page, size, offset := paginate(r)

	rows, err := s.db.QueryContext(r.Context(), `SELECT
		id, ts, level, COALESCE(task_id,0), type, payload
		FROM events
		WHERE (? = '' OR level = ?) AND (? <= 0 OR task_id = ?)
		ORDER BY id DESC LIMIT ? OFFSET ?`,
		level, level, taskID, taskID, size, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	defer rows.Close()

	type logRow struct {
		ID      int64           `json:"id"`
		TS      int64           `json:"ts"`
		Level   string          `json:"level"`
		TaskID  int64           `json:"task_id"`
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	items := []logRow{}
	for rows.Next() {
		var (
			l          logRow
			taskIDNull any
			payload    string
		)
		if err := rows.Scan(&l.ID, &l.TS, &l.Level, &taskIDNull, &l.Type, &payload); err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
			return
		}
		if v, ok := taskIDNull.(int64); ok {
			l.TaskID = v
		}
		l.Payload = json.RawMessage(payload)
		items = append(items, l)
	}
	writePage(w, items, s.countRows(r,
		`SELECT COUNT(*) FROM events WHERE (? = '' OR level = ?) AND (? <= 0 OR task_id = ?)`,
		level, level, taskID, taskID), page, size)
}

// handleErrorCodes 回傳完整標準錯誤碼字典（含分類、是否可自動重試、斷點續傳建議動作與說明），
// 供前端介面與外部自動化腳本查詢對照。
func (s *Server) handleErrorCodes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"items": errcode.All()})
}
