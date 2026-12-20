package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// SandboxMemoryLimitBytes 為沙盒子進程的虛擬位址空間上限（Linux RLIMIT_AS）。
// goja 沒有內建記憶體上限，只有把 VM 關進獨立進程並由核心設限，才能保證
// 一個失控腳本不會拖垮整個主控進程（下載、上傳與 Web 服務都在裡面）。
const SandboxMemoryLimitBytes = 8 << 30

// SandboxCommand 為子進程的隱藏 CLI 子命令名稱；父進程以自身的執行檔啟動它。
const SandboxCommand = "plugin-sandbox"

// sandboxExecTimeout 為父進程對子進程的硬性外層逾時，比腳本自身逾時多留
// 啟動與 JSON 往返的時間；超過即連同子進程一起終止。
func sandboxExecTimeout(scriptTimeout time.Duration) time.Duration {
	if scriptTimeout <= 0 {
		scriptTimeout = 15 * time.Second
	}
	return scriptTimeout + 10*time.Second
}

// sandboxSupported 回報當前平台是否支援以 RLIMIT_AS 隔離。
// 目前只在 Linux 啟用：其他平台沒有等價的、對子進程生效的位址空間上限，
// 與其提供一個假的「隔離」，不如明確回退到進程內執行（僅保留腳本大小上限）。
func sandboxSupported() bool { return runtime.GOOS == "linux" }

// executeInSandbox 以獨立子進程執行一次插件解析。
// 子進程是本程式的隱藏子命令，請求以 JSON 經 stdin 傳遞，結果以 JSON 從 stdout 取回。
// 記憶體上限由子進程自行套用（見 sandbox_exec_linux.go）；被核心殺掉時會得到
// errSandboxKilled，而非一個難以理解的退出碼。
func (e *Engine) executeInSandbox(ctx context.Context, script, targetURL string, scriptTimeout time.Duration) (*ParseResult, bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, false, fmt.Errorf("plugins: 無法定位自身執行檔以啟動沙盒: %w", err)
	}
	req := SandboxRequest{
		Script:       script,
		TargetURL:    targetURL,
		ProxyURL:     proxyURLFor(ctx),
		Timeout:      scriptTimeout,
		AllowPrivate: e.AllowPrivate,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, false, fmt.Errorf("plugins: 序列化沙盒請求失敗: %w", err)
	}
	if len(payload) > maxSandboxRequestBytes {
		return nil, false, fmt.Errorf("plugins: 沙盒請求過大（%d 位元組，上限 %d）",
			len(payload), maxSandboxRequestBytes)
	}

	execCtx, cancel := context.WithTimeout(ctx, sandboxExecTimeout(scriptTimeout))
	defer cancel()

	cmd := exec.CommandContext(execCtx, exe, SandboxCommand)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	applySandboxLimits(cmd)

	runErr := cmd.Run()
	if execCtx.Err() != nil {
		// 外層逾時：子進程已被 CommandContext 終止
		return nil, false, fmt.Errorf("plugins: 沙盒執行逾時（%s）", sandboxExecTimeout(scriptTimeout))
	}
	if runErr != nil {
		if isSandboxKilled(runErr) {
			return nil, false, fmt.Errorf("%w：上限 %d MiB，請檢查插件是否有大量資料配置",
				errSandboxKilled, SandboxMemoryLimitBytes>>20)
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = runErr.Error()
		}
		return nil, false, fmt.Errorf("plugins: 沙盒執行失敗: %s", detail)
	}

	var resp SandboxResponse
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, false, fmt.Errorf("plugins: 沙盒回應格式錯誤: %w", err)
	}
	if resp.Error != "" {
		return nil, resp.Handled, errors.New(resp.Error)
	}
	return resp.Result, resp.Handled, nil
}

// proxyURLFor 讀出本次請求的代理覆寫值（空字串代表強制直連）。
func proxyURLFor(ctx context.Context) string {
	if v, ok := ctx.Value(proxyOverrideKey{}).(string); ok {
		return v
	}
	return ""
}
