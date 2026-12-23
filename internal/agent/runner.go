package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/nodes"
	"github.com/gakiyukr/omniarchive/internal/selfupdate"
	"github.com/gakiyukr/omniarchive/internal/version"
)

// Runner 為子節點主執行迴圈：管理心跳續租、中控指令（取消／升級／安裝 Chrome）與併發領單。
type Runner struct {
	cfg      *Config
	client   *Client
	executor *Executor
	log      *slog.Logger

	mu            sync.Mutex
	inFlight      map[int64]context.CancelFunc
	maxConcurrent int
	nodeStatus    string
	lastCmdResult string

	chromeInstaller *external.ChromeInstaller
	restartWanted   atomic.Bool
	shuttingDown    atomic.Bool
}

// NewRunner 建立子節點主執行器。
func NewRunner(cfg *Config, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	client := NewClient(cfg.MasterURL, cfg.NodeID, cfg.NodeSecret)
	return &Runner{
		cfg:             cfg,
		client:          client,
		executor:        NewExecutor(cfg, client, log),
		log:             log,
		inFlight:        make(map[int64]context.CancelFunc),
		maxConcurrent:   cfg.MaxConcurrent,
		nodeStatus:      nodes.StatusOnline,
		chromeInstaller: external.NewChromeInstaller(),
	}
}

// RestartWanted 回報子節點是否因遠端升級完成而請求程序以非零碼重啟（交由 systemd 重拉）。
func (r *Runner) RestartWanted() bool {
	return r.restartWanted.Load()
}

// Run 啟動子節點直到 ctx 取消或遠端觸發自更新重啟。
func (r *Runner) Run(ctx context.Context) error {
	// 啟動前清理任何上次異常中斷殘留的工單暫存目錄與臨時憑證檔
	jobsRoot := filepath.Join(r.cfg.DataDir, "jobs")
	if err := os.RemoveAll(jobsRoot); err != nil && !os.IsNotExist(err) {
		r.log.Warn("清理殘留工單暫存目錄失敗", "dir", jobsRoot, "error", err)
	}
	_ = os.MkdirAll(jobsRoot, 0o700)
	_ = os.MkdirAll(r.cfg.FilesDir, 0o755)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var wg sync.WaitGroup

	// 立即送出首次心跳，讓中控秒級顯示上線
	r.sendHeartbeat(runCtx, cancelRun)

	hbTicker := time.NewTicker(time.Duration(r.cfg.HeartbeatSeconds) * time.Second)
	defer hbTicker.Stop()

	pollTicker := time.NewTicker(time.Duration(r.cfg.PollSeconds) * time.Second)
	defer pollTicker.Stop()

	r.log.Info("子節點 Agent 啟動完成",
		"node_id", r.cfg.NodeID,
		"master", r.cfg.MasterURL,
		"max_concurrent", r.cfg.MaxConcurrent,
		"version", version.Version)

	for {
		select {
		case <-runCtx.Done():
			r.shuttingDown.Store(true)
			r.cancelAllInFlight()
			wg.Wait()
			r.log.Info("子節點 Agent 已停止")
			return nil
		case <-hbTicker.C:
			r.sendHeartbeat(runCtx, cancelRun)
		case <-pollTicker.C:
			r.tryClaimAndRun(runCtx, &wg)
		}
	}
}

func (r *Runner) sendHeartbeat(ctx context.Context, cancelRun context.CancelFunc) {
	caps, _, _, _, _ := DetectTools(ctx, r.cfg)
	freeBytes := DiskFreeBytes(r.cfg.FilesDir)

	r.mu.Lock()
	runningIDs := make([]int64, 0, len(r.inFlight))
	for id := range r.inFlight {
		runningIDs = append(runningIDs, id)
	}
	cmdResult := r.lastCmdResult
	r.lastCmdResult = ""
	r.mu.Unlock()

	hbCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp, err := r.client.Heartbeat(hbCtx, nodes.HeartbeatRequest{
		Version:        version.Version,
		OSArch:         runtime.GOOS + "/" + runtime.GOARCH,
		Capabilities:   caps,
		RunningCount:   len(runningIDs),
		RunningTaskIDs: runningIDs,
		FreeBytes:      freeBytes,
		CommandResult:  cmdResult,
	})
	if err != nil {
		// 若本次回報失敗且原本有指令結果，留待下次補報
		if cmdResult != "" {
			r.mu.Lock()
			if r.lastCmdResult == "" {
				r.lastCmdResult = cmdResult
			}
			r.mu.Unlock()
		}
		r.log.Warn("子節點心跳失敗", "error", err)
		return
	}

	r.mu.Lock()
	if resp.MaxConcurrent > 0 {
		r.maxConcurrent = resp.MaxConcurrent
	}
	if resp.Status != "" {
		r.nodeStatus = resp.Status
	}
	for _, cid := range resp.CancelTaskIDs {
		if fn, ok := r.inFlight[cid]; ok && fn != nil {
			r.log.Info("收到中控中止指令，立即取消在途任務", "task_id", cid)
			fn()
		}
	}
	r.mu.Unlock()

	if resp.PendingCommand != "" {
		go r.handleRemoteCommand(ctx, resp.PendingCommand, cancelRun)
	}
}

