package external

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultManagedAria2Port 為程式託管 Aria2 本機 JSON-RPC 預設監聽埠。
const DefaultManagedAria2Port = 6800

// ManagedAria2Status 描述內建託管 Aria2 RPC 守護進程狀態。
type ManagedAria2Status struct {
	Running bool   `json:"running"`
	PID     int    `json:"pid,omitempty"`
	RPCURL  string `json:"rpc_url,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ManagedAria2Daemon 管理由 omniarchive 託管啟動的本機 Aria2 Next（或相容 aria2c）JSON-RPC 子進程；
// 僅監聽 127.0.0.1 並強制使用隨機 rpc-secret，隨主服務優雅關閉一併終止。
type ManagedAria2Daemon struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	running bool
	pid     int
	rpcURL  string
	lastErr string
	log     *slog.Logger
}

// NewManagedAria2Daemon 建立託管 Aria2 守護進程管理器。
func NewManagedAria2Daemon(log *slog.Logger) *ManagedAria2Daemon {
	return &ManagedAria2Daemon{log: log}
}

// GenerateAria2Secret 產生 32 字元隨機十六進位 RPC 密鑰。
func GenerateAria2Secret() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("tg-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Status 回報託管 Aria2 守護進程目前狀態。
func (d *ManagedAria2Daemon) Status() ManagedAria2Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return ManagedAria2Status{
		Running: d.running,
		PID:     d.pid,
		RPCURL:  d.rpcURL,
		Error:   d.lastErr,
	}
}

// Start 啟動（或重啟）託管 Aria2 Next（相容 aria2c）JSON-RPC 守護進程並等待本機埠就緒。
// 當執行檔為 aria2-next 且提供 stateDir 時，啟用 --state-dir 將斷點狀態獨立存放於受管目錄。
func (d *ManagedAria2Daemon) Start(binPath, downloadDir, stateDir, secret string, port int) (ManagedAria2Status, error) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return d.Status(), errors.New("external: 缺少 aria2-next 執行檔路徑")
	}
	if port <= 0 || port > 65535 {
		port = DefaultManagedAria2Port
	}
	if strings.TrimSpace(downloadDir) == "" {
		downloadDir = os.TempDir()
	}
	if err := os.MkdirAll(downloadDir, 0o750); err != nil {
		return d.Status(), fmt.Errorf("external: 建立 Aria2 Next 下載目錄失敗: %w", err)
	}

	// 若先前已有託管進程在跑，先安全停止再重啟，避免埠口衝突
	d.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	args := []string{
		"--enable-rpc=true",
		"--rpc-listen-all=false",
		"--rpc-listen-port=" + strconv.Itoa(port),
		"--rpc-allow-origin-all=false",
		"--dir=" + filepath.Clean(downloadDir),
		"--continue=true",
		"--max-concurrent-downloads=4",
		"--max-connection-per-server=8",
		"--split=8",
		"--console-log-level=warn",
		"--summary-interval=0",
	}
	if strings.Contains(strings.ToLower(filepath.Base(binPath)), "aria2-next") && strings.TrimSpace(stateDir) != "" {
		if err := os.MkdirAll(stateDir, 0o750); err != nil {
			cancel()
			return d.Status(), fmt.Errorf("external: 建立 Aria2 Next 狀態目錄失敗: %w", err)
		}
		args = append(args, "--state-dir="+filepath.Clean(stateDir))
	}
	if s := strings.TrimSpace(secret); s != "" {
		args = append(args, "--rpc-secret="+s)
	}

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		cancel()
		d.mu.Lock()
		d.lastErr = err.Error()
		d.mu.Unlock()
		return d.Status(), fmt.Errorf("external: 啟動託管 Aria2 Next 失敗: %w", err)
	}

	rpcURL := fmt.Sprintf("http://127.0.0.1:%d/jsonrpc", port)
	d.mu.Lock()
	d.cmd = cmd
	d.cancel = cancel
	d.running = true
	d.pid = cmd.Process.Pid
	d.rpcURL = rpcURL
	d.lastErr = ""
	d.mu.Unlock()

	if d.log != nil {
		d.log.Info("託管 Aria2 Next RPC 守護進程已啟動", "bin", filepath.Base(binPath), "pid", cmd.Process.Pid, "rpc_url", rpcURL)
	}

	// 背景監控退出並自動更新狀態
	go func(c *exec.Cmd) {
		err := c.Wait()
		d.mu.Lock()
		if d.cmd == c {
			d.running = false
			d.pid = 0
			d.cmd = nil
			d.cancel = nil
			if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
				d.lastErr = fmt.Sprintf("Aria2 Next 已退出: %v", err)
			}
		}
		d.mu.Unlock()
	}(cmd)

	// 最多等待 8 秒確認本機 RPC 埠完成監聽（慢速 VPS 首次啟動可能更久）
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		conn, derr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			return d.Status(), nil
		}
		if !d.Status().Running {
			return d.Status(), fmt.Errorf("external: 託管 Aria2 Next 啟動後立即退出（%s）", d.Status().Error)
		}
		time.Sleep(150 * time.Millisecond)
	}
	// 逾時必須回錯：若這裡回 nil，呼叫端會把不可達的 RPC URL 持久化進 settings，
	// UI 顯示「已啟動」而所有 Aria2 任務連線失敗。同時停掉剛拉起的進程避免洩漏。
	d.Stop()
	return d.Status(), fmt.Errorf("external: 託管 Aria2 Next 未在 8 秒內開始監聽 %s，已停止並放棄本次啟動", addr)
}

// Stop 終止由程式託管的 aria2c 子進程。
func (d *ManagedAria2Daemon) Stop() {
	d.mu.Lock()
	cmd := d.cmd
	cancel := d.cancel
	d.cmd = nil
	d.cancel = nil
	d.running = false
	d.pid = 0
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
