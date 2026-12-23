package nodes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/version"
)

// 常用業務錯誤。
var (
	ErrNodeNotFound     = errors.New("子節點不存在")
	ErrUnauthorized     = errors.New("子節點認證失敗")
	ErrInvalidToken     = errors.New("註冊權杖無效、已使用或已過期")
	ErrLeaseMismatch    = errors.New("任務未分配給此節點或租約已失效")
	ErrInvalidNodeState = errors.New("無效的節點狀態或維運指令")
)

const (
	// LeaseTTL 為子節點單次領取／心跳續期的任務租約有效時間。
	LeaseTTL = 45 * time.Second
	// OfflineThreshold 超過此時長未收到心跳的在線節點將被標記為離線。
	OfflineThreshold = 60 * time.Second
	// DefaultEnrollTTL 為一次性安裝註冊權杖的預設有效時間。
	DefaultEnrollTTL = 10 * time.Minute
)

// Service 管理所有分散式子節點的生命週期、認證、心跳續租、任務領取與租約回收。
type Service struct {
	db        *database.DB
	key       [crypt.KeySize]byte
	cfg       *config.Config
	tasksSvc  *tasks.Service
	accounts  *service.AccountService
	passwords *service.PasswordService
	log       *slog.Logger
}

// NewService 建立子節點管理服務。
func NewService(db *database.DB, key [crypt.KeySize]byte, cfg *config.Config,
	tasksSvc *tasks.Service, accounts *service.AccountService, passwords *service.PasswordService,
	log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		db:        db,
		key:       key,
		cfg:       cfg,
		tasksSvc:  tasksSvc,
		accounts:  accounts,
		passwords: passwords,
		log:       log,
	}
}

// LocalWorkerEnabled 讀取中控本機 Worker 開關（settings.scheduler.local_worker；預設 true）。
// 設為 false 代表「純中控模式」，本機僅負責管理與派單，不領取外部或遠端任務。
func (s *Service) LocalWorkerEnabled(ctx context.Context) bool {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'scheduler.local_worker'").Scan(&raw)
	if err != nil {
		return true
	}
	v := strings.TrimSpace(strings.Trim(raw, `"`))
	if strings.EqualFold(v, "false") || v == "0" {
		return false
	}
	return true
}

// SetLocalWorkerEnabled 切換「純中控模式」（true = 啟用本機 Worker；false = 純中控模式）。
func (s *Service) SetLocalWorkerEnabled(ctx context.Context, enabled bool) error {
	val := "true"
	if !enabled {
		val = "false"
	}
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES ('scheduler.local_worker', ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		val, now)
	return err
}

// CanTaskRunLocally 供中控本機 Scheduler 呼叫：檢查任務指定的 TargetAccountID 是否被綁定在遠端節點。
// 若帳號已手動分配給遠端節點，中控本機絕不可領取該任務。
func (s *Service) CanTaskRunLocally(ctx context.Context, tt tasks.TaskType, cfg tasks.Config) bool {
	if tasks.IsNonMTProtoTask(tt) {
		return true
	}
	if cfg.TargetAccountID > 0 && s.accounts != nil {
		bound, err := s.accounts.BoundNodeOf(ctx, cfg.TargetAccountID)
		if err != nil || bound != "" {
			return false
		}
	}
	return true
}

