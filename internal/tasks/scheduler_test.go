package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newTestEnv 建立測試資料庫、預置聊天與消息。
func newTestEnv(t *testing.T) (*Service, *database.DB) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	now := int64(1700000000000)
	if _, err := db.Exec(`INSERT INTO chats
		(peer_type, peer_id, title, access_hash, created_at, updated_at)
		VALUES ('channel', 100, '測試聊天', 42, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	for i, id := range []int64{1001, 1002, 1003} {
		if _, err := db.Exec(`INSERT INTO messages
			(peer_type, peer_id, message_id, date, text, media_type, file_name, file_size, mime_type, media_key, created_at)
			VALUES ('channel', 100, ?, ?, '說明', 'photo', ?, ?, 'image/jpeg', ?, ?)`,
			id, now+int64(i), "img"+string(rune('A'+i))+".jpg", 1024*(i+1),
			"photo:9000"+string(rune('0'+i)), now); err != nil {
			t.Fatal(err)
		}
	}
	return NewService(db), db
}

func seedTask(t *testing.T, svc *Service, ids []int64) *Task {
	t.Helper()
	task, err := svc.Create(context.Background(), CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: ids,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestClaimAtomic(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	// 兩個 goroutine 競爭領取：僅一方成功
	var success atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimed, err := svc.Claim(ctx, task.ID)
			if err != nil {
				t.Errorf("Claim 錯誤: %v", err)
				return
			}
			if claimed {
				success.Add(1)
			}
		}()
	}
	wg.Wait()

	if success.Load() != 1 {
		t.Errorf("競爭領取應恰好成功一次，得 %d", success.Load())
	}

	// 領取成功後任務應為 downloading（R2 推斷）
	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusDownloading {
		t.Errorf("領取後應為 downloading，得 %s", got.Status)
	}
}

func TestClaimCompletedInference(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001, 1002, 1003})

	// 全部項目 done → Claim 直接轉 COMPLETED
	if _, err := db.Exec(`UPDATE task_items SET status='done' WHERE task_id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	start, claimed, err := svc.Claim(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !claimed || start != StatusCompleted {
		t.Errorf("全 done 任務應領取為 COMPLETED，得 %v/%s", claimed, start)
	}
	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusCompleted {
		t.Errorf("任務狀態應為 completed，得 %s", got.Status)
	}
}

func TestClaimOnlyFromPending(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	// 先轉為 paused（非 pending）→ Claim 應失敗
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Pause(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	_, claimed, err := svc.Claim(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Error("非 pending 任務不可被領取")
	}
}

// 沒有任何 MTProto 連線來源（canFetch=false）時：
//   - 需要 MTProto 的任務保持 PENDING 待命，不被領取後標 failed；
//   - Telegraph 任務仍被正常分派並完成。
//
// 填入憑證／啟用賬號卡片後，任務即可自動執行。
func TestSchedulerSkipsMTProtoWithoutConnection(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task := seedTask(t, svc, []int64{1001}) // media_download → 需要 MTProto

	worker := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		MinFreeSpace: 0,
	})
	sched := NewScheduler(nil, svc, SchedulerOptions{
		Worker:        worker,
		MaxConcurrent: 1,
		Interval:      50 * time.Millisecond,
		CanFetch:      func(context.Context) bool { return false },
	})
	done := make(chan struct{})
	go func() { _ = sched.Run(ctx); close(done) }()

	time.Sleep(300 * time.Millisecond)
	got, _ := svc.Get(context.Background(), task.ID)
	if got.Status != StatusPending {
		t.Errorf("無連線時 MTProto 任務應保持 PENDING，得 %s", got.Status)
	}
	// 不應被領取（領取會寫 task_status 事件）
	var claimed int
	_ = db.QueryRow("SELECT COUNT(*) FROM events WHERE task_id = ? AND payload LIKE '%downloading%'", task.ID).Scan(&claimed)
	if claimed != 0 {
		t.Errorf("無連線時任務不應被領取，得 %d 次事件", claimed)
	}
	cancel()
	<-done
}

func TestTransitionRecordsEvent(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})

	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.Transition(ctx, task.ID, StatusFailed, "測試錯誤"); err != nil {
		t.Fatal(err)
	}

	var count int
	var level, payload string
	if err := db.QueryRow("SELECT COUNT(*) FROM events WHERE task_id = ? AND type='task_status'",
		task.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("應記錄 2 次狀態變化事件，得 %d", count)
	}
	if err := db.QueryRow(
		"SELECT level, payload FROM events WHERE task_id = ? AND payload LIKE '%error%'",
		task.ID).Scan(&level, &payload); err != nil {
		t.Fatal(err)
	}
	if level != "error" {
		t.Errorf("含錯誤的事件應為 error 級，得 %s", level)
	}
}

// failingFetcher 為假 Fetcher：每次取回必然失敗（不碰網路；
// 用於驗證 dispatch → Claim → 失敗路徑 → 任務 failed 的完整調度流程）。
type failingFetcher struct{}

