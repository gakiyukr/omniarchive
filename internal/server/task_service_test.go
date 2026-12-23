package server

import (
	"testing"

	"github.com/gakiyukr/omniarchive/internal/tasks"
)

// TestTaskServiceSharedInstance 驗證同一 Server 的所有請求共用同一個
// TaskService：每個請求各自 NewService 會讓 activeRuns 取消註冊表互相隔離，
// Web 的 Pause/Cancel 就無法取消 Scheduler 正在執行的 Worker context。
func TestTaskServiceSharedInstance(t *testing.T) {
	s := newSettingsTestServer(t)

	first := s.taskService()
	if again := s.taskService(); again != first {
		t.Fatal("taskService() 應回傳同一實例，不可每次新建")
	}

	injected := tasks.NewService(s.db)
	s.SetTaskService(injected)
	if got := s.taskService(); got != injected {
		t.Fatal("SetTaskService 注入後 taskService() 應回傳注入的實例")
	}
	s.SetTaskService(nil)
	if got := s.taskService(); got != injected {
		t.Fatal("SetTaskService(nil) 不應覆寫既有實例")
	}
}
