package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/tg-archive/internal/database"
	"github.com/gakiyukr/tg-archive/internal/notify"
	"github.com/gakiyukr/tg-archive/internal/rules"
	"github.com/gakiyukr/tg-archive/internal/tasks"
	"github.com/gakiyukr/tg-archive/internal/telegram"
)

// ErrMonitorNotFound 表示指定的頻道監聽記錄不存在。
var ErrMonitorNotFound = errors.New("頻道監聽記錄不存在")

// monitorCheckTimeout 為單一監聽單次檢查（網路掃描）的上限，避免單一頻道
// 卡住整個輪詢器與手動檢查（checkMu 為全域鎖）。
const monitorCheckTimeout = 2 * time.Minute

// Monitor 為單一頻道的增量監聽規則與執行狀態。
type Monitor struct {
	ID              int64    `json:"id"`
	PeerType        string   `json:"peer_type"`
	PeerID          int64    `json:"peer_id"`
	Title           string   `json:"title"`
	Username        string   `json:"username"`
	Enabled         bool     `json:"enabled"`
	IntervalSeconds int      `json:"interval_seconds"`
	LastMessageID   int64    `json:"last_message_id"`
	DestName        string   `json:"dest_name"`
	TargetRemote    string   `json:"target_remote"`
	AutoUpload      bool     `json:"auto_upload"`
	KeepLocal       bool     `json:"keep_local"`
	Extract         bool     `json:"extract"`
	PasswordMode    string   `json:"password_mode"`
	PasswordIDs     []int64  `json:"password_ids"`
	MediaKinds      []string `json:"media_kinds"`
	MessageRegex    string   `json:"message_regex"`
	Realtime        bool     `json:"realtime"`
	LastCheckedAt   int64    `json:"last_checked_at"`
	LastTaskID      int64    `json:"last_task_id"`
	LastError       string   `json:"last_error"`
	CreatedAt       int64    `json:"created_at"`
	UpdatedAt       int64    `json:"updated_at"`
}

// CreateMonitorParams 為建立頻道監聽的輸入參數。
type CreateMonitorParams struct {
	Target          string   `json:"target"` // @username / t.me/... / channel:123
	IntervalSeconds int      `json:"interval_seconds"`
	DestName        string   `json:"dest_name"`
	TargetRemote    string   `json:"target_remote"`
	AutoUpload      *bool    `json:"auto_upload"`
	KeepLocal       *bool    `json:"keep_local"`
	Extract         bool     `json:"extract"`
	PasswordMode    string   `json:"password_mode"`
	PasswordIDs     []int64  `json:"password_ids"`
	MediaKinds      []string `json:"media_kinds"`
	MessageRegex    string   `json:"message_regex"`
	Realtime        bool     `json:"realtime"`
	StartFromLatest *bool    `json:"start_from_latest"`
}

// UpdateMonitorParams 為更新頻道監聽設定的參數。
type UpdateMonitorParams struct {
	Enabled         *bool    `json:"enabled"`
	IntervalSeconds *int     `json:"interval_seconds"`
	DestName        *string  `json:"dest_name"`
	TargetRemote    *string  `json:"target_remote"`
	AutoUpload      *bool    `json:"auto_upload"`
	KeepLocal       *bool    `json:"keep_local"`
	Extract         *bool    `json:"extract"`
	PasswordMode    *string  `json:"password_mode"`
	PasswordIDs     []int64  `json:"password_ids"`
	MediaKinds      []string `json:"media_kinds"`
	MessageRegex    *string  `json:"message_regex"`
	Realtime        *bool    `json:"realtime"`
}

// MonitorService 管理頻道監聽規則，並定期增量掃描新媒體自動建任務。
type MonitorService struct {
	db          *database.DB
	tasks       *tasks.Service
	pool        *AccountPool
	fallbackMgr *telegram.Manager
	// fallbackProvider 動態解析全域憑證（Web 設定頁熱更新免重啟）；
	// 非 nil 時優先於 fallbackMgr。
	fallbackProvider func(ctx context.Context) (*telegram.Manager, error)
	rulesSvc         *rules.Service
	notifier         *notify.Service
	log              *slog.Logger

	checkMu sync.Mutex // 避免手動觸發與背景輪詢同時檢查同一監聽游標
}

// NewMonitorService 建立頻道監聽服務。
func NewMonitorService(
	db *database.DB,
	taskSvc *tasks.Service,
	pool *AccountPool,
	fallbackMgr *telegram.Manager,
	log *slog.Logger,
) *MonitorService {
	if log == nil {
		log = slog.Default()
	}
	return &MonitorService{
		db:          db,
		tasks:       taskSvc,
		pool:        pool,
		fallbackMgr: fallbackMgr,
		log:         log,
	}
}

