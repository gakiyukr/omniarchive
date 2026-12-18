// Package tasks 實作任務引擎：狀態機、任務持久化操作與 Worker 執行。
// 遵循架構文件 v1.1 §6 的狀態定義與合法轉移表；本包為唯一授權來源。
package tasks

import "fmt"

// Status 為任務級狀態（tasks.status 欄位值域）。
type Status string

const (
	StatusPending     Status = "pending"
	StatusScanning    Status = "scanning"
	StatusDownloading Status = "downloading"
	StatusExtracting  Status = "extracting"
	StatusUploading   Status = "uploading"
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusPaused      Status = "paused"
	StatusCancelled   Status = "cancelled"
)

// Valid 檢查狀態值是否已知。
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusScanning, StatusDownloading, StatusExtracting,
		StatusUploading, StatusCompleted, StatusFailed, StatusPaused, StatusCancelled:
		return true
	default:
		return false
	}
}

// Active 回傳狀態是否為「活動中」（可暫停 / 取消 / 會產生錯誤）。
func (s Status) Active() bool {
	switch s {
	case StatusScanning, StatusDownloading, StatusExtracting, StatusUploading:
		return true
	default:
		return false
	}
}

// ItemStatus 為項目級「管道位置」狀態（task_items.status 欄位值域）。
// 語意（架構 v1.1 §6.5）：downloaded/extracted/done/skipped 是「已到達位置」，
// failed_dl/failed_ex/failed_up 標記「哪個階段失敗」——重試僅重執行失敗階段。
type ItemStatus string

const (
	ItemPending     ItemStatus = "pending"
	ItemDownloading ItemStatus = "downloading"
	ItemDownloaded  ItemStatus = "downloaded"
	ItemExtracting  ItemStatus = "extracting"
	ItemExtracted   ItemStatus = "extracted"
	ItemUploading   ItemStatus = "uploading"
	ItemDone        ItemStatus = "done"
	ItemSkipped     ItemStatus = "skipped"
	ItemFailedDL    ItemStatus = "failed_dl"
	ItemFailedEX    ItemStatus = "failed_ex"
	ItemFailedUP    ItemStatus = "failed_up"
)

// transition 表：當前任務狀態 → 允許的下一狀態集合。
// 與架構文件 §6.3 合法轉移表一一對應；表外的轉移一律拒絕（API 層 409）。
var transitions = map[Status][]Status{
	StatusPending: {
		StatusScanning, StatusDownloading, StatusExtracting, StatusUploading,
		StatusCancelled,
	},
	StatusScanning: {
		StatusDownloading, StatusCompleted,
		StatusPaused, StatusCancelled, StatusFailed,
	},
	StatusDownloading: {
		StatusExtracting, StatusUploading, StatusCompleted,
		StatusPaused, StatusCancelled, StatusFailed,
	},
	StatusExtracting: {
		StatusUploading, StatusCompleted,
		StatusPaused, StatusCancelled, StatusFailed,
	},
	StatusUploading: {
		StatusCompleted,
		StatusPaused, StatusCancelled, StatusFailed,
	},
	StatusPaused: {
		// resume 必須先回 PENDING：Scheduler / Claim 只處理 PENDING，
		// 直接回活動狀態會讓任務卡在「無 worker 執行」的殭屍狀態。
		// 暫停中的任務也不得由在途 Worker 直接改回活動狀態（會覆寫使用者
		// 的暫停並讓 worker 繼續跑）；只允許恢復（回 PENDING）或取消。
		StatusPending,
		StatusCancelled,
	},
	StatusFailed: {
		StatusPending, // retry（規則 R1：僅重排 failed_* 項目）
	},
	StatusCancelled: {
		StatusPending, // 允許取消後重試（架構附錄 C 決策 11）
	},
}

// CanTransition 檢查任務狀態轉移是否合法。
func CanTransition(from, to Status) error {
	allowed, ok := transitions[from]
	if !ok {
		return fmt.Errorf("任務狀態 %q 不允許任何轉移（終態）", from)
	}
	for _, t := range allowed {
		if t == to {
			return nil
		}
	}
	return fmt.Errorf("任務狀態轉移非法：%s → %s", from, to)
}

// PhaseOfStatus 活動狀態對應的 phase 值（暫停/失敗時保留在 tasks.phase）。
func PhaseOfStatus(s Status) string {
	if s.Active() {
		return string(s)
	}
	return ""
}

// ResumeStatus 由 phase 回推恢復後的活動狀態；phase 為空時視為 pending。
//
// Deprecated: Service.Resume 不再使用本函式——恢復一律先回 PENDING，由
// Claim → InferStartStatus 重新推斷起始階段。此函式僅留作向後相容。
func ResumeStatus(phase string) Status {
	s := Status(phase)
	if s.Active() {
		return s
	}
	return StatusPending
}
