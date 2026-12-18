//go:build windows

package tasks

import (
	"fmt"
	"path/filepath"
	"syscall"
	"unsafe"
)

// FreeSpace 回傳指定路徑所在磁碟的可用位元組數（Windows）。
func FreeSpace(path string) (int64, error) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetDiskFreeSpaceExW")

	var freeBytes int64
	utf16Path, err := syscall.UTF16PtrFromString(absoluteForDisk(path))
	if err != nil {
		return 0, fmt.Errorf("tasks: 查詢磁碟空間失敗: %w", err)
	}
	r1, _, err1 := proc.Call(
		uintptr(unsafe.Pointer(utf16Path)),
		uintptr(unsafe.Pointer(&freeBytes)),
		0, 0,
	)
	if r1 == 0 {
		return 0, fmt.Errorf("tasks: 查詢磁碟空間失敗: %v", err1)
	}
	return freeBytes, nil
}

// absoluteForDisk 確保傳入 GetDiskFreeSpaceExW 的路徑為絕對路徑
// （相對路徑在 Windows API 下行為不可預期）。
func absoluteForDisk(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}