// SetFallbackManagerProvider 注入全域 Manager 的動態提供者（憑證可熱更新）。
func (s *MonitorService) SetFallbackManagerProvider(provider func(ctx context.Context) (*telegram.Manager, error)) {
	s.fallbackProvider = provider
}

// SetRuleService 注入自動分類規則引擎（監聽建任務時可依檔名／正文自動路由）。
func (s *MonitorService) SetRuleService(rs *rules.Service) {
	s.rulesSvc = rs
}

// SetNotifier 注入通知派發器（監聽命中建立任務時推送 monitor_triggered 事件）。
func (s *MonitorService) SetNotifier(n *notify.Service) {
	s.notifier = n
}

// List 回傳所有頻道監聽規則（依建立時間降序）。
func (s *MonitorService) List(ctx context.Context) ([]Monitor, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, peer_type, peer_id, title, username, enabled, interval_seconds,
		last_message_id, dest_name, target_remote, auto_upload, keep_local,
		extract, password_mode, password_ids, media_kinds,
		COALESCE(message_regex,''), COALESCE(realtime,0),
		last_checked_at, last_task_id, last_error, created_at, updated_at
		FROM channel_monitors ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Monitor{}
	for rows.Next() {
		m, err := scanMonitorRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get 依 ID 查詢單一監聽規則。
func (s *MonitorService) Get(ctx context.Context, id int64) (Monitor, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, peer_type, peer_id, title, username, enabled, interval_seconds,
		last_message_id, dest_name, target_remote, auto_upload, keep_local,
		extract, password_mode, password_ids, media_kinds,
		COALESCE(message_regex,''), COALESCE(realtime,0),
		last_checked_at, last_task_id, last_error, created_at, updated_at
		FROM channel_monitors WHERE id = ?`, id)
	m, err := scanMonitorRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Monitor{}, ErrMonitorNotFound
	}
	return m, err
}

// Create 新增頻道監聽並記錄初始訊息游標。
func (s *MonitorService) Create(ctx context.Context, p CreateMonitorParams) (Monitor, error) {
	rawTarget := strings.TrimSpace(p.Target)
	if rawTarget == "" {
		return Monitor{}, errors.New("請輸入頻道連結、@username 或 channel:<id>")
	}
	interval := p.IntervalSeconds
	if interval <= 0 {
		interval = 300
	}
	if interval < 30 {
		return Monitor{}, errors.New("監聽頻率不可低於 30 秒")
	}

	accID, mgr, err := s.pickManager(ctx)
	if err != nil {
		return Monitor{}, err
	}
	peer, title, username, err := s.resolveTarget(ctx, accID, mgr, rawTarget)
	if err != nil {
		return Monitor{}, err
	}

	destName := strings.TrimSpace(p.DestName)
	if destName == "" {
		if username != "" {
			destName = username
		} else {
			destName = fmt.Sprintf("channel-%d", peer.ID)
		}
	}

	autoUpload := true
	if p.AutoUpload != nil {
		autoUpload = *p.AutoUpload
	}
	keepLocal := true
	if p.KeepLocal != nil {
		keepLocal = *p.KeepLocal
	}
	pwMode := strings.TrimSpace(p.PasswordMode)
	if pwMode != "vault" {
		pwMode = "none"
	}

	var lastMsgID int64
	startLatest := true
	if p.StartFromLatest != nil {
		startLatest = *p.StartFromLatest
	}
	if startLatest {
		latest, lerr := mgr.LatestChannelMessageID(ctx, peer)
		if lerr != nil {
			// 查詢失敗不可靜默退回 0：那會讓下次檢查把大量歷史訊息當新訊息
			// 下載。寧可拒絕建立，讓使用者重試。
			return Monitor{}, fmt.Errorf("查詢頻道最新訊息游標失敗，無法安全設定起始位置：%w", lerr)
		}
		lastMsgID = latest
	}

	pwJSON, _ := json.Marshal(nonNilInt64s(p.PasswordIDs))
	kindsJSON, _ := json.Marshal(nonNilStrings(p.MediaKinds))
	msgRegex := strings.TrimSpace(p.MessageRegex)
	if msgRegex != "" {
		if _, err := regexp.Compile(msgRegex); err != nil {
			return Monitor{}, fmt.Errorf("正文正則過濾無效：%w", err)
		}
	}
	now := time.Now().UnixMilli()

	res, err := s.db.ExecContext(ctx, `INSERT INTO channel_monitors
		(peer_type, peer_id, title, username, enabled, interval_seconds, last_message_id,
		 dest_name, target_remote, auto_upload, keep_local, extract, password_mode,
		 password_ids, media_kinds, message_regex, realtime, last_checked_at, last_task_id, last_error, created_at, updated_at)
		VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, '', ?, ?)`,
		string(peer.Type), peer.ID, title, username, interval, lastMsgID,
		destName, normalizeRemoteSpec(p.TargetRemote), boolInt(autoUpload), boolInt(keepLocal),
		boolInt(p.Extract), pwMode, string(pwJSON), string(kindsJSON), msgRegex, boolInt(p.Realtime), now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Monitor{}, fmt.Errorf("該頻道（%s）已在監聽列表中", peer.Ref())
		}
		return Monitor{}, err
	}
	id, _ := res.LastInsertId()
	return s.Get(ctx, id)
}

// Update 修改監聽頻率與任務參數。
func (s *MonitorService) Update(ctx context.Context, id int64, p UpdateMonitorParams) (Monitor, error) {
	m, err := s.Get(ctx, id)
	if err != nil {
		return Monitor{}, err
	}
	if p.Enabled != nil {
		m.Enabled = *p.Enabled
	}
	if p.IntervalSeconds != nil {
		if *p.IntervalSeconds < 30 {
			return Monitor{}, errors.New("監聽頻率不可低於 30 秒")
		}
		m.IntervalSeconds = *p.IntervalSeconds
	}
	if p.DestName != nil {
		if strings.TrimSpace(*p.DestName) == "" {
			return Monitor{}, errors.New("保存資料夾名不可為空")
		}
		m.DestName = strings.TrimSpace(*p.DestName)
	}
	if p.TargetRemote != nil {
		m.TargetRemote = normalizeRemoteSpec(*p.TargetRemote)
	}
	if p.AutoUpload != nil {
		m.AutoUpload = *p.AutoUpload
	}
	if p.KeepLocal != nil {
		m.KeepLocal = *p.KeepLocal
	}
	if p.Extract != nil {
		m.Extract = *p.Extract
	}
	if p.PasswordMode != nil {
		if *p.PasswordMode == "vault" {
			m.PasswordMode = "vault"
		} else {
			m.PasswordMode = "none"
		}
	}
	if p.PasswordIDs != nil {
		m.PasswordIDs = p.PasswordIDs
	}
	if p.MediaKinds != nil {
		m.MediaKinds = p.MediaKinds
	}
	if p.MessageRegex != nil {
		reStr := strings.TrimSpace(*p.MessageRegex)
		if reStr != "" {
			if _, err := regexp.Compile(reStr); err != nil {
				return Monitor{}, fmt.Errorf("正文正則過濾無效：%w", err)
			}
		}
		m.MessageRegex = reStr
	}
	if p.Realtime != nil {
		m.Realtime = *p.Realtime
	}

	pwJSON, _ := json.Marshal(nonNilInt64s(m.PasswordIDs))
	kindsJSON, _ := json.Marshal(nonNilStrings(m.MediaKinds))
	now := time.Now().UnixMilli()
	_, err = s.db.ExecContext(ctx, `UPDATE channel_monitors SET
		enabled = ?, interval_seconds = ?, dest_name = ?, target_remote = ?,
		auto_upload = ?, keep_local = ?, extract = ?, password_mode = ?,
		password_ids = ?, media_kinds = ?, message_regex = ?, realtime = ?, updated_at = ?
		WHERE id = ?`,
		boolInt(m.Enabled), m.IntervalSeconds, m.DestName, m.TargetRemote,
		boolInt(m.AutoUpload), boolInt(m.KeepLocal), boolInt(m.Extract), m.PasswordMode,
		string(pwJSON), string(kindsJSON), m.MessageRegex, boolInt(m.Realtime), now, id)
	if err != nil {
		return Monitor{}, err
	}
	return s.Get(ctx, id)
}

// Toggle 切換監聽啟用狀態。
func (s *MonitorService) Toggle(ctx context.Context, id int64, enabled bool) (Monitor, error) {
	return s.Update(ctx, id, UpdateMonitorParams{Enabled: &enabled})
}

// Delete 移除頻道監聽規則。
func (s *MonitorService) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM channel_monitors WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrMonitorNotFound
	}
	return nil
}

// CheckResult 為單次增量檢查的執行結果。
type CheckResult struct {
	Monitor     Monitor `json:"monitor"`
	NewMessages int     `json:"new_messages"`
	TaskID      int64   `json:"task_id,omitempty"`
}

// CheckNow 立即執行指定頻道的增量檢查。
func (s *MonitorService) CheckNow(ctx context.Context, id int64) (CheckResult, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()

	m, err := s.Get(ctx, id)
	if err != nil {
		return CheckResult{}, err
	}
	newCount, taskID, err := func() (int, int64, error) {
		checkCtx, cancel := context.WithTimeout(ctx, monitorCheckTimeout)
		defer cancel()
		return s.checkOne(checkCtx, m)
	}()
	updated, _ := s.Get(ctx, id)
	if err != nil {
		return CheckResult{Monitor: updated}, err
	}
	return CheckResult{Monitor: updated, NewMessages: newCount, TaskID: taskID}, nil
}

// RunPoller 背景輪詢所有到期監聽規則，直到 ctx 取消。
func (s *MonitorService) RunPoller(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkDue(ctx)
		}
	}
}

func (s *MonitorService) checkDue(ctx context.Context) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()

	now := time.Now().UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, peer_type, peer_id, title, username, enabled, interval_seconds,
		last_message_id, dest_name, target_remote, auto_upload, keep_local,
		extract, password_mode, password_ids, media_kinds,
		COALESCE(message_regex,''), COALESCE(realtime,0),
		last_checked_at, last_task_id, last_error, created_at, updated_at
		FROM channel_monitors
		WHERE enabled = 1 AND (? - last_checked_at) >= interval_seconds * 1000
		ORDER BY last_checked_at ASC`, now)
	if err != nil {
		return
	}
	var due []Monitor
	for rows.Next() {
		if m, err := scanMonitorRow(rows); err == nil {
			due = append(due, m)
		}
	}
	rows.Close()

	for _, m := range due {
		if ctx.Err() != nil {
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, monitorCheckTimeout)
		_, _, err := s.checkOne(checkCtx, m)
		cancel()
		if err != nil {
			s.log.Warn("頻道監聽檢查失敗", "monitor_id", m.ID, "title", m.Title, "error", err)
		}
	}
}