func (failingFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	return telegram.MediaInfo{}, errors.New("fetch failed (test)")
}

func (failingFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	return errors.New("download failed (test)")
}

func TestSchedulerDispatchesPendingTasks(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 預置任務；假 Fetcher 必然失敗 → 三項全部 failed_dl → 任務 failed，
	// 以此驗證 dispatch → Claim → 執行 → 終態判定的完整調度流程（不碰網路）
	task := seedTask(t, svc, []int64{1001, 1002, 1003})

	worker := NewWorker(failingFetcher{}, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		MinFreeSpace: 0, // 關閉磁碟檢查（失敗路徑才是預期）
		Log:          nil,
	})
	sched := NewScheduler(&telegram.Manager{}, svc, SchedulerOptions{
		Worker:        worker,
		MaxConcurrent: 2,
		Interval:      100 * time.Millisecond,
		Log:           nil,
	})

	runDone := make(chan struct{})
	go func() {
		_ = sched.Run(ctx)
		close(runDone)
	}()

	// 等待任務到達終態（假 Fetcher 立即失敗 → 三項 failed_dl → 任務 failed）
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		got, err := svc.Get(context.Background(), task.ID)
		if err == nil && (got.Status == StatusCompleted || got.Status == StatusFailed ||
			got.Status == StatusPaused || got.Status == StatusCancelled) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-runDone

	got, err := svc.Get(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("讀取任務失敗: %v", err)
	}
	if got.Status != StatusFailed {
		t.Errorf("假 Fetcher 下任務應 failed，得 %s（error: %s）", got.Status, got.Error)
	}
	items, _ := svc.Items(context.Background(), task.ID, "")
	for _, it := range items {
		if it.Status != ItemFailedDL {
			t.Errorf("全部項目應為 failed_dl，得 %s（message_id=%d）", it.Status, it.MessageID)
		}
	}
}

func TestFreeSpaceReturnsPositive(t *testing.T) {
	// 跨平台磁碟檢查：對臨時目錄查詢應成功且為正值
	free, err := FreeSpace(t.TempDir())
	if err != nil {
		t.Fatalf("FreeSpace 失敗: %v", err)
	}
	if free <= 0 {
		t.Errorf("可用空間應為正值，得 %d", free)
	}
}

// blockingFetcher 在 FetchMedia 阻塞至 ctx 取消，用來驗證 Pause 即時中斷在途 Worker
// 與 Scheduler 多槽位不重複派發同一個 PENDING 任務。
type blockingFetcher struct {
	started chan struct{}
	calls   atomic.Int32
}

func (b *blockingFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	if b.calls.Add(1) == 1 && b.started != nil {
		close(b.started)
	}
	<-ctx.Done()
	return telegram.MediaInfo{}, ctx.Err()
}

func (b *blockingFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	return ctx.Err()
}

func TestPauseCancelsActiveWorkerAndFinalizeGuard(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001, 1002})

	bf := &blockingFetcher{started: make(chan struct{})}
	worker := NewWorker(bf, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
	})

	done := make(chan error, 1)
	go func() {
		done <- worker.RunTask(ctx, task.ID)
	}()

	select {
	case <-bf.started:
	case <-time.After(3 * time.Second):
		t.Fatal("Worker 未在時限內開始下載")
	}

	// Pause 應立即中斷在途 Worker 的 runCtx，而非等到整檔下載完
	if err := svc.Pause(ctx, task.ID); err != nil {
		t.Fatalf("Pause 失敗: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Pause 後 Worker 應乾淨結束，得錯誤: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Pause 未取消在途 Worker context，RunTask 逾時未返回")
	}

	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusPaused {
		t.Errorf("暫停後任務狀態應保持 paused，得 %s", got.Status)
	}

	// finalizeTask 防誤標測試：任務仍有 pending 項目時絕不可標 completed
	task2 := seedTask(t, svc, []int64{1003})
	if err := svc.Transition(ctx, task2.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := worker.finalizeTask(ctx, task2.ID); err != nil {
		t.Fatalf("finalizeTask 失敗: %v", err)
	}
	got2, _ := svc.Get(ctx, task2.ID)
	if got2.Status == StatusCompleted {
		t.Errorf("仍有 pending 項目時不應誤標 completed")
	}
}

func TestSchedulerInFlightPreventsDuplicateDispatch(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	task := seedTask(t, svc, []int64{1001})
	bf := &blockingFetcher{started: make(chan struct{})}
	worker := NewWorker(bf, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
	})
	sched := NewScheduler(&telegram.Manager{}, svc, SchedulerOptions{
		Worker:        worker,
		MaxConcurrent: 4,
		Interval:      time.Hour,
	})

	slots := make(chan struct{}, 4)
	// 單次 dispatch 面對 4 個空閒槽位與 1 個 pending 任務，僅應佔用 1 槽位（不重複派發）
	sched.dispatch(ctx, slots)
	if len(slots) != 1 {
		t.Errorf("1 個待領任務應僅佔用 1 個槽位，得 %d", len(slots))
	}
	select {
	case <-bf.started:
	case <-time.After(3 * time.Second):
		t.Fatal("任務未啟動")
	}
	cancel()
	sched.wg.Wait()
	if got := bf.calls.Load(); got != 1 {
		t.Errorf("同一任務應僅執行一次，得 %d 次（task_id=%d）", got, task.ID)
	}
}