// CreateEnrollToken 建立一次性子節點安裝註冊權杖（僅回傳本次明文，DB 只存 SHA-256 雜湊），
// 並將核准的 masterURL 與 allowInsecureHTTP 綁定存庫，防範安裝腳本網址參數遭竄改。
func (s *Service) CreateEnrollToken(ctx context.Context, name string, tags []string, maxConcurrent int, masterURL string, allowInsecureHTTP bool, ttl time.Duration) (*EnrollTokenResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("請填寫子節點名稱")
	}
	if len(name) > 64 {
		return nil, errors.New("子節點名稱不可超過 64 字元")
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	if maxConcurrent > 32 {
		maxConcurrent = 32
	}
	if ttl <= 0 {
		ttl = DefaultEnrollTTL
	}
	masterURL = strings.TrimRight(strings.TrimSpace(masterURL), "/")
	if strings.ContainsAny(masterURL, " \t\r\n'\"`$\\;|&<>") {
		return nil, errors.New("中控網址包含非法字元")
	}
	normTags := normalizeStringSlice(tags)
	tagsJSON, _ := json.Marshal(normTags)

	rawToken, err := randomPrefixedToken("enroll_", 24)
	if err != nil {
		return nil, fmt.Errorf("生成註冊權杖失敗: %w", err)
	}
	hash := sha256Hex(rawToken)
	now := time.Now().UnixMilli()
	expiresAt := now + ttl.Milliseconds()

	insecureInt := 0
	if allowInsecureHTTP {
		insecureInt = 1
	}

	if _, err := s.db.ExecContext(ctx, `INSERT INTO node_enroll_tokens
		(token_hash, node_name, tags_json, max_concurrent, master_url, allow_insecure_http, expires_at, used_at, used_node_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, '', ?)`,
		hash, name, string(tagsJSON), maxConcurrent, masterURL, insecureInt, expiresAt, now); err != nil {
		return nil, fmt.Errorf("儲存註冊權杖失敗: %w", err)
	}

	return &EnrollTokenResult{
		Token:             rawToken,
		NodeName:          name,
		Tags:              normTags,
		MaxConcurrent:     maxConcurrent,
		MasterURL:         masterURL,
		AllowInsecureHTTP: allowInsecureHTTP,
		ExpiresAt:         expiresAt,
	}, nil
}