func (s *MonitorService) checkOne(ctx context.Context, m Monitor) (int, int64, error) {
	now := time.Now().UnixMilli()
	accID, mgr, err := s.pickManager(ctx)
	if err != nil {
		s.saveCheckError(ctx, m.ID, now, err.Error())
		return 0, 0, err
	}

	peer := telegram.PeerRef{Type: telegram.PeerType(m.PeerType), ID: m.PeerID}
	if hash, ok := s.lookupAccessHash(ctx, accID, peer); ok {
		peer.AccessHash = hash
		peer.HasAccessHash = true
	} else if peer.Type != telegram.PeerChat {
		// 專屬 hash 缺失時以此次選定的賬號重新解析並寫入 account_chats；
		// 絕不可沿用其他賬號或全域的 access_hash（會造成 CHANNEL_INVALID）。
		target := ""
		switch {
		case m.Username != "":
			target = "@" + m.Username
		case peer.Type == telegram.PeerChannel:
			target = "channel:" + strconv.FormatInt(m.PeerID, 10)
		}
		if target == "" {
			err := fmt.Errorf("peer %s 缺少賬號 #%d 的 access_hash（請先同步該賬號聊天列表）", peer.Ref(), accID)
			s.saveCheckError(ctx, m.ID, now, err.Error())
			return 0, 0, err
		}
		resolved, _, _, rerr := s.resolveTarget(ctx, accID, mgr, target)
		if rerr != nil {
			s.saveCheckError(ctx, m.ID, now, rerr.Error())
			return 0, 0, rerr
		}
		peer = resolved
	}
	if peer.Type != telegram.PeerChat && !peer.HasAccessHash {
		err := fmt.Errorf("peer %s 缺少賬號 #%d 的 access_hash（請先同步該賬號聊天列表）", peer.Ref(), accID)
		s.saveCheckError(ctx, m.ID, now, err.Error())
		return 0, 0, err
	}

	rows, maxID, err := mgr.ScanChannelSince(ctx, peer, m.LastMessageID)
	if err != nil {
		s.saveCheckError(ctx, m.ID, now, err.Error())
		return 0, 0, err
	}

	filtered := filterMonitorRows(rows, m.MediaKinds, m.MessageRegex)
	var taskID int64
	if len(filtered) > 0 {
		if err := s.saveMonitorMessages(ctx, peer, filtered); err != nil {
			s.saveCheckError(ctx, m.ID, now, err.Error())
			return 0, 0, err
		}

		// 逐條訊息套用分類規則，並依最終路由設定分組建立任務（不同規則目標不再互相錯配）
		type routeGroupKey struct {
			taskType     tasks.TaskType
			targetRemote string
			autoUpload   bool
			keepLocal    bool
			extract      bool
			streamMode   bool
			destName     string
		}
		type routeBucket struct {
			key    routeGroupKey
			msgIDs []int64
		}
		var buckets []*routeBucket
		bucketIdx := make(map[routeGroupKey]*routeBucket)

		baseRemote := normalizeRemoteSpec(m.TargetRemote)
		defaultRemote := s.defaultRemoteTarget(ctx)
		for _, row := range filtered {
			extract := m.Extract
			keepLocal := m.KeepLocal
			streamMode := false
			destName := m.DestName
			targetRemote := baseRemote
			autoUpload := m.AutoUpload

			if s.rulesSvc != nil {
				if mr, ok, _ := s.rulesSvc.Match(ctx, rules.MatchInput{
					FileName:       row.FileName,
					MessageText:    row.Text,
					IsAlbum:        row.MediaGroupID != "",
					AlbumGroupName: destName,
				}); ok && mr != nil {
					if mr.TargetRemote != "" {
						targetRemote = joinRemoteAndPath(mr.TargetRemote, mr.TargetPath)
						autoUpload = true
					} else if mr.TargetPath != "" {
						// 規則留空 remote 表示使用預設遠端，並將規則子路徑附加到預設遠端路徑
						if defaultRemote != "" {
							targetRemote = joinRemoteAndPath(defaultRemote, mr.TargetPath)
							autoUpload = true
						} else if !strings.Contains(mr.TargetPath, "/") {
							destName = mr.TargetPath
						}
					}
					if mr.Extract {
						extract = true
					}
					keepLocal = mr.KeepLocal
					streamMode = mr.Stream
				}
			}

			taskType := tasks.TypeMediaDownload
			if extract {
				taskType = tasks.TypeArchive
			}
			if autoUpload && targetRemote == "" {
				targetRemote = defaultRemote
				if targetRemote == "" {
					autoUpload = false
				}
			}
			if !autoUpload {
				streamMode = false
				keepLocal = true
			}

			gk := routeGroupKey{
				taskType:     taskType,
				targetRemote: targetRemote,
				autoUpload:   autoUpload,
				keepLocal:    keepLocal,
				extract:      extract,
				streamMode:   streamMode,
				destName:     destName,
			}
			b, ok := bucketIdx[gk]
			if !ok {
				b = &routeBucket{key: gk}
				bucketIdx[gk] = b
				buckets = append(buckets, b)
			}
			b.msgIDs = append(b.msgIDs, row.MessageID)
		}

		for _, b := range buckets {
			gk := b.key
			t, terr := s.tasks.Create(ctx, tasks.CreateParams{
				Type:       gk.taskType,
				PeerRef:    peer.Ref(),
				MessageIDs: b.msgIDs,
				Config: tasks.Config{
					TargetRemote: gk.targetRemote,
					AutoUpload:   gk.autoUpload,
					KeepLocal:    gk.keepLocal,
					Extract:      gk.extract,
					Stream:       gk.streamMode,
					PasswordMode: m.PasswordMode,
					PasswordIDs:  m.PasswordIDs,
					DestName:     gk.destName,
				},
			})
			if terr != nil {
				if errors.Is(terr, tasks.ErrDuplicate) {
					s.log.Info("頻道監聽該批訊息已有相同進行中任務，略過重複建立並推進游標",
						"monitor_id", m.ID, "title", m.Title, "messages", len(b.msgIDs))
					continue
				}
				s.saveCheckError(ctx, m.ID, now, terr.Error())
				return 0, 0, terr
			}
			taskID = t.ID
			s.log.Info("頻道監聽發現新媒體並已建立任務",
				"monitor_id", m.ID, "title", m.Title, "new_messages", len(b.msgIDs), "task_id", taskID)
			if s.notifier != nil {
				s.notifier.Dispatch(notify.Event{
					Type:       notify.EventMonitorTriggered,
					TaskID:     taskID,
					TaskType:   string(gk.taskType),
					Title:      m.Title,
					Status:     "pending",
					TotalItems: len(b.msgIDs),
					Message:    fmt.Sprintf("頻道「%s」偵測到 %d 個新媒體，已建立任務 #%d", m.Title, len(b.msgIDs), taskID),
				})
			}
		}
	}

	nextCursor := m.LastMessageID
	if maxID > nextCursor {
		nextCursor = maxID
	}
	nextTaskID := m.LastTaskID
	if taskID > 0 {
		nextTaskID = taskID
	}
	_, uerr := s.db.ExecContext(ctx, `UPDATE channel_monitors SET
		last_message_id = ?, last_checked_at = ?, last_task_id = ?, last_error = '', updated_at = ?
		WHERE id = ?`, nextCursor, now, nextTaskID, now, m.ID)
	return len(filtered), taskID, uerr
}

