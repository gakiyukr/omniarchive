package tasks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// slowFetcher 每次 FetchMedia 都記數並短暫阻塞，方便在處理途中暫停任務。
type slowFetcher struct {
	calls atomic.Int32
}

func (f *slowFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	f.calls.Add(1)
	time.Sleep(80 * time.Millisecond)
	return telegram.MediaInfo{
		Key:      fmt.Sprintf("photo:pause%d", messageID),
		Kind:     telegram.MediaPhoto,
		FileName: fmt.Sprintf("%d.jpg", messageID),
		Size:     10,
	}, nil
}

func (f *slowFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return err
	}
	return os.WriteFile(partPath, []byte("content"), 0o600)
}

// TestWorkerStopsOnPause 驗證 Pause 不只是改 DB 狀態：正在執行的 worker
// 必須在項目交界處停下來，而不是一路跑到下一個 Transition 才撞到非法轉移。
func TestWorkerStopsOnPause(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001, 1002, 1003})

	fetcher := &slowFetcher{}
	worker := NewWorker(fetcher, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		FilesDir:     t.TempDir(),
		Log:          nil,
	})

	done := make(chan error, 1)
	go func() { done <- worker.RunTask(ctx, task.ID) }()

	// 等第一項開始處理
	deadline := time.Now().Add(5 * time.Second)
	for fetcher.calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fetcher.calls.Load() < 1 {
		t.Fatal("worker 未開始處理任何項目")
	}

	if err := svc.Pause(ctx, task.ID); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("暫停時 worker 應乾淨返回，得 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker 未回應暫停（可能仍一路執行到結束）")
	}

	if got := fetcher.calls.Load(); got >= 3 {
		t.Errorf("暫停後不應繼續處理其餘項目，calls=%d", got)
	}
	st, _ := svc.Get(ctx, task.ID)
	if st.Status != StatusPaused {
		t.Errorf("任務應維持 paused，得 %s", st.Status)
	}
}
