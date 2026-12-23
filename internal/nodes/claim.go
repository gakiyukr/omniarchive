package nodes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/upload"
)

// ClaimForNode 依節點狀態、能力、標籤、剩餘空間與該節點專屬綁定的 Telegram 帳號，
// 原子領取一筆合適的 PENDING 任務並組裝最小權限執行工單（JobBundle）。
func (s *Service) ClaimForNode(ctx context.Context, nodeID string, req ClaimRequest) (*JobBundle, error) {
	node, err := s.Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if node.Status != StatusOnline {
		return nil, nil // draining / disabled / offline 不領新單
	}
	if req.RunningCount >= node.MaxConcurrent {
		return nil, nil // 已達併發槽位上限
	}

	// 合併節點回報能力集合（即時請求優先，回退 DB 紀錄）
	caps := req.Capabilities
	if len(caps) == 0 {
		caps = node.Capabilities
	}
	capSet := make(map[string]bool, len(caps))
	for _, c := range caps {
		capSet[strings.ToLower(strings.TrimSpace(c))] = true
	}
	tagSet := make(map[string]bool, len(node.Tags))
	for _, t := range node.Tags {
		tagSet[strings.ToLower(strings.TrimSpace(t))] = true
	}

	// 預先查詢：1) 綁定給此節點的啟用 TG 帳號；2) 此節點目前活躍任務已佔用的 TG 帳號（避免同機雙 Client 共用同一 auth_key）；
	// 3) 預設 MediaFire 下載引擎（在開啟 tasks 查詢結果集前讀完，杜絕 SQLite MaxOpenConns=1 嵌套死鎖！）
	var boundAccounts []service.Account
	if s.accounts != nil {
		boundAccounts, _ = s.accounts.BoundEnabledAccounts(ctx, nodeID)
	}
	boundByID := make(map[int64]service.Account, len(boundAccounts))
	for _, acc := range boundAccounts {
		boundByID[acc.ID] = acc
	}
	busyAccIDs := s.busyAccountIDsForNode(ctx, nodeID)
	defaultMFEngine := external.NormalizeMediaFireEngine(s.readSettingString(ctx, "mediafire.engine"))

	// 檢查最低磁碟空間門檻
	minFree := s.cfg.Limits.MinFreeSpaceMB << 20

	// 以游標分批掃描待處理任務。單批只看最舊固定筆數會在隊頭塞滿「本節點不能領」
	// （upload/local_process、pin 到別台、缺能力或帳號）時讓後方可領任務永遠看不到，
	// 因此每批取更多筆並在批內無可領結果時繼續往後推進，最多掃 maxClaimScan 筆。
	type rawCand struct {
		id  int64
		tt  tasks.TaskType
		cfg tasks.Config
	}
	var scanned []rawCand
	const (
		claimScanBatch = 256
		maxClaimScan   = 4096
	)
	cursor := int64(0)
	for len(scanned) < maxClaimScan {
		rows, err := s.db.QueryContext(ctx, `SELECT id, type, COALESCE(config,'{}')
			FROM tasks
			WHERE status = 'pending' AND COALESCE(assigned_node_id,'') = '' AND id > ?
			ORDER BY id ASC LIMIT ?`, cursor, claimScanBatch)
		if err != nil {
			return nil, err
		}
		batch := 0
		for rows.Next() {
			var (
				id      int64
				typeStr string
				cfgJSON string
			)
			if err := rows.Scan(&id, &typeStr, &cfgJSON); err != nil {
				continue
			}
			var cfg tasks.Config
			_ = json.Unmarshal([]byte(cfgJSON), &cfg)
			scanned = append(scanned, rawCand{id: id, tt: tasks.TaskType(typeStr), cfg: cfg})
			cursor = id
			batch++
		}
		_ = rows.Close()
		if batch < claimScanBatch {
			break // 已無更多待處理任務
		}
	}

	type cand struct {
		id    int64
		tt    tasks.TaskType
		cfg   tasks.Config
		accID int64
	}
	var candidates []cand
	for _, sc := range scanned {
		tt := sc.tt
		cfg := sc.cfg

		// 本地解壓／上傳與補上傳任務的實體檔案位於中控本機磁碟，絕不派給遠端節點
		if tt == tasks.TypeLocalProcess || tt == tasks.TypeUpload {
			continue
		}

		// 1. 節點路由策略匹配
		policy := strings.ToLower(strings.TrimSpace(cfg.NodePolicy))
		targetNode := strings.TrimSpace(cfg.TargetNodeID)
		if policy == tasks.NodePolicyLocal || (policy == tasks.NodePolicyPin && targetNode == "local") {
			continue
		}
		if policy == tasks.NodePolicyPin && targetNode != "" && targetNode != nodeID {
			continue
		}
		if policy == tasks.NodePolicyTag && len(cfg.TargetTags) > 0 {
			matched := true
			for _, reqTag := range cfg.TargetTags {
				if !tagSet[strings.ToLower(strings.TrimSpace(reqTag))] {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}

		// 2. 節點工具能力匹配
		needUpload := (cfg.AutoUpload && strings.TrimSpace(cfg.TargetRemote) != "") || tt == tasks.TypeTransfer
		if needUpload && !capSet["rclone"] {
			continue
		}
		if cfg.Extract && !capSet["7z"] {
			continue
		}
		if tt == tasks.TypeYtdlp && !capSet["ytdlp"] {
			continue
		}
		if tt == tasks.TypeMediaFire {
			eng := external.NormalizeMediaFireEngine(cfg.MediaFireEngine)
			if eng == "" {
				eng = defaultMFEngine
			}
			if eng == external.MediaFireEngineChrome && !capSet["chrome"] {
				continue
			}
		}

		// 3. 磁碟空間門檻（跨雲互傳與流式直傳不需本地大空間）
		needDisk := tt != tasks.TypeTransfer && !cfg.Stream
		if needDisk && minFree > 0 && req.FreeBytes > 0 && req.FreeBytes < minFree {
			continue
		}

		// 4. Telegram 任務強制驗證單一節點綁定帳號且同帳號不可於單節點併發雙連線
		var chosenAccID int64
		if !tasks.IsNonMTProtoTask(tt) {
			if cfg.TargetAccountID > 0 {
				if _, ok := boundByID[cfg.TargetAccountID]; !ok {
					continue // 指定帳號並未綁定在此節點
				}
				if busyAccIDs[cfg.TargetAccountID] {
					continue // 該帳號正有進行中的任務，等待完成以防同機雙 MTProto Client 衝突
				}
				chosenAccID = cfg.TargetAccountID
			} else {
				var best *service.Account
				for i := range boundAccounts {
					a := &boundAccounts[i]
					if busyAccIDs[a.ID] {
						continue
					}
					if best == nil || a.LastUsedAt < best.LastUsedAt {
						best = a
					}
				}
				if best == nil {
					continue // 此節點沒有空閒的綁定 Telegram 帳號
				}
				chosenAccID = best.ID
			}
		}

		candidates = append(candidates, cand{id: sc.id, tt: tt, cfg: cfg, accID: chosenAccID})
	}

	// 嘗試原子領取第一個符合的任務
	for _, c := range candidates {
		start, err := s.tasksSvc.InferStartStatus(ctx, c.id)
		if err != nil {
			continue
		}
		if c.tt == tasks.TypeTransfer {
			start = tasks.StatusUploading
		}
		if start == tasks.StatusCompleted {
			continue
		}
		now := time.Now().UnixMilli()
		leaseUntil := now + LeaseTTL.Milliseconds()
		phase := tasks.PhaseOfStatus(start)

		res, err := s.db.ExecContext(ctx, `UPDATE tasks SET
			status = ?, phase = ?,
			assigned_node_id = ?, lease_until = ?,
			account_id = CASE WHEN ? > 0 THEN ? ELSE account_id END,
			started_at = COALESCE(NULLIF(started_at, 0), ?),
			updated_at = ?
			WHERE id = ? AND status = 'pending' AND COALESCE(assigned_node_id,'') = ''`,
			string(start), phase, nodeID, leaseUntil,
			c.accID, c.accID, now, now, c.id)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue // 已被其他節點或本機搶先領走
		}

		bundle, err := s.buildJobBundle(ctx, c.id, nodeID, c.accID)
		if err != nil {
			s.log.Warn("組裝子節點工單失敗，退回任務", "task_id", c.id, "node_id", nodeID, "error", err)
			// 退回 pending 而非 failed：帳號改綁、節點能力暫缺等屬可恢復狀態，
			// 直接判死會逼使用者手動 retry。attempts 累加並在超過上限時才標失敗，
			// 避免壞任務在掃描迴圈中無限重試。
			now := time.Now().UnixMilli()
			_, _ = s.db.ExecContext(ctx, `UPDATE tasks SET
				status = CASE WHEN attempts + 1 >= 5 THEN 'failed' ELSE 'pending' END,
				phase = '', assigned_node_id = '', lease_until = 0,
				attempts = attempts + 1,
				error = ?, error_code = ?, updated_at = ? WHERE id = ?`,
				fmt.Sprintf("派發至子節點失敗：%v", err), string(errcode.NodeDispatchFailed), now, c.id)
			return nil, nil
		}

		if c.accID > 0 && s.accounts != nil {
			s.accounts.MarkUsed(ctx, c.accID)
		}
		s.recordNodeEvent(ctx, c.id, node.Name, "info", "NODE_CLAIMED",
			fmt.Sprintf("任務已派發給子節點「%s」(%s)", node.Name, nodeID))
		return bundle, nil
	}

	return nil, nil
}

// buildJobBundle 組裝最小權限執行工單。
func (s *Service) buildJobBundle(ctx context.Context, taskID int64, nodeID string, accID int64) (*JobBundle, error) {
	t, err := s.tasksSvc.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	items, err := s.loadBundleItems(ctx, taskID)
	if err != nil {
		return nil, err
	}

	// 1. 裁剪最小 rclone.conf 片段（僅含 target_remote / source_remote 及其上游）
	var rcloneINI string
	needRclone := (t.Config.AutoUpload && strings.TrimSpace(t.Config.TargetRemote) != "") ||
		t.Type == tasks.TypeTransfer
	if needRclone {
		ini, err := s.extractRcloneINI(ctx, t.Config.TargetRemote, t.Config.SourceRemote)
		if err != nil {
			return nil, err
		}
		rcloneINI = ini
	}

	// 2. 彙整本任務解壓密碼明文候選（手動密碼由中控解密後放記憶體候選清單，不傳加密密文給子節點）
	var pwList []tasks.PasswordCandidate
	if t.Config.Extract {
		if strings.TrimSpace(t.Config.ManualPasswordsEnc) != "" {
			manualList, derr := tasks.DecryptManualPasswords(s.key, t.Config.ManualPasswordsEnc)
			if derr != nil {
				return nil, fmt.Errorf("解密任務手動解壓密碼失敗: %w", derr)
			}
			for _, p := range manualList {
				pwList = append(pwList, tasks.PasswordCandidate{ID: 0, Password: p})
			}
		}
		if len(t.Config.PasswordIDs) > 0 && s.passwords != nil {
			vaultList, perr := s.passwords.PasswordCandidates(ctx, t.Config.PasswordIDs)
			if perr != nil {
				return nil, fmt.Errorf("讀取密碼庫候選失敗: %w", perr)
			}
			pwList = append(pwList, vaultList...)
		}
	}

	// 下發副本清除中控專用密文欄位（子節點沒有中控 masterKey，改由 bundle.Passwords 直接提供）
	taskCopy := *t
	taskCopy.Config.ManualPasswordsEnc = ""

	// 3. 精選白名單設定（含僅限本任務的單一外部代理；絕不下發管理員雜湊或完整代理列表）
	settingsMap := s.buildTaskSettings(ctx, t.Config)

	bundle := &JobBundle{
		Task:            taskCopy,
		Items:           items,
		RcloneINI:       rcloneINI,
		Passwords:       pwList,
		Settings:        settingsMap,
		LeaseTTLSeconds: int(LeaseTTL.Seconds()),
	}

	// 4. 若為 Telegram 任務，導出綁定給本節點的單一帳號 Session + 全部涉及聊天 access_hash + 消息元資料
	if !tasks.IsNonMTProtoTask(t.Type) {
		if accID <= 0 || s.accounts == nil {
			return nil, errors.New("Telegram 任務缺少綁定到此節點的可用帳號")
		}
		exp, err := s.accounts.ExportForNode(ctx, accID, nodeID)
		if err != nil {
			return nil, fmt.Errorf("導出節點專屬 Telegram 帳號失敗: %w", err)
		}
		bundle.TelegramAccount = exp
		bundle.TelegramChats = s.loadBundleChats(ctx, t, items, accID)
		bundle.TelegramMessages = s.loadBundleMessages(ctx, taskID)
	}

	return bundle, nil
}

// extractRcloneINI 從中控 rclone.conf 僅擷取本任務所需的 Remote 區段。
func (s *Service) extractRcloneINI(ctx context.Context, remotes ...string) (string, error) {
	mode := s.cfg.Upload.ConfigMode
	if v := s.readSettingString(ctx, "upload.config_mode"); v != "" {
		mode = v
	}
	rclonePath := strings.TrimSpace(s.cfg.Upload.RclonePath)
	if v := strings.TrimSpace(s.readSettingString(ctx, "upload.rclone_path")); v != "" {
		rclonePath = v
	}
	if eff, ok := external.ResolveEffectiveToolPath(external.ToolRclone, s.cfg.Storage.DataDir, rclonePath); ok {
		rclonePath = eff
	}
	client, err := upload.NewClient(upload.Config{
		Path:             rclonePath,
		Mode:             mode,
		RcloneConfigPath: s.cfg.Upload.RcloneConfigPath,
	})
	if err != nil {
		return "", fmt.Errorf("初始化中控 rclone 客戶端失敗: %w", err)
	}
	cfgPath, err := client.ConfigFilePath(ctx)
	if err != nil {
		return "", fmt.Errorf("定位中控 rclone.conf 失敗: %w", err)
	}
	raw, exists, err := upload.LoadConfigFile(cfgPath)
	if err != nil {
		return "", err
	}
	if !exists || strings.TrimSpace(raw) == "" {
		return "", errors.New("中控尚未配置 rclone.conf，無法派發上傳任務")
	}
	doc, err := upload.ParseConfigINI(raw)
	if err != nil {
		return "", err
	}
	snippet := doc.ExtractSectionsINI(remotes...)
	if strings.TrimSpace(snippet) == "" {
		return "", fmt.Errorf("中控 rclone.conf 中找不到任務指定的 Remote（%s）", strings.Join(remotes, ", "))
	}
	return snippet, nil
}

// buildTaskSettings 建構下發給子節點的最小化設定白名單（不洩漏其他代理、本機二進位路徑與管理憑證）。
func (s *Service) buildTaskSettings(ctx context.Context, cfg tasks.Config) map[string]string {
	out := make(map[string]string)
	copyKeys := []string{
		"upload.bwlimit",
		"upload.transfers",
		"upload.retries",
		"archive.conflict_policy",
		"archive.save_metadata",
		"archive.filename_template",
		"mediafire.engine",
		"mediafire.chrome_mode",
		"mediafire.browser_timeout_sec",
		"mediafire.chrome_headless",
	}
	// ytdlp.proxies 與 aria2.rpc_url 刻意不下發：
	//   · 代理清單常含帳密，複製到每台節點等於把所有出口憑證外洩；
	//     節點所需的單一代理已由下方 external.proxies 依任務裁剪。
	//   · rpc_url 指向中控的 127.0.0.1，節點照用必定失敗；
	//     且 aria2.secret 不在白名單，即使位址可達也無法認證。
	// 節點端的 aria2 改由節點本機設定（或 Web 一鍵安裝的託管 daemon）提供。
	for _, k := range copyKeys {
		if v := s.readSettingRaw(ctx, k); v != "" {
			out[k] = v
		}
	}

	// 僅在任務實際需要代理（resolve_only / all）時，裁剪出該單一代理放入 external.proxies
	mode := strings.ToLower(strings.TrimSpace(cfg.ProxyMode))
	if mode == tasks.ProxyModeResolveOnly || mode == tasks.ProxyModeAll {
		rawList := s.readSettingRaw(ctx, "external.proxies")
		legacy := strings.TrimSpace(s.readSettingString(ctx, "external.proxy"))
		if legacy == "" {
			legacy = strings.TrimSpace(s.readSettingString(ctx, "mediafire.proxy"))
		}
		entries := external.ParseProxyListJSON(rawList, legacy)
		if entry, ok := external.ResolveProxyEntry(entries, cfg.ProxyID); ok && strings.TrimSpace(entry.URL) != "" {
			singleJSON, _ := json.Marshal([]external.ProxyEntry{entry})
			out["external.proxies"] = string(singleJSON)
		}
	}
	return out
}

// ReportProgress 接收子節點回報的執行進度與事件（於單一事務內嚴格驗證歸屬與活動狀態，防 TOCTOU）。
func (s *Service) ReportProgress(ctx context.Context, nodeID string, taskID int64, rep ProgressReport) error {
	nodeName := s.lookupNodeName(ctx, nodeID)
	now := time.Now().UnixMilli()
	leaseUntil := now + LeaseTTL.Milliseconds()

	err := s.db.WithTx(func(tx *sql.Tx) error {
		var (
			assignedNode string
			curStatus    string
		)
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(assigned_node_id,''), status FROM tasks WHERE id = ?`, taskID).
			Scan(&assignedNode, &curStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return tasks.ErrNotFound
			}
			return err
		}
		if assignedNode != nodeID || !tasks.Status(curStatus).Active() {
			return ErrLeaseMismatch
		}

		for _, it := range rep.Items {
			if _, err := upsertReportedItemTx(ctx, tx, taskID, it, now, false); err != nil {
				return err
			}
		}

		// 只允許在活動階段間推進狀態（不可越權從進度端點標終態）
		nextStatus := curStatus
		if st := tasks.Status(rep.Status); st.Active() {
			nextStatus = string(st)
		}
		nextPhase := rep.Phase
		if nextPhase == "" {
			nextPhase = tasks.PhaseOfStatus(tasks.Status(nextStatus))
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET
			status = ?, phase = ?, lease_until = ?,
			error = CASE WHEN ? != '' THEN ? ELSE error END,
			updated_at = ?
			WHERE id = ? AND assigned_node_id = ?`,
			nextStatus, nextPhase, leaseUntil, rep.Error, rep.Error, now, taskID, nodeID); err != nil {
			return err
		}

		for _, ev := range rep.Events {
			insertNodeEventTx(ctx, tx, taskID, nodeName, ev, now)
		}
		return nil
	})
	if err != nil {
		return err
	}
	_ = s.tasksSvc.RefreshCounters(ctx, taskID)
	return nil
}