func (s *MonitorService) saveCheckError(ctx context.Context, id, now int64, msg string) {
	// 即使 check 因逾時／取消而結束，錯誤狀態仍應落庫供 UI 與診斷查看
	_, _ = s.db.ExecContext(context.WithoutCancel(ctx),
		"UPDATE channel_monitors SET last_checked_at = ?, last_error = ?, updated_at = ? WHERE id = ?",
		now, msg, now, id)
}

func (s *MonitorService) pickManager(ctx context.Context) (int64, *telegram.Manager, error) {
	if s.pool != nil {
		if accID, fetcher, err := s.pool.NextFetcher(ctx); err == nil && fetcher != nil {
			if mgr, ok := fetcher.(*telegram.Manager); ok && mgr != nil {
				return accID, mgr, nil
			}
		}
		// 一旦系統已啟用帳號卡片管理，禁止回退舊版 session.enc（避免與已綁定遠端節點的帳號同時連線）
		if s.pool.HasAnyAccount(ctx) {
			return 0, nil, errors.New("中控本機目前無可用的啟用 Telegram 帳號（請確認是否有帳號歸屬中控本機且已啟用）")
		}
	}
	if s.fallbackProvider != nil {
		mgr, err := s.fallbackProvider(ctx)
		if err != nil {
			return 0, nil, err
		}
		if mgr != nil {
			return 0, mgr, nil
		}
	}
	if s.fallbackMgr != nil {
		return 0, s.fallbackMgr, nil
	}
	return 0, nil, errors.New("無可用的已授權 Telegram 賬號")
}