func (r *Runner) handleRemoteCommand(ctx context.Context, cmd string, cancelRun context.CancelFunc) {
	r.log.Info("收到中控遠端維運指令", "command", cmd)
	switch cmd {
	case nodes.CmdUpgrade:
		upCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		upd := &selfupdate.Updater{
			CurrentVersion: version.Version,
		}
		res, err := upd.Apply(upCtx)
		if err != nil {
			r.setCmdResult(fmt.Sprintf("遠端升級失敗：%v", err))
			r.log.Warn("遠端升級失敗", "error", err)
			return
		}
		r.setCmdResult(fmt.Sprintf("已升級至 %s，正在重啟", res.LatestVersion))
		r.log.Info("遠端升級完成，準備優雅重啟", "latest", res.LatestVersion)
		r.restartWanted.Store(true)
		// 立即送一次心跳回報結果，隨後優雅退出交由 systemd 重啟
		r.sendHeartbeat(context.Background(), cancelRun)
		time.Sleep(500 * time.Millisecond)
		cancelRun()

	case nodes.CmdShutdown:
		// 中控已移除本節點：取消全部在途任務、回報結果後優雅停止。
		// 服務本身的停用與目錄清理留給管理員在子節點機器上處理；
		// 這裡只確保「不再有新任務開跑、手上任務確實中止」。
		r.setCmdResult("收到中控移除指令：已取消在途任務並停止 Agent")
		r.shuttingDown.Store(true)
		r.cancelAllInFlight()
		r.sendHeartbeat(context.Background(), cancelRun)
		time.Sleep(500 * time.Millisecond)
		r.log.Info("收到中控移除指令，子節點 Agent 停止（本機服務與資料需手動清理）")
		cancelRun()

	case nodes.CmdInstallChrome:
		_, err := r.chromeInstaller.Start(external.ChromeInstallRequest{
			DataDir:       r.cfg.DataDir,
			Variant:       external.ChromeVariantChrome,
			AutoConfigure: true,
		})
		if err != nil {
			r.setCmdResult(fmt.Sprintf("遠端安裝 Chrome 啟動失敗：%v", err))
			return
		}
		// 輪詢等待安裝結束後透過下次心跳回報結果
		for {
			time.Sleep(3 * time.Second)
			st := r.chromeInstaller.Status()
			switch st.Status {
			case "completed":
				r.setCmdResult(fmt.Sprintf("Chrome 安裝完成（%s）", st.Version))
				r.log.Info("遠端 Chrome 安裝完成", "version", st.Version, "path", st.InstalledPath)
				return
			case "failed", "cancelled":
				r.setCmdResult(fmt.Sprintf("Chrome 安裝失敗：%s", st.Error))
				r.log.Warn("遠端 Chrome 安裝失敗", "error", st.Error)
				return
			}
			if ctx.Err() != nil {
				r.chromeInstaller.Cancel()
				return
			}
		}
	}
}

func (r *Runner) setCmdResult(msg string) {
	r.mu.Lock()
	r.lastCmdResult = msg
	r.mu.Unlock()
}

func (r *Runner) tryClaimAndRun(ctx context.Context, wg *sync.WaitGroup) {
	r.mu.Lock()
	status := r.nodeStatus
	running := len(r.inFlight)
	limit := r.maxConcurrent
	r.mu.Unlock()

	if status != nodes.StatusOnline || running >= limit {
		return
	}

	caps, _, _, _, _ := DetectTools(ctx, r.cfg)
	freeBytes := DiskFreeBytes(r.cfg.FilesDir)

	claimCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	bundle, err := r.client.Claim(claimCtx, nodes.ClaimRequest{
		Capabilities: caps,
		FreeBytes:    freeBytes,
		RunningCount: running,
	})
	if err != nil {
		r.log.Warn("向中控領取工單失敗", "error", err)
		return
	}
	if bundle == nil {
		return
	}

	taskID := bundle.Task.ID
	jobCtx, cancelJob := context.WithCancel(ctx)

	r.mu.Lock()
	if _, dup := r.inFlight[taskID]; dup {
		r.mu.Unlock()
		cancelJob()
		return
	}
	r.inFlight[taskID] = cancelJob
	r.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancelJob()
		defer func() {
			r.mu.Lock()
			delete(r.inFlight, taskID)
			r.mu.Unlock()
		}()
		// 單一任務的 panic 不得帶崩整個 Agent：否則同節點所有併發任務一起被殺，
		// 本任務也無法回報終態，只能等租約回收重跑。
		defer func() {
			if rec := recover(); rec != nil {
				r.log.Error("工單執行 panic，已隔離該任務",
					"task_id", taskID, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			}
		}()
		r.executor.Execute(jobCtx, bundle, r.shuttingDown.Load)
	}()
}

func (r *Runner) cancelAllInFlight() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, fn := range r.inFlight {
		if fn != nil {
			fn()
		}
	}
}