func TestMoveFileCrossDeviceAndAccountAccessHash(t *testing.T) {
	// 1. 跨裝置搬移回退函式：來源成功原子落地至目標並刪除來源
	dirA := t.TempDir()
	dirB := t.TempDir()
	src := filepath.Join(dirA, "1.part")
	dst := filepath.Join(dirB, "final.bin")
	if err := os.WriteFile(src, []byte("hello-cross-dev"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := moveFileCrossDevice(src, dst); err != nil {
		t.Fatalf("moveFileCrossDevice 失敗: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "hello-cross-dev" {
		t.Fatalf("目標檔案內容不符: %q (%v)", string(data), err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("搬移成功後來源檔應已移除")
	}

	// 2. Worker 多帳號 access_hash 只讀 account_chats，不回退全域 chats
	svc, db := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if _, err := db.ExecContext(ctx, `INSERT INTO accounts (id, label, session_path, enabled, created_at, updated_at)
		VALUES (5, 'acc5', '5.enc', 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO account_chats (account_id, peer_type, peer_id, access_hash, updated_at)
		VALUES (5, 'channel', 100, 9999, ?)`, now); err != nil {
		t.Fatal(err)
	}
	worker := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
	})
	peer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 100}
	if h, ok, err := worker.chatAccessHashForAccount(ctx, 5, peer, nil); err != nil || !ok || h != 9999 {
		t.Errorf("帳號 5 應讀到專屬 hash 9999，得 h=%d ok=%v err=%v", h, ok, err)
	}
	if h, ok, err := worker.chatAccessHashForAccount(ctx, 6, peer, nil); err == nil || ok {
		t.Errorf("無專屬 hash 時不可回退全域 chats 的 42，得 h=%d ok=%v err=%v", h, ok, err)
	}
}

// resolvingFetcher 模擬真實 Manager 的頻道 hash 反查能力。
type resolvingFetcher struct{ hash int64 }

func (f resolvingFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	return telegram.MediaInfo{}, errors.New("resolved-only stub")
}

func (f resolvingFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	return errors.New("resolved-only stub")
}

func (f resolvingFetcher) ResolveChannelAccessHash(ctx context.Context, channelID int64) (int64, error) {
	return f.hash, nil
}

func TestWorkerAutoResolvesAndCachesChannelHashPerAccount(t *testing.T) {
	svc, db := newTestEnv(t)
	ctx := context.Background()
	w := NewWorker(nil, svc, WorkerOptions{})

	hash, ok, err := w.chatAccessHashForAccount(ctx, 9,
		telegram.PeerRef{Type: telegram.PeerChannel, ID: 100}, resolvingFetcher{hash: 8888})
	if err != nil || !ok || hash != 8888 {
		t.Fatalf("應以所選賬號解析 hash 8888，得 h=%d ok=%v err=%v", hash, ok, err)
	}
	var cached int64
	if err := db.QueryRow(`SELECT access_hash FROM account_chats
		WHERE account_id = 9 AND peer_type = 'channel' AND peer_id = 100`).Scan(&cached); err != nil || cached != 8888 {
		t.Fatalf("解析成功應寫回 account_chats 8888，得 %d (err=%v)", cached, err)
	}
}

// Worker 異常返回後，仍停在活動狀態的任務應收斂為 failed；關機（ctx 取消）
// 則維持原狀交由 RecoverForRestart 處理。
func TestConvergeFailedTask(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()
	task := seedTask(t, svc, []int64{1001})
	if err := svc.Transition(ctx, task.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	sched := NewScheduler(nil, svc, SchedulerOptions{})
	sched.convergeFailedTask(ctx, task.ID, errors.New("boom"))
	got, _ := svc.Get(ctx, task.ID)
	if got.Status != StatusFailed || !strings.Contains(got.Error, "boom") {
		t.Fatalf("活動任務應收斂為 failed(boom)，得 %s / %q", got.Status, got.Error)
	}

	task2 := seedTask(t, svc, []int64{1002})
	if err := svc.Transition(ctx, task2.ID, StatusDownloading, ""); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	sched.convergeFailedTask(cctx, task2.ID, errors.New("shutdown"))
	got2, _ := svc.Get(ctx, task2.ID)
	if got2.Status != StatusDownloading {
		t.Errorf("關機取消時應保留 active 狀態待重啟恢復，得 %s", got2.Status)
	}
}
