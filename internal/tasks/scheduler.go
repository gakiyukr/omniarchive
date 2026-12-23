package tasks

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// Scheduler 為任務調度器：啟動時恢復未完成任務（§6.4），定時掃描 PENDING
// 並依併發上限分派 Worker；附帶事件保留策略清理。
//
// 併發語意：maxConcurrent 為「同時執行的任務數」上限（任務內的單檔
// 分塊併發由 gotd downloader WithThreads 控制，兩層各自獨立）。
// 任務領取經 Service.Claim 原子操作，多 Worker 競爭安全。
type Scheduler struct {
	mgr           *telegram.Manager
	svc           *Service
	worker        *Worker
	log           *slog.Logger
	interval      time.Duration // PENDING 掃描間隔
	maxConcurrent int
	wg            sync.WaitGroup
	// inFlight 追蹤已派發但尚未結束的 taskID，防止多併發槽位在 Worker 尚未
	// 執行 Claim 之前重複撈出同一個 PENDING 任務並佔滿所有槽位。
	inFlightMu sync.Mutex
	inFlight   map[int64]bool
	// eventsRetention 為事件保留時長（超過即清理；0 = 不清理）
	eventsRetention time.Duration
	// canFetch 報告當前是否有任何 MTProto 連線來源（全域 Manager 或已啟用
	// 賬號卡片）。nil 表示一律視為可用（向後相容）。false 時只分派
	// Telegraph / 純上傳任務，需要 MTProto 的任務保持 PENDING 待命，
	// 而不是被領取後立刻標 failed（填入憑證/restart 後即可自動執行）。
	canFetch func(context.Context) bool
	// localWorkerEnabled 控制中控本機是否領取任務（false = 純中控模式，僅派單給子節點）。
	// nil 表示預設啟用本機執行（向後相容）。
	localWorkerEnabled func(context.Context) bool
	// reclaimLeases 定時檢查離線子節點並回收過期任務租約（nil = 停用）。
	reclaimLeases func(context.Context)
	// canRunLocally 額外檢查指定任務是否允許在中控本機執行（例如驗證指定 TG 帳號是否綁定在遠端節點）。
	canRunLocally func(context.Context, TaskType, Config) bool
}

// SchedulerOptions 為調度器構建參數。
type SchedulerOptions struct {
	Worker          *Worker
	MaxConcurrent   int
	Interval        time.Duration
	EventsRetention time.Duration
	Log             *slog.Logger
	// CanFetch 報告是否有 MTProto 連線來源；nil = 一律可用。
	CanFetch func(context.Context) bool
	// LocalWorkerEnabled 動態回傳中控本機是否領取任務（false = 純中控模式）。
	LocalWorkerEnabled func(context.Context) bool
	// ReclaimLeases 定時回收失聯子節點的過期任務租約。
	ReclaimLeases func(context.Context)
	// CanRunLocally 判斷指定任務是否允許由中控本機執行。
	CanRunLocally func(context.Context, TaskType, Config) bool
}