// CompleteJob 接收子節點回報的最終任務結果（事務內嚴格驗權且具冪等性，避免重試導致重複插入 uploads/events）。
func (s *Service) CompleteJob(ctx context.Context, nodeID string, taskID int64, rep CompleteReport) error {
	nodeName := s.lookupNodeName(ctx, nodeID)
	now := time.Now().UnixMilli()

	var (
		curStatus      string
		alreadySettled bool
	)

	err := s.db.WithTx(func(tx *sql.Tx) error {
		var (
			assignedNode string
			leaseUntil   int64
		)
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(assigned_node_id,''), status, COALESCE(lease_until,0) FROM tasks WHERE id = ?`, taskID).
			Scan(&assignedNode, &curStatus, &leaseUntil); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return tasks.ErrNotFound
			}
			return err
		}
		if assignedNode != nodeID {
			return ErrLeaseMismatch
		}
		// 冪等保護：該節點已完成結算（lease_until==0 且已非活動狀態），網路重試直接成功返回，絕不重複寫入紀錄
		if leaseUntil == 0 && !tasks.Status(curStatus).Active() {
			alreadySettled = true
			return nil
		}

		itemIDMap := make(map[int64]int64, len(rep.Items))
		for _, it := range rep.Items {
			masterID, err := upsertReportedItemTx(ctx, tx, taskID, it, now, true)
			if err != nil {
				return err
			}
			if it.ID > 0 && masterID > 0 {
				itemIDMap[it.ID] = masterID
			}
		}

		for _, up := range rep.Uploads {
			var itemIDVal any
			if up.TaskItemID > 0 {
				if mapped, ok := itemIDMap[up.TaskItemID]; ok {
					itemIDVal = mapped
				} else {
					itemIDVal = up.TaskItemID
				}
			}
			createdAt := up.CreatedAt
			if createdAt <= 0 {
				createdAt = now
			}
			updatedAt := up.UpdatedAt
			if updatedAt <= 0 {
				updatedAt = now
			}
			upErrCode := strings.TrimSpace(up.ErrorCode)
			if up.Error != "" && upErrCode == "" {
				upErrCode = string(errcode.ClassifyMessage(up.Error, "upload"))
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO uploads
				(task_item_id, task_id, remote_name, remote_path, status, bytes_total, bytes_done, speed_bps, attempts, error, error_code, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				itemIDVal, taskID, up.RemoteName, up.RemotePath, up.Status,
				up.BytesTotal, up.BytesDone, up.SpeedBPS, max(up.Attempts, 1), up.Error, upErrCode, createdAt, updatedAt)
			if err != nil {
				return err
			}
		}

		for _, f := range rep.Files {
			if strings.TrimSpace(f.MediaKey) == "" {
				continue
			}
			// 保護既有他節點本機檔案：若原記錄歸屬其他節點（例如中控本機）且持有實體 local_path，
			// 本次子節點回報空 local_path（keep_local=false）時絕不清空既有路徑或篡改 node_id。
			_, _ = tx.ExecContext(ctx, `INSERT INTO files
				(media_key, content_hash, file_name, file_size, mime_type, local_path, upload_status, remote_name, remote_path, node_id, ref_count, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
				ON CONFLICT(media_key) DO UPDATE SET
				content_hash = COALESCE(NULLIF(excluded.content_hash,''), files.content_hash),
				file_name = COALESCE(NULLIF(excluded.file_name,''), files.file_name),
				file_size = CASE WHEN excluded.file_size > 0 THEN excluded.file_size ELSE files.file_size END,
				local_path = CASE
					WHEN COALESCE(excluded.local_path,'') != '' THEN excluded.local_path
					WHEN COALESCE(files.node_id,'') = excluded.node_id THEN ''
					ELSE files.local_path
				END,
				upload_status = CASE
					WHEN excluded.upload_status = 'uploaded' THEN 'uploaded'
					WHEN files.upload_status = 'uploaded' THEN 'uploaded'
					ELSE excluded.upload_status
				END,
				remote_name = COALESCE(NULLIF(excluded.remote_name,''), files.remote_name),
				remote_path = COALESCE(NULLIF(excluded.remote_path,''), files.remote_path),
				node_id = CASE
					WHEN COALESCE(excluded.local_path,'') != '' THEN excluded.node_id
					ELSE files.node_id
				END,
				updated_at = excluded.updated_at`,
				f.MediaKey, f.ContentHash, f.FileName, f.FileSize, f.MimeType,
				f.LocalPath, f.UploadStatus, f.RemoteName, f.RemotePath, nodeID, now, now)
		}

		for _, ev := range rep.Events {
			insertNodeEventTx(ctx, tx, taskID, nodeName, ev, now)
		}
		// 注意：此處刻意不清除 lease_until。終態推進在事務外進行，若先清租約再推進失敗，
		// 任務會停在「活躍但租約為 0」的狀態——Reclaim 要求 lease_until > 0、RecoverForRestart
		// 只收 assigned_node_id='' 的任務，兩者都不會處理，形成永不回收的殭屍。
		// 正確順序：先推進終態（失敗則直接回錯讓節點重試），成功後再清租約。
		return nil
	})
	if err != nil {
		return err
	}
	if alreadySettled {
		return nil
	}

	// 更新密碼庫命中次數
	if s.passwords != nil {
		for _, pid := range rep.HitPasswordIDs {
			if pid > 0 {
				s.passwords.MarkPasswordSuccess(ctx, pid)
			}
		}
	}

	_ = s.tasksSvc.RefreshCounters(ctx, taskID)

	// 若任務在中控尚未被使用者提前暫停或取消，則以 tasksSvc.Transition 推進至最終狀態
	// （自動觸發 Webhook / Bot 通知）。失敗必須回錯：節點會重試回報，而租約仍有效，
	// 不會留下「活躍但租約已清」的殭屍任務。
	cur := tasks.Status(curStatus)
	if cur.Active() {
		target := tasks.Status(strings.ToLower(strings.TrimSpace(rep.FinalStatus)))
		switch target {
		case tasks.StatusCompleted, tasks.StatusFailed, tasks.StatusPaused, tasks.StatusCancelled:
		default:
			target = tasks.StatusFailed
		}
		if err := s.tasksSvc.Transition(ctx, taskID, target, rep.Error); err != nil {
			return err
		}
	}

	// 終態已落庫，才清除租約（保留 assigned_node_id 以便任務列表顯示由哪個節點執行完畢）
	_, _ = s.db.ExecContext(ctx,
		`UPDATE tasks SET lease_until = 0, updated_at = ? WHERE id = ? AND assigned_node_id = ?`,
		time.Now().UnixMilli(), taskID, nodeID)
	return nil
}

// ── 工單資料讀取輔助 ──

func (s *Service) busyAccountIDsForNode(ctx context.Context, nodeID string) map[int64]bool {
	out := make(map[int64]bool)
	// 除了活動中任務，近期（一個租約週期內）曾被此節點使用過的帳號也要排除：
	// 使用者 Pause 後任務立即不再算「活動」，但節點要等下一次心跳（預設 5 秒）
	// 才會取消舊執行。這段窗口內若派新任務給同一帳號，同機就會出現兩個
	// MTProto Client 共用同一 auth_key（正是註解聲稱要防的 AUTH_KEY_DUPLICATED）。
	coolingSince := time.Now().Add(-LeaseTTL).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT COALESCE(account_id,0) FROM tasks
		WHERE assigned_node_id = ?
		  AND COALESCE(account_id,0) > 0
		  AND (
		        status IN ('scanning','downloading','extracting','uploading')
		     OR (lease_until > 0 AND lease_until > ?)
		     OR (updated_at > ? AND status IN ('paused','failed','cancelled'))
		  )`, nodeID, coolingSince, coolingSince)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil && id > 0 {
			out[id] = true
		}
	}
	return out
}

func (s *Service) loadBundleItems(ctx context.Context, taskID int64) ([]BundleItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, peer_type, peer_id, message_id,
		COALESCE(media_type,''), COALESCE(file_name,''), COALESCE(file_size,0),
		COALESCE(mime_type,''), COALESCE(media_key,''), COALESCE(source_url,''),
		status, COALESCE(skip_reason,''), COALESCE(local_path,''), COALESCE(part_offset,0),
		COALESCE(archive_format,''), COALESCE(format_mismatch,0),
		COALESCE(extracted_dir,''), COALESCE(content_hash,''), COALESCE(metadata_json,'')
		FROM task_items WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BundleItem
	for rows.Next() {
		var (
			it       BundleItem
			mismatch int
		)
		if err := rows.Scan(&it.ID, &it.PeerType, &it.PeerID, &it.MessageID,
			&it.MediaType, &it.FileName, &it.FileSize, &it.MimeType, &it.MediaKey, &it.SourceURL,
			&it.Status, &it.SkipReason, &it.LocalPath, &it.PartOffset,
			&it.ArchiveFormat, &mismatch, &it.ExtractedDir, &it.ContentHash, &it.MetadataJSON); err != nil {
			return nil, err
		}
		it.FormatMismatch = mismatch != 0
		out = append(out, it)
	}
	return out, rows.Err()
}

// loadBundleChats 載入任務主 peer 與全部 task_items 涉及的不重複 peer 聊天快照（支援訊息＋評論區混合任務）。
func (s *Service) loadBundleChats(ctx context.Context, t *tasks.Task, items []BundleItem, accID int64) []BundleChat {
	type peerKey struct {
		pt string
		id int64
	}
	seen := make(map[peerKey]bool)
	var keys []peerKey
	add := func(pt string, id int64) {
		if pt == "" || id == 0 {
			return
		}
		k := peerKey{pt: pt, id: id}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	add(t.PeerType, t.PeerID)
	for _, it := range items {
		add(it.PeerType, it.PeerID)
	}
	out := make([]BundleChat, 0, len(keys))
	for _, k := range keys {
		var c BundleChat
		err := s.db.QueryRowContext(ctx, `SELECT
			peer_type, peer_id, title, COALESCE(username,''), COALESCE(access_hash,0), COALESCE(chat_kind,'')
			FROM chats WHERE peer_type = ? AND peer_id = ?`, k.pt, k.id).
			Scan(&c.PeerType, &c.PeerID, &c.Title, &c.Username, &c.AccessHash, &c.ChatKind)
		if err != nil {
			continue
		}
		if accID > 0 {
			var accHash int64
			if err := s.db.QueryRowContext(ctx,
				`SELECT COALESCE(access_hash,0) FROM account_chats WHERE account_id = ? AND peer_type = ? AND peer_id = ?`,
				accID, k.pt, k.id).Scan(&accHash); err == nil {
				c.AccountAccessHash = accHash
			}
		}
		out = append(out, c)
	}
	return out
}

func (s *Service) loadBundleMessages(ctx context.Context, taskID int64) []BundleMessage {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT
		m.peer_type, m.peer_id, m.message_id, m.date,
		COALESCE(m.text,''), COALESCE(m.media_type,''), COALESCE(m.file_name,''),
		COALESCE(m.file_size,0), COALESCE(m.mime_type,''), COALESCE(m.media_key,''), COALESCE(m.media_group_id,'')
		FROM messages m
		INNER JOIN task_items ti ON ti.peer_type = m.peer_type AND ti.peer_id = m.peer_id AND ti.message_id = m.message_id
		WHERE ti.task_id = ?`, taskID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []BundleMessage
	for rows.Next() {
		var m BundleMessage
		if err := rows.Scan(&m.PeerType, &m.PeerID, &m.MessageID, &m.Date,
			&m.Text, &m.MediaType, &m.FileName, &m.FileSize, &m.MimeType, &m.MediaKey, &m.MediaGroupID); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) readSettingRaw(ctx context.Context, key string) string {
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&raw); err != nil {
		return ""
	}
	return strings.TrimSpace(raw)
}

func (s *Service) readSettingString(ctx context.Context, key string) string {
	raw := s.readSettingRaw(ctx, key)
	if raw == "" {
		return ""
	}
	var out string
	if json.Unmarshal([]byte(raw), &out) == nil {
		return out
	}
	return strings.Trim(raw, `"`)
}

func (s *Service) lookupNodeName(ctx context.Context, nodeID string) string {
	var name string
	if err := s.db.QueryRowContext(ctx, "SELECT name FROM nodes WHERE id = ?", nodeID).Scan(&name); err == nil && name != "" {
		return name
	}
	return nodeID
}

// recordNodeEvent 以真實 events Schema（ts, level, task_id, type, payload）寫入子節點系統事件。
func (s *Service) recordNodeEvent(ctx context.Context, taskID int64, nodeName, level, evType, msg string) {
	payloadBytes, _ := json.Marshal(map[string]any{
		"node":    nodeName,
		"message": msg,
	})
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, ?, ?, ?, ?)`,
		time.Now().UnixMilli(), level, taskID, evType, string(payloadBytes))
}

func insertNodeEventTx(ctx context.Context, tx *sql.Tx, taskID int64, nodeName string, ev EventReport, fallbackTS int64) {
	ts := ev.TS
	if ts <= 0 {
		ts = fallbackTS
	}
	lvl := strings.TrimSpace(ev.Level)
	if lvl == "" {
		lvl = "info"
	}
	evType := strings.TrimSpace(ev.Type)
	if evType == "" {
		evType = "node_event"
	}
	// 嘗試將節點名稱併入原始 JSON payload，保持既有事件解讀器相容
	payloadStr := strings.TrimSpace(ev.Payload)
	var obj map[string]any
	if payloadStr != "" && json.Unmarshal([]byte(payloadStr), &obj) == nil && obj != nil {
		obj["node"] = nodeName
		if b, err := json.Marshal(obj); err == nil {
			payloadStr = string(b)
		}
	} else {
		if b, err := json.Marshal(map[string]any{"node": nodeName, "message": payloadStr}); err == nil {
			payloadStr = string(b)
		}
	}
	_, _ = tx.ExecContext(ctx,
		`INSERT INTO events (ts, level, task_id, type, payload) VALUES (?, ?, ?, ?, ?)`,
		ts, lvl, taskID, evType, payloadStr)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// upsertReportedItemTx 將子節點回報的項目狀態同步至中控資料庫：
//   - 若為子節點解壓後動態展開的子項目（peer_type='extracted'），以 (task_id, peer_type, peer_id, message_id)
//     執行 UPSERT 並回傳中控端的真實 task_items.id（供後續映射 uploads.task_item_id）；
//   - 一般下發項目直接依 (id, task_id) 更新。
func upsertReportedItemTx(ctx context.Context, tx *sql.Tx, taskID int64, it ItemReport, now int64, overwriteEmptyLocal bool) (int64, error) {
	itemErrCode := strings.TrimSpace(it.ErrorCode)
	if it.Error != "" && itemErrCode == "" {
		itemErrCode = string(errcode.ClassifyMessage(it.Error, it.Status))
	}
	if it.PeerType == tasks.PeerTypeExtracted && it.PeerID > 0 && it.MessageID > 0 {
		status := strings.TrimSpace(it.Status)
		if status == "" {
			status = string(tasks.ItemDownloaded)
		}
		archFmt := strings.TrimSpace(it.ArchiveFormat)
		if archFmt == "" {
			archFmt = "none"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type,
			 media_key, source_url, status, skip_reason, local_path, part_offset, archive_format,
			 format_mismatch, extracted_dir, content_hash, error, error_code, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, '', '', '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(task_id, peer_type, peer_id, message_id) DO UPDATE SET
			media_type = CASE WHEN excluded.media_type != '' THEN excluded.media_type ELSE task_items.media_type END,
			file_name = CASE WHEN excluded.file_name != '' THEN excluded.file_name ELSE task_items.file_name END,
			file_size = CASE WHEN excluded.file_size > 0 THEN excluded.file_size ELSE task_items.file_size END,
			status = COALESCE(NULLIF(excluded.status,''), task_items.status),
			skip_reason = excluded.skip_reason,
			local_path = CASE WHEN ? = 1 OR excluded.local_path != '' THEN excluded.local_path ELSE task_items.local_path END,
			part_offset = excluded.part_offset,
			extracted_dir = excluded.extracted_dir,
			content_hash = CASE WHEN excluded.content_hash != '' THEN excluded.content_hash ELSE task_items.content_hash END,
			error = excluded.error,
			error_code = excluded.error_code,
			updated_at = excluded.updated_at`,
			taskID, it.PeerType, it.PeerID, it.MessageID, it.MediaType, it.FileName, it.FileSize,
			status, it.SkipReason, it.LocalPath, it.PartOffset, archFmt,
			boolInt(it.FormatMismatch), it.ExtractedDir, it.ContentHash, it.Error, itemErrCode, now, now,
			boolInt(overwriteEmptyLocal)); err != nil {
			return 0, err
		}
		var masterID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM task_items WHERE task_id = ? AND peer_type = ? AND peer_id = ? AND message_id = ?`,
			taskID, it.PeerType, it.PeerID, it.MessageID).Scan(&masterID); err != nil {
			return 0, err
		}
		return masterID, nil
	}

	if it.ID <= 0 {
		return 0, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_items SET
		status = COALESCE(NULLIF(?,''), status),
		skip_reason = ?,
		file_name = CASE WHEN ? != '' THEN ? ELSE file_name END,
		file_size = CASE WHEN ? > 0 THEN ? ELSE file_size END,
		part_offset = ?,
		local_path = CASE WHEN ? = 1 OR ? != '' THEN ? ELSE local_path END,
		extracted_dir = ?,
		archive_format = CASE WHEN ? != '' THEN ? ELSE archive_format END,
		format_mismatch = CASE WHEN ? = 1 THEN 1 ELSE format_mismatch END,
		content_hash = CASE WHEN ? != '' THEN ? ELSE content_hash END,
		error = ?,
		error_code = ?,
		updated_at = ?
		WHERE id = ? AND task_id = ?`,
		it.Status,
		it.SkipReason,
		it.FileName, it.FileName,
		it.FileSize, it.FileSize,
		it.PartOffset,
		boolInt(overwriteEmptyLocal), it.LocalPath, it.LocalPath,
		it.ExtractedDir,
		it.ArchiveFormat, it.ArchiveFormat,
		boolInt(it.FormatMismatch),
		it.ContentHash, it.ContentHash,
		it.Error, itemErrCode, now, it.ID, taskID); err != nil {
		return 0, err
	}
	return it.ID, nil
}
