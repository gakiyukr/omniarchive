//go:build !linux

package plugins

import "os/exec"

// applySandboxLimits 在非 Linux 平台為空實作：沒有等價且可靠的位址空間上限，
// 與其假裝隔離，不如明確回退到進程內執行（sandboxSupported 會回報 false）。
func applySandboxLimits(cmd *exec.Cmd) {}

// isSandboxKilled 在非 Linux 平台永遠回報 false。
func isSandboxKilled(err error) bool { return false }

// ApplySelfLimits 在非 Linux 平台為空實作。
func ApplySelfLimits() error { return nil }