// ValidateEnrollToken 驗證一次性權杖是否有效且尚未過期／使用，並回傳權杖綁定的中控網址資訊。
func (s *Service) ValidateEnrollToken(ctx context.Context, rawToken string) (*ValidatedEnrollToken, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil, ErrInvalidToken
	}
	var (
		nodeName    string
		masterURL   string
		insecureInt int
		expiresAt   int64
		usedAt      int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT node_name, COALESCE(master_url,''), COALESCE(allow_insecure_http,0), expires_at, used_at
		 FROM node_enroll_tokens WHERE token_hash = ?`,
		sha256Hex(rawToken)).Scan(&nodeName, &masterURL, &insecureInt, &expiresAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if usedAt > 0 || time.Now().UnixMilli() > expiresAt {
		return nil, ErrInvalidToken
	}
	return &ValidatedEnrollToken{
		NodeName:          nodeName,
		MasterURL:         masterURL,
		AllowInsecureHTTP: insecureInt != 0,
	}, nil
}

// Enroll 驗證並原子消費一次性權杖，註冊新子節點並簽發長期憑證（node_id + node_secret）。
func (s *Service) Enroll(ctx context.Context, req EnrollRequest, remoteIP string) (*EnrollResponse, error) {
	rawToken := strings.TrimSpace(req.Token)
	if rawToken == "" {
		return nil, ErrInvalidToken
	}
	tokenHash := sha256Hex(rawToken)
	now := time.Now().UnixMilli()

	nodeID, err := randomPrefixedToken("node_", 8)
	if err != nil {
		return nil, err
	}
	nodeSecret, err := randomPrefixedToken("nsec_", 24)
	if err != nil {
		return nil, err
	}
	secretHash := sha256Hex(nodeSecret)
	capsJSON, _ := json.Marshal(normalizeStringSlice(req.Capabilities))

	var (
		nodeName      string
		tagsJSON      string
		maxConcurrent int
	)
	err = s.db.WithTx(func(tx *sql.Tx) error {
		var expiresAt, usedAt int64
		if err := tx.QueryRowContext(ctx,
			`SELECT node_name, tags_json, max_concurrent, expires_at, used_at
			 FROM node_enroll_tokens WHERE token_hash = ?`, tokenHash).
			Scan(&nodeName, &tagsJSON, &maxConcurrent, &expiresAt, &usedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrInvalidToken
			}
			return err
		}
		if usedAt > 0 || now > expiresAt {
			return ErrInvalidToken
		}
		if override := strings.TrimSpace(req.Name); override != "" && len(override) <= 64 {
			nodeName = override
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE node_enroll_tokens SET used_at = ?, used_node_id = ?
			 WHERE token_hash = ? AND used_at = 0`, now, nodeID, tokenHash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrInvalidToken
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO nodes
			(id, name, token_hash, status, version, os_arch, ip_addr, tags_json, capabilities_json,
			 max_concurrent, running_count, free_bytes, total_bytes, pending_command, last_error,
			 last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, '', '', ?, ?, ?)`,
			nodeID, nodeName, secretHash, StatusOnline, strings.TrimSpace(req.Version),
			strings.TrimSpace(req.OSArch), strings.TrimSpace(remoteIP), tagsJSON, string(capsJSON),
			maxConcurrent, now, now, now)
		return err
	})
	if err != nil {
		return nil, err
	}

	var tags []string
	_ = json.Unmarshal([]byte(tagsJSON), &tags)
	if tags == nil {
		tags = []string{}
	}
	s.log.Info("新子節點註冊成功", "node_id", nodeID, "name", nodeName, "ip", remoteIP, "os_arch", req.OSArch)
	return &EnrollResponse{
		NodeID:        nodeID,
		NodeSecret:    nodeSecret,
		Name:          nodeName,
		Tags:          tags,
		MaxConcurrent: maxConcurrent,
	}, nil
}

// Authenticate 驗證子節點 Authorization Header（格式：`Bearer <node_id>.<node_secret>`）。
func (s *Service) Authenticate(ctx context.Context, authHeader string) (*Node, error) {
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return nil, ErrUnauthorized
	}
	cred := strings.TrimSpace(strings.TrimPrefix(authHeader, prefix))
	nodeID, secret, ok := strings.Cut(cred, ".")
	if !ok || strings.TrimSpace(nodeID) == "" || strings.TrimSpace(secret) == "" {
		return nil, ErrUnauthorized
	}

	var storedHash string
	err := s.db.QueryRowContext(ctx, "SELECT token_hash FROM nodes WHERE id = ?", nodeID).Scan(&storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	gotHash := sha256Hex(secret)
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(gotHash)) != 1 {
		return nil, ErrUnauthorized
	}
	return s.Get(ctx, nodeID)
}

// List 列出全部子節點及其各自綁定的 Telegram 帳號摘要。
func (s *Service) List(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, name, status, version, os_arch, ip_addr, tags_json, capabilities_json,
		max_concurrent, running_count, free_bytes, total_bytes,
		pending_command, last_error, last_heartbeat_at, created_at, updated_at
		FROM nodes ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	// 批次附加已綁定的 Telegram 帳號摘要
	boundMap := s.loadBoundAccountsMap(ctx)
	for i := range out {
		if accs, ok := boundMap[out[i].ID]; ok {
			out[i].BoundAccounts = accs
		} else {
			out[i].BoundAccounts = []BoundAccountBrief{}
		}
	}
	if out == nil {
		out = []Node{}
	}
	return out, nil
}

// Get 讀取單一子節點詳情。
func (s *Service) Get(ctx context.Context, id string) (*Node, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, name, status, version, os_arch, ip_addr, tags_json, capabilities_json,
		max_concurrent, running_count, free_bytes, total_bytes,
		pending_command, last_error, last_heartbeat_at, created_at, updated_at
		FROM nodes WHERE id = ?`, id)
	n, err := scanNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNodeNotFound
	}
	if err != nil {
		return nil, err
	}
	boundMap := s.loadBoundAccountsMap(ctx)
	if accs, ok := boundMap[n.ID]; ok {
		n.BoundAccounts = accs
	} else {
		n.BoundAccounts = []BoundAccountBrief{}
	}
	return &n, nil
}