// parseMonitorTargetInput 將使用者輸入的頻道目標正規化為 (username, channelID)。
// 支援：@username、channel:123、https://t.me/username、t.me/username、
// https://t.me/username/123、https://t.me/c/123/456。
func parseMonitorTargetInput(raw string) (username string, channelID int64, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", 0, errors.New("請輸入頻道連結、@username 或 channel:<id>")
	}
	if strings.HasPrefix(trimmed, "@") {
		u := strings.TrimSpace(strings.TrimPrefix(trimmed, "@"))
		if u == "" {
			return "", 0, errors.New("無效的頻道 @username")
		}
		return u, 0, nil
	}
	if strings.HasPrefix(trimmed, "channel:") {
		idStr := strings.TrimPrefix(trimmed, "channel:")
		id, perr := strconv.ParseInt(idStr, 10, 64)
		if perr != nil || id <= 0 {
			return "", 0, fmt.Errorf("無效的頻道 ID：%s", raw)
		}
		return "", id, nil
	}

	// 嘗試作為 URL 解析（容忍省略 https:// 的 t.me/...）
	withScheme := trimmed
	lower := strings.ToLower(withScheme)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		withScheme = "https://" + withScheme
	}
	u, perr := url.Parse(withScheme)
	if perr == nil {
		host := strings.ToLower(u.Host)
		if host == "t.me" || host == "telegram.me" {
			var parts []string
			for _, seg := range strings.Split(u.Path, "/") {
				if seg != "" {
					parts = append(parts, seg)
				}
			}
			if len(parts) == 0 {
				return "", 0, errors.New("頻道連結缺少路徑段")
			}
			if parts[0] == "c" {
				if len(parts) < 2 {
					return "", 0, errors.New("私有頻道連結缺少內部 ID")
				}
				id, idErr := strconv.ParseInt(parts[1], 10, 64)
				if idErr != nil || id <= 0 {
					return "", 0, fmt.Errorf("無效的私有頻道 ID：%s", parts[1])
				}
				return "", id, nil
			}
			// 拒絕邀請連結（t.me/+xxx 或 t.me/joinchat/xxx）
			if strings.HasPrefix(parts[0], "+") || parts[0] == "joinchat" {
				return "", 0, errors.New("不支援邀請連結，請先加入頻道後改用 @username 或 channel:<id>")
			}
			// 支援網頁預覽路徑 t.me/s/<username>
			if parts[0] == "s" && len(parts) >= 2 {
				return parts[1], 0, nil
			}
			// 1 段（t.me/username）或 2/3 段（t.me/username/123）皆取第一段作為頻道 username
			return parts[0], 0, nil
		}
	}

	// 最後回退：嘗試既有訊息連結解析
	target, terr := telegram.ParseTMeLink(trimmed)
	if terr != nil {
		return "", 0, fmt.Errorf("無法解析頻道目標 %q（支援 @username、t.me/<頻道> 或 channel:<id>）", raw)
	}
	return target.Username, target.ChannelID, nil
}

