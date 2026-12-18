package tasks

import (
	"testing"
)

func TestCanTransitionHappyPath(t *testing.T) {
	legal := [][2]Status{
		{StatusPending, StatusDownloading},
		{StatusPending, StatusScanning},
		{StatusScanning, StatusDownloading},
		{StatusScanning, StatusCompleted},
		{StatusDownloading, StatusCompleted},
		{StatusDownloading, StatusExtracting},
		{StatusDownloading, StatusUploading},
		{StatusExtracting, StatusUploading},
		{StatusExtracting, StatusCompleted},
		{StatusUploading, StatusCompleted},
		{StatusDownloading, StatusPaused},
		{StatusDownloading, StatusCancelled},
		{StatusDownloading, StatusFailed},
		{StatusPaused, StatusPending},    // resume 回 PENDING，由 Claim 重新推斷階段
		{StatusPaused, StatusCancelled},  // 暫停中可取消
		{StatusFailed, StatusPending},    // retry
		{StatusCancelled, StatusPending}, // 取消後重試（決策 11）
	}
	for _, tc := range legal {
		if err := CanTransition(tc[0], tc[1]); err != nil {
			t.Errorf("轉移 %s → %s 應合法: %v", tc[0], tc[1], err)
		}
	}
}

func TestCanTransitionIllegal(t *testing.T) {
	illegal := [][2]Status{
		{StatusCompleted, StatusPending}, // 終態不可重試（需先轉 CANCELLED？不：completed 為成功終態）
		{StatusCompleted, StatusDownloading},
		{StatusPending, StatusCompleted},   // 未執行不可直接完成
		{StatusPaused, StatusCompleted},    // 暫停中不可直接完成
		{StatusFailed, StatusDownloading},  // 失敗必須先 retry 回 PENDING
		{StatusDownloading, StatusPending}, // 活動中不可回 pending
		{StatusPaused, StatusDownloading},  // 暫停中不得由在途 Worker 改回活動狀態
		{StatusPaused, StatusUploading},    // 同上
	}
	for _, tc := range illegal {
		if err := CanTransition(tc[0], tc[1]); err == nil {
			t.Errorf("轉移 %s → %s 應非法", tc[0], tc[1])
		}
	}
}

func TestPhaseOfStatus(t *testing.T) {
	if PhaseOfStatus(StatusDownloading) != "downloading" {
		t.Error("活動狀態應對應 phase")
	}
	if PhaseOfStatus(StatusPaused) != "" {
		t.Error("非活動狀態 phase 應為空")
	}
}

func TestResumeStatus(t *testing.T) {
	if ResumeStatus("downloading") != StatusDownloading {
		t.Error("phase=downloading 應恢復為 downloading")
	}
	if ResumeStatus("") != StatusPending {
		t.Error("空 phase 應回 PENDING")
	}
	if ResumeStatus("bogus") != StatusPending {
		t.Error("非法 phase 應回退 PENDING")
	}
}