// Update 更新子節點的名稱、標籤與併發上限。
func (s *Service) Update(ctx context.Context, id, name string, tags []string, maxConcurrent int) (*Node, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("節點名稱不可為空")
	}
	if len(name) > 64 {
		return nil, errors.New("節點名稱不可超過 64 字元")
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	if maxConcurrent > 32 {
		maxConcurrent = 32
	}
	tagsJSON, _ := json.Marshal(normalizeStringSlice(tags))
	res, err := s.db.ExecContext(ctx,
		`UPDATE nodes SET name = ?, tags_json = ?, max_concurrent = ?, updated_at = ? WHERE id = ?`,
		name, string(tagsJSON), maxConcurrent, time.Now().UnixMilli(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNodeNotFound
	}
	return s.Get(ctx, id)
}

// SetStatus 設定節點管理狀態（online / draining / disabled）。
func (s *Service) SetStatus(ctx context.Context, id, status string) error {
	switch status {
	case StatusOnline, StatusDraining, StatusDisabled:
	default:
		return ErrInvalidNodeState
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE nodes SET status = ?, updated_at = ? WHERE id = ?`,
		status, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// QueueCommand 下發遠端維運指令（upgrade / install_chrome），由該節點下一次心跳領取並執行。
func (s *Service) QueueCommand(ctx context.Context, id, command string) error {
	switch command {
	case CmdUpgrade, CmdInstallChrome:
	default:
		return ErrInvalidNodeState
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE nodes SET pending_command = ?, last_error = '', updated_at = ? WHERE id = ?`,
		command, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// Delete 移除子節點：先下發 shutdown 讓節點取消在途任務並自行停止，
// 再把節點標為 disabled（保留記錄與密鑰）並回收其名下任務。
//
// 刻意不刪除 nodes 列：刪列會讓該節點的下一次心跳全部 401，取消指令與
// shutdown 都送不到，節點會帶著有效的 TG session 與 rclone 設定繼續下載／上傳，
// 而中控 resume 後另一節點重做，造成遠端重複寫入、同一 auth_key 兩處並發
// （AUTH_KEY_DUPLICATED）。保留記錄也讓「該節點確實收到移除指令」有稽核痕跡。
//
// 完整移除（停用 systemd、刪除安裝目錄與資料）由管理員在子節點機器上自行處理。
func (s *Service) Delete(ctx context.Context, id string) (Node, error) {
	now := time.Now().UnixMilli()
	var out Node
	err := s.db.WithTx(func(tx *sql.Tx) error {
		// 1. 解除此節點所有 Telegram 帳號綁定，歸還中控本機避免變成孤兒帳號
		if _, err := tx.ExecContext(ctx,
			"UPDATE accounts SET bound_node_id = '', updated_at = ? WHERE bound_node_id = ?",
			now, id); err != nil {
			return err
		}
		// 2. 該節點正在執行的活動任務：項目轉對應 failed_*，任務本身轉 paused
		if _, err := tx.ExecContext(ctx, `UPDATE task_items SET
			status = CASE
				WHEN status = 'downloading' THEN 'failed_dl'
				WHEN status = 'extracting' THEN 'failed_ex'
				WHEN status = 'uploading' THEN 'failed_up'
				ELSE status
			END,
			updated_at = ?
			WHERE status IN ('downloading','extracting','uploading')
			  AND task_id IN (SELECT id FROM tasks WHERE assigned_node_id = ?)`, now, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET
			status = 'paused', phase = '', assigned_node_id = '', lease_until = 0,
			error = '原執行子節點已被移除，任務已暫停', error_code = 'TGA-NODE-3006', updated_at = ?
			WHERE assigned_node_id = ? AND status IN ('scanning','downloading','extracting','uploading')`,
			now, id); err != nil {
			return err
		}
		// 3. 原本 pin 到此節點的待處理任務：節點已停用，路由條件永遠不匹配，
		// 必須改回自動，否則任務會永久 pending（且 pending 無法 Pause）。
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET
			config = json_set(config, '$.node_policy', 'auto', '$.target_node_id', ''),
			error = '原指定的子節點已被移除，已改為自動路由', error_code = 'TGA-NODE-3006', updated_at = ?
			WHERE status = 'pending' AND COALESCE(json_extract(config, '$.target_node_id'), '') = ?`,
			now, id); err != nil {
			return err
		}
		// 4. 標記停用並排入 shutdown 指令；密鑰保留，節點才能認證並收到它。
		res, err := tx.ExecContext(ctx, `UPDATE nodes SET
			status = 'disabled', running_count = 0,
			pending_command = ?, last_error = '', updated_at = ?
			WHERE id = ?`, CmdShutdown, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNodeNotFound
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	node, gerr := s.Get(ctx, id)
	if gerr == nil {
		out = *node
	}
	s.log.Info("已停用子節點並下發 shutdown 指令（本機服務需管理員手動清理）",
		"node_id", id, "name", out.Name)
	return out, nil
}

// Heartbeat 處理子節點心跳：原子領取待執行指令、更新節點狀態與資源、續租在途任務並檢驗帳號綁定。
func (s *Service) Heartbeat(ctx context.Context, nodeID string, req HeartbeatRequest, remoteIP string) (*HeartbeatResponse, error) {
	now := time.Now().UnixMilli()
	leaseUntil := now + LeaseTTL.Milliseconds()
	capsJSON, _ := json.Marshal(normalizeStringSlice(req.Capabilities))
	cmdResult := strings.TrimSpace(req.CommandResult)
	if len(cmdResult) > 500 {
		cmdResult = cmdResult[:500]
	}

	var (
		nextStatus     string
		maxConcurrent  int
		pendingCommand string
	)
	// 事務內原子讀取並條件清除 pending_command，避免與管理員同時下發 QueueCommand 產生指令遺失競態。
	err := s.db.WithTx(func(tx *sql.Tx) error {
		var curStatus string
		if err := tx.QueryRowContext(ctx,
			`SELECT status, max_concurrent, pending_command FROM nodes WHERE id = ?`, nodeID).
			Scan(&curStatus, &maxConcurrent, &pendingCommand); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			return err
		}
		nextStatus = curStatus
		// 只有 offline 會因心跳升回 online；draining 保留排空意圖，
		// disabled 代表已由管理員移除，絕不可被心跳復活。
		if curStatus == StatusOffline {
			nextStatus = StatusOnline
		}
		_, err := tx.ExecContext(ctx, `UPDATE nodes SET
			status = ?, version = ?, os_arch = ?, ip_addr = ?,
			capabilities_json = ?, running_count = ?, free_bytes = ?, total_bytes = ?,
			pending_command = CASE WHEN pending_command = ? THEN '' ELSE pending_command END,
			last_error = CASE WHEN ? != '' THEN ? ELSE last_error END,
			last_heartbeat_at = ?, updated_at = ?
			WHERE id = ?`,
			nextStatus, strings.TrimSpace(req.Version), strings.TrimSpace(req.OSArch), strings.TrimSpace(remoteIP),
			string(capsJSON), req.RunningCount, req.FreeBytes, req.TotalBytes,
			pendingCommand,
			cmdResult, cmdResult,
			now, now, nodeID)
		return err
	})
	if err != nil {
		return nil, err
	}

	// 對子節點回報的每一個在途任務檢查歸屬、狀態與 Telegram 帳號綁定：
	// 若已被暫停／取消／回收，或所使用的帳號已改綁至其他節點，立即送進 CancelTaskIDs 強制中止！
	var cancelIDs []int64
	for _, tid := range req.RunningTaskIDs {
		if tid <= 0 {
			continue
		}
		var (
			tStatus      string
			assignedNode string
			accountID    int64
		)
		err := s.db.QueryRowContext(ctx,
			`SELECT status, COALESCE(assigned_node_id,''), COALESCE(account_id,0) FROM tasks WHERE id = ?`, tid).
			Scan(&tStatus, &assignedNode, &accountID)
		if err != nil {
			cancelIDs = append(cancelIDs, tid)
			continue
		}
		st := tasks.Status(tStatus)
		if assignedNode != nodeID || !st.Active() {
			cancelIDs = append(cancelIDs, tid)
			continue
		}
		if accountID > 0 && s.accounts != nil {
			bound, berr := s.accounts.BoundNodeOf(ctx, accountID)
			if berr != nil || bound != nodeID {
				cancelIDs = append(cancelIDs, tid)
				continue
			}
		}
		_, _ = s.db.ExecContext(ctx,
			`UPDATE tasks SET lease_until = ?, updated_at = ? WHERE id = ? AND assigned_node_id = ?`,
			leaseUntil, now, tid, nodeID)
	}

	return &HeartbeatResponse{
		Status:         nextStatus,
		MaxConcurrent:  maxConcurrent,
		CancelTaskIDs:  cancelIDs,
		PendingCommand: pendingCommand,
		ServerVersion:  version.Version,
	}, nil
}

// ReclaimExpiredLeases 週期掃描：
//  1. 將超過 OfflineThreshold 未心跳的節點標為 offline；
//  2. 將租約過期的遠端活動任務回收：keep_local=false 自動回 pending 由其他健康節點接手；
//     keep_local=true 則轉 paused 並說明原因，避免同一資料夾散落多台機器。
func (s *Service) ReclaimExpiredLeases(ctx context.Context) {
	now := time.Now().UnixMilli()
	cutoff := now - OfflineThreshold.Milliseconds()

	// 只把 online 節點標為 offline。draining 是管理員的排空意圖，僅代表「不再領新單」——
	// 若斷線時一併改寫成 offline，心跳回來後會被當成 online 自動上線並恢復領單，
	// 排空維護被靜默取消。draining 節點斷線時維持 draining（不領單本身已是安全狀態）。
	if res, err := s.db.ExecContext(ctx, `UPDATE nodes SET
		status = 'offline', running_count = 0, updated_at = ?
		WHERE status = 'online' AND last_heartbeat_at > 0 AND last_heartbeat_at < ?`,
		now, cutoff); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			s.log.Warn("偵測到子節點心跳超時，已標記為離線", "count", n)
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(assigned_node_id,''), COALESCE(config,'{}')
		FROM tasks
		WHERE COALESCE(assigned_node_id,'') != ''
		  AND status IN ('scanning','downloading','extracting','uploading')
		  AND lease_until > 0 AND lease_until < ?`, now)
	if err != nil {
		return
	}
	type expiredTask struct {
		id     int64
		nodeID string
		cfg    tasks.Config
	}
	var list []expiredTask
	for rows.Next() {
		var (
			et      expiredTask
			cfgJSON string
		)
		if err := rows.Scan(&et.id, &et.nodeID, &cfgJSON); err == nil {
			_ = json.Unmarshal([]byte(cfgJSON), &et.cfg)
			list = append(list, et)
		}
	}
	_ = rows.Close()

	for _, et := range list {
		var reclaimed bool
		_ = s.db.WithTx(func(tx *sql.Tx) error {
			// 先以條件 UPDATE 原子確認租約確實過期且任務仍處活躍狀態，避免與並發 Heartbeat/CompleteJob 競態破壞 task_items。
			var (
				res sql.Result
				err error
			)
			if et.cfg.KeepLocal {
				res, err = tx.ExecContext(ctx, `UPDATE tasks SET
					status = 'paused', lease_until = 0,
					error = '原執行子節點離線；任務設為保留本機檔案，請待節點恢復後繼續',
					error_code = 'TGA-NODE-3003',
					updated_at = ?
					WHERE id = ? AND assigned_node_id = ?
					  AND status IN ('scanning','downloading','extracting','uploading')
					  AND lease_until > 0 AND lease_until < ?`,
					now, et.id, et.nodeID, now)
			} else {
				res, err = tx.ExecContext(ctx, `UPDATE tasks SET
					status = 'pending', phase = '', assigned_node_id = '', lease_until = 0,
					error = '原執行子節點離線，已自動回收重派',
					error_code = 'TGA-NODE-3003',
					updated_at = ?
					WHERE id = ? AND assigned_node_id = ?
					  AND status IN ('scanning','downloading','extracting','uploading')
					  AND lease_until > 0 AND lease_until < ?`,
					now, et.id, et.nodeID, now)
			}
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil // 已被續租或結算，不碰任何項目
			}
			reclaimed = true

			if et.cfg.KeepLocal {
				_, err = tx.ExecContext(ctx, `UPDATE task_items SET
					status = CASE
						WHEN status = 'downloading' THEN 'failed_dl'
						WHEN status = 'extracting' THEN 'failed_ex'
						WHEN status = 'uploading' THEN 'failed_up'
						ELSE status
					END,
					error = CASE
						WHEN status IN ('downloading','extracting','uploading') THEN '子節點心跳逾時，已暫停等待恢復'
						ELSE error
					END,
					updated_at = ?
					WHERE task_id = ? AND status IN ('downloading','extracting','uploading')`, now, et.id)
				return err
			}
			// keep_local=false 跨機重派：舊節點磁碟上的未完成中間檔在新節點不存在，
			// 所有未完成（非 done / skipped）項目須重置為 pending 並清空舊本機路徑。
			_, err = tx.ExecContext(ctx, `UPDATE task_items SET
				status = 'pending', local_path = '', extracted_dir = '', part_offset = 0,
				error = '原執行子節點離線，已重置等待其他節點重新處理',
				updated_at = ?
				WHERE task_id = ? AND status NOT IN ('done','skipped')`, now, et.id)
			return err
		})
		if reclaimed {
			s.log.Warn("已回收過期子節點任務租約", "task_id", et.id, "node_id", et.nodeID, "keep_local", et.cfg.KeepLocal)
		}
	}
}

// ── 內部輔助函式 ──

func (s *Service) loadBoundAccountsMap(ctx context.Context) map[string][]BoundAccountBrief {
	out := make(map[string][]BoundAccountBrief)
	rows, err := s.db.QueryContext(ctx, `SELECT id, label, COALESCE(phone,''), COALESCE(username,''), enabled, COALESCE(bound_node_id,'')
		FROM accounts WHERE COALESCE(bound_node_id,'') != '' ORDER BY id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var (
			b       BoundAccountBrief
			enabled int
			nodeID  string
		)
		if err := rows.Scan(&b.ID, &b.Label, &b.Phone, &b.Username, &enabled, &nodeID); err == nil {
			b.Enabled = enabled != 0
			out[nodeID] = append(out[nodeID], b)
		}
	}
	return out
}

type nodeScanner interface {
	Scan(dest ...any) error
}

func scanNode(sc nodeScanner) (Node, error) {
	var (
		n        Node
		tagsJSON string
		capsJSON string
	)
	err := sc.Scan(&n.ID, &n.Name, &n.Status, &n.Version, &n.OSArch, &n.IPAddr,
		&tagsJSON, &capsJSON, &n.MaxConcurrent, &n.RunningCount, &n.FreeBytes, &n.TotalBytes,
		&n.PendingCommand, &n.LastError, &n.LastHeartbeatAt, &n.CreatedAt, &n.UpdatedAt)
	if err != nil {
		return Node{}, err
	}
	_ = json.Unmarshal([]byte(tagsJSON), &n.Tags)
	if n.Tags == nil {
		n.Tags = []string{}
	}
	_ = json.Unmarshal([]byte(capsJSON), &n.Capabilities)
	if n.Capabilities == nil {
		n.Capabilities = []string{}
	}
	return n, nil
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomPrefixedToken(prefix string, byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

func normalizeStringSlice(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		v := strings.TrimSpace(s)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