func (s *MonitorService) resolveTarget(ctx context.Context, accountID int64, mgr *telegram.Manager, raw string) (telegram.PeerRef, string, string, error) {
	username, channelID, err := parseMonitorTargetInput(raw)
	if err != nil {
		return telegram.PeerRef{}, "", "", err
	}
	if username != "" {
		peer, title, err := mgr.ResolveUsername(ctx, username)
		if err != nil {
			return telegram.PeerRef{}, "", "", err
		}
		s.upsertMonitorChat(ctx, accountID, peer, title, username)
		return peer, title, username, nil
	}
	if channelID > 0 {
		peer := telegram.PeerRef{Type: telegram.PeerChannel, ID: channelID}
		if hash, ok := s.lookupAccessHash(ctx, accountID, peer); ok {
			peer.AccessHash = hash
			peer.HasAccessHash = true
			title, uname := s.lookupChatMeta(ctx, peer)
			return peer, title, uname, nil
		}
		chs, rerr := mgr.ResolveChannelIDs(ctx, []int64{channelID})
		if rerr == nil && len(chs) > 0 {
			peer.AccessHash = chs[0].AccessHash
			peer.HasAccessHash = true
			s.upsertMonitorChat(ctx, accountID, peer, chs[0].Title, chs[0].Username)
			return peer, chs[0].Title, chs[0].Username, nil
		}
		return telegram.PeerRef{}, "", "", fmt.Errorf("找不到頻道 %d 的存取權限，請先同步聊天列表", channelID)
	}
	return telegram.PeerRef{}, "", "", errors.New("僅支援監聽公開或已加入的頻道")
}

