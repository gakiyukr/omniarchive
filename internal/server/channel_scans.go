package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// 頻道歷史掃描的狀態機與保留期。
const (
	channelScanRunning   = "running"
	channelScanCompleted = "completed"
	channelScanFailed    = "failed"
	channelScanCancelled = "cancelled"

	// channelScanRetention 為完成後的結果保留時間：足夠使用者填完任務表單，
	// 又不會讓記憶體長期堆放大量 ID。
	channelScanRetention = 10 * time.Minute
)

// ErrChannelScanBusy 表示已有掃描在進行中（避免並發掃描疊加 FloodWait）。
var ErrChannelScanBusy = errors.New("已有頻道掃描正在進行，請等待完成或先取消")

// channelScanRunner 抽象掃描執行（*service.ChannelScanService 實作，便於測試）。
type channelScanRunner interface {
	Scan(ctx context.Context, req service.ChannelScanRequest,
		onProgress func(scanned, collected int)) (*service.ChannelScanOutcome, error)
}

// channelScanRecord 為單次掃描的記憶體狀態。
// 媒體資訊已由掃描寫入 messages 表，這裡只保留建立任務所需的 ID 與統計。
type channelScanRecord struct {
	ID           string
	Status       string
	PeerInput    string
	PeerTitle    string
	Peer         telegram.PeerRef
	MessageIDs   []int64
	Scanned      int
	Truncated    bool
	ReachedStart bool
	Error        string
	StartedAt    int64
	FinishedAt   int64

	cancel context.CancelFunc
}

// channelScanManager 管理背景頻道掃描：同時最多一個，完成後保留一段時間。
type channelScanManager struct {
	mu    sync.Mutex
	scans map[string]*channelScanRecord
}

func newChannelScanManager() *channelScanManager {
	return &channelScanManager{scans: make(map[string]*channelScanRecord)}
}

// start 在背景啟動掃描並回傳記錄 ID；已有掃描在跑時回 ErrChannelScanBusy。
func (m *channelScanManager) start(runner channelScanRunner, req service.ChannelScanRequest) (string, error) {
	m.mu.Lock()
	m.cleanupLocked(time.Now())
	for _, rec := range m.scans {
		if rec.Status == channelScanRunning {
			m.mu.Unlock()
			return "", ErrChannelScanBusy
		}
	}
	id, err := randomToken()
	if err != nil {
		m.mu.Unlock()
		return "", err
	}
	ctx, cancel := context.WithCancel(context.Background())
	rec := &channelScanRecord{
		ID:        id,
		Status:    channelScanRunning,
		PeerInput: req.PeerInput,
		StartedAt: time.Now().UnixMilli(),
		cancel:    cancel,
	}
	m.scans[id] = rec
	m.mu.Unlock()

	go func() {
		outcome, err := runner.Scan(ctx, req, func(scanned, collected int) {
			m.mu.Lock()
			rec.Scanned = scanned
			m.mu.Unlock()
		})
		m.mu.Lock()
		defer m.mu.Unlock()
		rec.FinishedAt = time.Now().UnixMilli()
		rec.cancel = nil
		switch {
		case err != nil && errors.Is(err, context.Canceled):
			rec.Status = channelScanCancelled
			rec.Error = "掃描已取消"
		case err != nil:
			rec.Status = channelScanFailed
			rec.Error = err.Error()
		default:
			rec.Status = channelScanCompleted
			rec.Peer = outcome.Peer
			rec.PeerTitle = outcome.Title
			rec.MessageIDs = outcome.MessageIDs
			rec.Scanned = outcome.Scanned
			rec.Truncated = outcome.Truncated
			rec.ReachedStart = outcome.ReachedStart
		}
	}()
	return id, nil
}

// get 取得掃描狀態；已過期（完成後超過保留期）視為不存在。
func (m *channelScanManager) get(id string) (*channelScanRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupLocked(time.Now())
	rec, ok := m.scans[id]
	return rec, ok
}

// cancel 取消進行中的掃描。
func (m *channelScanManager) cancel(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.scans[id]
	if !ok || rec.Status != channelScanRunning || rec.cancel == nil {
		return false
	}
	rec.cancel()
	return true
}