// NewScheduler 建立調度器。
func NewScheduler(mgr *telegram.Manager, svc *Service, opt SchedulerOptions) *Scheduler {
	if opt.Interval <= 0 {
		opt.Interval = 5 * time.Second
	}
	if opt.MaxConcurrent <= 0 {
		opt.MaxConcurrent = 1
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	return &Scheduler{
		mgr:                mgr,
		svc:                svc,
		worker:             opt.Worker,
		log:                opt.Log,
		interval:           opt.Interval,
		maxConcurrent:      opt.MaxConcurrent,
		inFlight:           make(map[int64]bool),
		eventsRetention:    opt.EventsRetention,
		canFetch:           opt.CanFetch,
		localWorkerEnabled: opt.LocalWorkerEnabled,
		reclaimLeases:      opt.ReclaimLeases,
		canRunLocally:      opt.CanRunLocally,
	}
}

// Run 啟動調度迴圈（阻塞直到 ctx 取消）。
// 啟動即執行重啟恢復（架構 §6.4：活動任務回 PENDING、crash 殘留項目轉 failed_*）。
func (s *Scheduler) Run(ctx context.Context) error {
	// ── 啟動恢復 ──
	recovered, err := s.svc.RecoverForRestart(ctx)
	if err != nil {
		return err
	}
	if recovered > 0 {
		s.log.Info("重啟恢復完成", "pending_tasks", recovered)
	}

	slots := make(chan struct{}, s.maxConcurrent)

	cleanupTicker := time.NewTicker(time.Hour)
	defer cleanupTicker.Stop()
	if s.eventsRetention > 0 {
		s.cleanEvents(ctx) // 啟動即清一次
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	leaseTicker := time.NewTicker(15 * time.Second)
	defer leaseTicker.Stop()

	s.log.Info("調度器啟動", "max_concurrent", s.maxConcurrent, "interval", s.interval)
	for {
		select {
		case <-ctx.Done():
			// 等待在跑任務收尾（ctx 取消沿 Worker 傳遞，進度已持久化）
			s.wg.Wait()
			s.log.Info("調度器停止")
			return nil
		case <-cleanupTicker.C:
			if s.eventsRetention > 0 {
				s.cleanEvents(ctx)
			}
		case <-leaseTicker.C:
			if s.reclaimLeases != nil {
				s.reclaimLeases(ctx)
			}
		case <-ticker.C:
			s.dispatch(ctx, slots)
		}
	}
}

// dispatch 掃描 PENDING 任務並填入空閒槽位。
//
// 不需要 MTProto 的任務（Telegraph 圖片 / 純上傳）一律分派。需要 MTProto 的
// 任務則視 canFetch：
//   - 有全域 mgr 或已啟用賬號卡片 → 正常分派；
//   - 兩者皆無 → 保持 PENDING 待命，填入憑證／新增卡片後即可自動執行，
//     不會被領取後立刻標 failed。
func (s *Scheduler) dispatch(ctx context.Context, slots chan struct{}) {
	localEnabled := true
	if s.localWorkerEnabled != nil {
		localEnabled = s.localWorkerEnabled(ctx)
	}
	canFetch := true
	if s.canFetch != nil {
		canFetch = s.canFetch(ctx)
	}
	for {
		select {
		case slots <- struct{}{}:
		default:
			return // 全部槽位忙碌
		}

		taskID, ok := s.acquireNextPending(ctx, canFetch, localEnabled)
		if !ok {
			<-slots // 無任務可領，歸還槽位
			return
		}

		s.wg.Add(1)
		go func(id int64) {
			defer s.wg.Done()
			defer s.releaseInFlight(id)
			defer func() { <-slots }()
			// 任務 goroutine 使用派生 context：scheduler 停止時在跑任務同樣收尾
			if err := s.worker.RunTask(ctx, id); err != nil {
				s.log.Warn("任務執行異常", "task_id", id, "error", err)
				s.convergeFailedTask(ctx, id, err)
			}
		}(taskID)
	}
}

// convergeFailedTask 將 Worker 異常返回後仍停在活動狀態的任務收斂為 failed，
// 避免留下「沒有 worker 執行」的殭屍任務。關機（ctx 已取消）時保留 active，
// 由下次啟動的 RecoverForRestart 轉回 PENDING 續跑。
func (s *Scheduler) convergeFailedTask(ctx context.Context, taskID int64, runErr error) {
	if ctx.Err() != nil {
		return
	}
	bg := context.Background()
	t, err := s.svc.Get(bg, taskID)
	if err != nil || !t.Status.Active() {
		return
	}
	if err := s.svc.Transition(bg, taskID, StatusFailed, runErr.Error()); err != nil {
		s.log.Warn("任務異常收斂為 failed 失敗", "task_id", taskID, "error", err)
	}
}

// acquireNextPending 取出最舊且尚未被派發的 PENDING 任務 id 並標記為在途。
// 先不持鎖查候選，再鎖內篩選與登記，避免持鎖執行資料庫查詢。
func (s *Scheduler) acquireNextPending(ctx context.Context, canFetch, localEnabled bool) (int64, bool) {
	s.inFlightMu.Lock()
	inFlightCount := len(s.inFlight)
	s.inFlightMu.Unlock()

	limit := s.maxConcurrent + inFlightCount + 16
	if limit < 32 {
		limit = 32
	}
	candidates := s.pendingCandidates(ctx, canFetch, localEnabled, limit)
	if len(candidates) == 0 {
		return 0, false
	}

	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.inFlight == nil {
		s.inFlight = make(map[int64]bool)
	}
	for _, id := range candidates {
		if !s.inFlight[id] {
			s.inFlight[id] = true
			return id, true
		}
	}
	return 0, false
}

// releaseInFlight 在任務 goroutine 結束時移除在途標記。
func (s *Scheduler) releaseInFlight(id int64) {
	s.inFlightMu.Lock()
	delete(s.inFlight, id)
	s.inFlightMu.Unlock()
}

// pendingCandidates 取最舊的一批允許在中控本機執行的 PENDING 任務 id。
// - 純中控模式（localEnabled=false）僅領取必須在本機執行的任務（local_process 或明確指定 node_policy=local）；
// - 指定給遠端節點（pin!=local）或指定子節點標籤（tag）的任務，本機絕不領取；
// - canFetch=false 時只取不需要 MTProto 的任務（含 mediafire 與 local_process）。
func (s *Scheduler) pendingCandidates(ctx context.Context, canFetch, localEnabled bool, limit int) []int64 {
	rows, err := s.svc.db.QueryContext(ctx,
		`SELECT id, type, COALESCE(config,'{}') FROM tasks
		 WHERE status = 'pending' AND COALESCE(assigned_node_id,'') = ''
		 ORDER BY created_at LIMIT ?`, limit*2)
	if err != nil {
		return nil
	}
	type rawRow struct {
		id  int64
		tt  TaskType
		cfg Config
	}
	var scanned []rawRow
	for rows.Next() {
		var (
			id      int64
			typeStr string
			cfgJSON string
		)
		if err := rows.Scan(&id, &typeStr, &cfgJSON); err != nil {
			continue
		}
		var cfg Config
		_ = json.Unmarshal([]byte(cfgJSON), &cfg)
		scanned = append(scanned, rawRow{id: id, tt: TaskType(typeStr), cfg: cfg})
	}
	// SQLite 單連線池：必須在呼叫任何二次查詢回呼（如 canRunLocally）前先關閉結果集，杜絕連線池死鎖！
	_ = rows.Close()

	var ids []int64
	for _, r := range scanned {
		if !canFetch && !IsNonMTProtoTask(r.tt) {
			continue
		}
		policy := strings.ToLower(strings.TrimSpace(r.cfg.NodePolicy))
		targetNode := strings.TrimSpace(r.cfg.TargetNodeID)

		// local_process 與 upload 的檔案位於中控本機磁碟，一律由中控本機執行
		if r.tt != TypeLocalProcess && r.tt != TypeUpload {
			if policy == NodePolicyPin && targetNode != "" && targetNode != "local" {
				continue
			}
			if policy == NodePolicyTag && len(r.cfg.TargetTags) > 0 {
				continue
			}
			// 純中控模式：僅接明確指定中控本機（local / pin=local）的任務，其餘全交給子節點
			if !localEnabled && policy != NodePolicyLocal && !(policy == NodePolicyPin && targetNode == "local") {
				continue
			}
		}
		if s.canRunLocally != nil && !s.canRunLocally(ctx, r.tt, r.cfg) {
			continue
		}
		ids = append(ids, r.id)
		if len(ids) >= limit {
			break
		}
	}
	return ids
}

// cleanEvents 刪除超過保留期的事件（保留策略；架構 §5.6）。
func (s *Scheduler) cleanEvents(ctx context.Context) {
	cutoff := time.Now().Add(-s.eventsRetention).UnixMilli()
	res, err := s.svc.db.ExecContext(ctx,
		"DELETE FROM events WHERE ts < ?", cutoff)
	if err != nil {
		s.log.Warn("事件清理失敗", "error", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.log.Info("事件清理完成", "removed", n)
	}
}