func (s *MonitorService) lookupAccessHash(ctx context.Context, accountID int64, peer telegram.PeerRef) (int64, bool) {
	var hash sql.NullInt64
	if accountID > 0 {
		// 多賬號模式只認該賬號專屬 hash，不回退全域 chats（access_hash 綁定
		// 個別賬號授權；混用其他賬號的值會 CHANNEL_INVALID）。
		if err := s.db.QueryRowContext(ctx,
			"SELECT access_hash FROM account_chats WHERE account_id = ? AND peer_type = ? AND peer_id = ?",
			accountID, string(peer.Type), peer.ID).Scan(&hash); err == nil && hash.Valid && hash.Int64 != 0 {
			return hash.Int64, true
		}
		return 0, false
	}
	if err := s.db.QueryRowContext(ctx,
		"SELECT access_hash FROM chats WHERE peer_type = ? AND peer_id = ?",
		string(peer.Type), peer.ID).Scan(&hash); err == nil && hash.Valid && hash.Int64 != 0 {
		return hash.Int64, true
	}
	return 0, false
}

func (s *MonitorService) lookupChatMeta(ctx context.Context, peer telegram.PeerRef) (string, string) {
	var title, uname string
	_ = s.db.QueryRowContext(ctx,
		"SELECT COALESCE(title,''), COALESCE(username,'') FROM chats WHERE peer_type = ? AND peer_id = ?",
		string(peer.Type), peer.ID).Scan(&title, &uname)
	return title, uname
}