// cleanupLocked 清除完成後超過保留期的記錄；呼叫端必須持有鎖。
func (m *channelScanManager) cleanupLocked(now time.Time) {
	cutoff := now.Add(-channelScanRetention).UnixMilli()
	for id, rec := range m.scans {
		if rec.Status != channelScanRunning && rec.FinishedAt > 0 && rec.FinishedAt < cutoff {
			delete(m.scans, id)
		}
	}
}

// ── HTTP 端點 ──

// channelScanView 為 API 回傳的掃描狀態（不暴露 cancel 等內部欄位）。
type channelScanView struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	PeerTitle    string `json:"peer_title,omitempty"`
	Scanned      int    `json:"scanned"`
	Collected    int    `json:"collected"`
	Truncated    bool   `json:"truncated"`
	ReachedStart bool   `json:"reached_start"`
	Error        string `json:"error,omitempty"`
}

func (r *channelScanRecord) view() channelScanView {
	return channelScanView{
		ID:           r.ID,
		Status:       r.Status,
		PeerTitle:    r.PeerTitle,
		Scanned:      r.Scanned,
		Collected:    len(r.MessageIDs),
		Truncated:    r.Truncated,
		ReachedStart: r.ReachedStart,
		Error:        r.Error,
	}
}

// parseScanSince 解析終點日期：接受 YYYY-MM-DD（UTC 當天 00:00）或 RFC3339。
func parseScanSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("無效的日期 %q（支援 YYYY-MM-DD 或 RFC3339）", raw)
}

