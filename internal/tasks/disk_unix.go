//go:build !windows

package tasks

import (
	"fmt"
	"syscall"
)

// FreeSpace 回傳指定路徑所在檔案系統的可用位元組數（Linux/BSD）。
func FreeSpace(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("tasks: 查詢磁碟空間失敗: %w", err)
	}
	// Bavail = 非特權用戶可用塊數；Bsize = 塊大小
	return int64(st.Bavail) * int64(st.Bsize), nil
}