func (s *MonitorService) upsertMonitorChat(ctx context.Context, accountID int64, peer telegram.PeerRef, title, username string) {
	now := time.Now().UnixMilli()
	// accountID > 0 時只寫該賬號的 account_chats；全域 chats.access_hash 僅
	// 供舊單賬號模式使用，不可被某張卡片的 hash 覆寫而污染其他模式。
	var hash any
	if accountID == 0 && peer.HasAccessHash {
		hash = peer.AccessHash
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO chats
		(peer_type, peer_id, title, username, access_hash, chat_kind, last_synced_at, created_at, updated_at)
		VALUES (?, ?, ?, NULLIF(?, ''), ?, 'broadcast', ?, ?, ?)
		ON CONFLICT(peer_type, peer_id) DO UPDATE SET
			title = CASE WHEN excluded.title <> '' THEN excluded.title ELSE chats.title END,
			username = COALESCE(NULLIF(excluded.username, ''), chats.username),
			access_hash = COALESCE(excluded.access_hash, chats.access_hash),
			updated_at = excluded.updated_at`,
		string(peer.Type), peer.ID, title, username, hash, now, now, now)
	if accountID > 0 && peer.HasAccessHash {
		_, _ = s.db.ExecContext(ctx, `INSERT INTO account_chats
			(account_id, peer_type, peer_id, access_hash, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(account_id, peer_type, peer_id) DO UPDATE SET
				access_hash = excluded.access_hash,
				updated_at = excluded.updated_at`,
			accountID, string(peer.Type), peer.ID, peer.AccessHash, now)
	}
}

func normalizeRemoteSpec(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, ":") {
		return s + ":"
	}
	return s
}

func (s *MonitorService) saveMonitorMessages(ctx context.Context, peer telegram.PeerRef, rows []telegram.MessageRow) error {
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, mime_type, media_key, media_group_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(peer_type, peer_id, message_id) DO UPDATE SET
				date = excluded.date, text = excluded.text,
				media_type = excluded.media_type, file_name = excluded.file_name,
				file_size = excluded.file_size, mime_type = excluded.mime_type,
				media_key = excluded.media_key, media_group_id = excluded.media_group_id`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range rows {
			if _, err := stmt.ExecContext(ctx,
				string(peer.Type), peer.ID, r.MessageID, r.Date, r.Text,
				r.MediaType, r.FileName, r.FileSize, r.MimeType, r.MediaKey, r.MediaGroupID, now,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *MonitorService) defaultRemoteTarget(ctx context.Context) string {
	readStr := func(key string) string {
		var raw string
		if err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
			return ""
		}
		var str string
		if json.Unmarshal([]byte(raw), &str) == nil {
			return strings.TrimSpace(str)
		}
		return strings.TrimSpace(raw)
	}
	remote := strings.TrimSuffix(strings.TrimSpace(readStr("upload.default_remote")), ":")
	if remote == "" {
		return ""
	}
	return joinRemoteAndPath(remote, readStr("upload.default_remote_path"))
}

// joinRemoteAndPath 安全拼接 remote（可能含或不含冒號／基礎路徑）與子路徑，杜絕 gdrive::path 雙冒號錯誤。
func joinRemoteAndPath(remoteSpec, subPath string) string {
	r := strings.TrimSpace(remoteSpec)
	if r == "" {
		return ""
	}
	sub := strings.Trim(strings.TrimSpace(subPath), "/")
	if idx := strings.IndexByte(r, ':'); idx >= 0 {
		name := r[:idx]
		base := strings.Trim(r[idx+1:], "/")
		switch {
		case base == "" && sub == "":
			return name + ":"
		case base == "":
			return name + ":" + sub
		case sub == "":
			return name + ":" + base
		default:
			return name + ":" + base + "/" + sub
		}
	}
	if sub == "" {
		return r + ":"
	}
	return r + ":" + sub
}

func filterMonitorRows(rows []telegram.MessageRow, kinds []string, msgRegex string) []telegram.MessageRow {
	var re *regexp.Regexp
	if strings.TrimSpace(msgRegex) != "" {
		re, _ = regexp.Compile(msgRegex)
	}
	allow := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		if k != "" {
			allow[k] = true
		}
	}
	if len(allow) == 0 && re == nil {
		return rows
	}
	out := make([]telegram.MessageRow, 0, len(rows))
	for _, r := range rows {
		if len(allow) > 0 && !allow[r.MediaType] {
			continue
		}
		if re != nil && !re.MatchString(r.Text) {
			continue
		}
		out = append(out, r)
	}
	return out
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMonitorRow(rs rowScanner) (Monitor, error) {
	var (
		m                  Monitor
		enabled, autoUp    int
		keepLocal, extract int
		realtime           int
		pwJSON, kindsJSON  string
	)
	err := rs.Scan(
		&m.ID, &m.PeerType, &m.PeerID, &m.Title, &m.Username, &enabled, &m.IntervalSeconds,
		&m.LastMessageID, &m.DestName, &m.TargetRemote, &autoUp, &keepLocal,
		&extract, &m.PasswordMode, &pwJSON, &kindsJSON,
		&m.MessageRegex, &realtime,
		&m.LastCheckedAt, &m.LastTaskID, &m.LastError, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		return Monitor{}, err
	}
	m.Enabled = enabled != 0
	m.AutoUpload = autoUp != 0
	m.KeepLocal = keepLocal != 0
	m.Extract = extract != 0
	m.Realtime = realtime != 0
	_ = json.Unmarshal([]byte(pwJSON), &m.PasswordIDs)
	_ = json.Unmarshal([]byte(kindsJSON), &m.MediaKinds)
	if m.PasswordIDs == nil {
		m.PasswordIDs = []int64{}
	}
	if m.MediaKinds == nil {
		m.MediaKinds = []string{}
	}
	return m, nil
}

func nonNilInt64s(v []int64) []int64 {
	if v == nil {
		return []int64{}
	}
	return v
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