// handleChannelScanCreate 啟動背景頻道歷史掃描。
func (s *Server) handleChannelScanCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Peer     string   `json:"peer"`
		Since    string   `json:"since"`
		UntilID  int64    `json:"until_id"`
		All      bool     `json:"all"`
		Types    []string `json:"types"`
		MaxItems int      `json:"max_items"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	since, err := parseScanSince(req.Since)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	// 先驗證終點組合，再檢查 Telegram 憑證：缺終點是最常見的操作錯誤，
	// 應直接回 400 INVALID，而不是讓使用者先看到「憑證未配置」。
	stops := 0
	if !since.IsZero() {
		stops++
	}
	if req.UntilID > 0 {
		stops++
	}
	if req.All {
		stops++
	}
	if stops != 1 {
		writeError(w, http.StatusBadRequest, "INVALID",
			"必須且只能指定一種掃描終點：since（日期）、until_id（訊息 ID）或 all（到最早）")
		return
	}
	kinds := make([]telegram.MediaKind, 0, len(req.Types))
	for _, t := range req.Types {
		switch v := telegram.MediaKind(strings.TrimSpace(t)); v {
		case telegram.MediaPhoto, telegram.MediaVideo, telegram.MediaAnimation, telegram.MediaVideoNote,
			telegram.MediaDocument, telegram.MediaAudio, telegram.MediaSticker, telegram.MediaArchive:
			kinds = append(kinds, v)
		case "":
		default:
			writeError(w, http.StatusBadRequest, "INVALID", "不支援的媒體類型："+t)
			return
		}
	}

	accID, mgr, err := s.telegramScanManager(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, "NO_CREDENTIALS", err.Error())
		return
	}
	scanSvc := service.NewChannelScanService(mgr, s.db, s.log, accID)

	id, err := s.channelScans.start(scanSvc, service.ChannelScanRequest{
		PeerInput:  req.Peer,
		SinceDate:  since,
		UntilID:    req.UntilID,
		All:        req.All,
		MediaKinds: kinds,
		MaxItems:   req.MaxItems,
	})
	if err != nil {
		if errors.Is(err, ErrChannelScanBusy) {
			writeError(w, http.StatusConflict, "SCAN_BUSY", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL", "啟動掃描失敗")
		return
	}
	writeJSON(w, map[string]any{"id": id, "status": channelScanRunning})
}

// handleChannelScanGet 查詢掃描進度與結果。
func (s *Server) handleChannelScanGet(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.channelScans.get(strings.TrimSpace(r.PathValue("id")))
	if !ok {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "掃描不存在或已過期")
		return
	}
	writeJSON(w, rec.view())
}

// handleChannelScanCancel 取消進行中的掃描。
func (s *Server) handleChannelScanCancel(w http.ResponseWriter, r *http.Request) {
	if !s.channelScans.cancel(strings.TrimSpace(r.PathValue("id"))) {
		writeError(w, http.StatusConflict, "NOT_RUNNING", "掃描不存在或已結束")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleChannelScanTask 以完成的掃描結果建立下載任務。
func (s *Server) handleChannelScanTask(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.channelScans.get(strings.TrimSpace(r.PathValue("id")))
	if !ok {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "掃描不存在或已過期")
		return
	}
	if rec.Status != channelScanCompleted {
		writeError(w, http.StatusConflict, "NOT_COMPLETED", "掃描尚未完成")
		return
	}
	if len(rec.MessageIDs) == 0 {
		writeError(w, http.StatusBadRequest, "NO_MEDIA", "掃描未找到符合條件的媒體")
		return
	}

	var req struct {
		DestName        string   `json:"dest_name"`
		Extract         bool     `json:"extract"`
		AutoUpload      *bool    `json:"auto_upload"`
		TargetRemote    string   `json:"target_remote"`
		RemoteFolder    string   `json:"remote_folder"`
		KeepLocal       *bool    `json:"keep_local"`
		ProxyMode       string   `json:"proxy_mode"`
		ProxyID         string   `json:"proxy_id"`
		NodePolicy      string   `json:"node_policy"`
		TargetNodeID    string   `json:"target_node_id"`
		TargetTags      []string `json:"target_tags"`
		TargetAccountID int64    `json:"target_account_id"`
		PasswordIDs     []int64  `json:"password_ids"`
		PasswordMode    string   `json:"password_mode"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}

	cfg := tasks.Config{
		DestName:        strings.TrimSpace(req.DestName),
		Extract:         req.Extract,
		TargetRemote:    strings.TrimSpace(req.TargetRemote),
		RemoteFolder:    strings.TrimSpace(req.RemoteFolder),
		ProxyMode:       strings.TrimSpace(req.ProxyMode),
		ProxyID:         strings.TrimSpace(req.ProxyID),
		NodePolicy:      strings.TrimSpace(req.NodePolicy),
		TargetNodeID:    strings.TrimSpace(req.TargetNodeID),
		TargetTags:      req.TargetTags,
		TargetAccountID: req.TargetAccountID,
		PasswordMode:    strings.TrimSpace(req.PasswordMode),
		PasswordIDs:     req.PasswordIDs,
	}
	if req.AutoUpload != nil {
		cfg.AutoUpload = *req.AutoUpload
	} else if cfg.TargetRemote != "" {
		cfg.AutoUpload = true
	}
	if req.KeepLocal != nil {
		cfg.KeepLocal = *req.KeepLocal
	} else if cfg.AutoUpload {
		cfg.KeepLocal = true
	}
	if cfg.AutoUpload && cfg.DestName == "" && cfg.RemoteFolder == "" {
		writeError(w, http.StatusBadRequest, "INVALID", "自動上傳需要資料夾名（dest_name 或 remote_folder），避免檔案平鋪到目標根目錄")
		return
	}

	taskType := tasks.TypeMediaDownload
	if cfg.Extract {
		taskType = tasks.TypeArchive
	}
	t, err := s.taskService().Create(r.Context(), tasks.CreateParams{
		Type:       taskType,
		PeerRef:    rec.Peer.Ref(),
		MessageIDs: rec.MessageIDs,
		Config:     cfg,
		Title:      firstNonEmptyString(rec.PeerTitle, rec.PeerInput) + fmt.Sprintf("（歷史 %d 則）", len(rec.MessageIDs)),
	})
	if err != nil {
		if errors.Is(err, tasks.ErrDuplicate) {
			writeError(w, http.StatusConflict, "DUPLICATE", "相同範圍的任務已存在")
			return
		}
		writeError(w, http.StatusBadRequest, "CREATE_FAILED", err.Error())
		return
	}
	writeJSON(w, map[string]any{"task_id": t.ID, "items": len(rec.MessageIDs)})
}

// firstNonEmptyString 回傳第一個非空字串。
func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
