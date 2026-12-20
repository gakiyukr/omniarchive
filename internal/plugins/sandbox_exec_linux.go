//go:build linux

package plugins

import (
	"errors"
	"os/exec"
	"syscall"
)

// applySandboxLimits 在啟動子進程前設定其行程群組，讓外層逾時能整組終止；
// 記憶體上限本身由子進程自行套用（見 ApplySelfLimits）——父進程無法在 exec
// 前替另一個 Go 進程精確設定位址空間，而 rlimit 允許進程對自己設定。
func applySandboxLimits(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// isSandboxKilled 判斷子進程是否被信號終止（通常是 RLIMIT_AS 觸發的 OOM kill）。
func isSandboxKilled(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return false
	}
	if !status.Signaled() {
		return false
	}
	switch status.Signal() {
	case syscall.SIGKILL, syscall.SIGSEGV, syscall.SIGABRT, syscall.SIGBUS:
		return true
	}
	return false
}

// ApplySelfLimits 由沙盒子進程在啟動時呼叫，替自己套用資源上限。
// RLIMIT_AS 讓失控配置在核心層被拒；RLIMIT_CPU 是外層 context 逾時之外的最後保險。
func ApplySelfLimits() error {
	const (
		rlimitCPU = 0 // RLIMIT_CPU
		rlimitAS  = 9 // RLIMIT_AS
	)
	if err := syscall.Setrlimit(rlimitAS,
		&syscall.Rlimit{Cur: SandboxMemoryLimitBytes, Max: SandboxMemoryLimitBytes}); err != nil {
		return err
	}
	const cpuSeconds = 120
	_ = syscall.Setrlimit(rlimitCPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds})
	return nil
}
