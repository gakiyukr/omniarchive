package tasks

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// recordingFetcher 記錄 FetchMedia 呼叫次數（分流驗證：任務應使用
// 分流賬號的 fetcher 而非默認 mgr）。
type recordingFetcher struct {
	fetches int32
}

func (f *recordingFetcher) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	atomic.AddInt32(&f.fetches, 1)
	return telegram.MediaInfo{}, errors.New("recorded (test)")
}

// DownloadMedia 模擬下載（測試只驗證分流與 hash 解析路徑）。
func (f *recordingFetcher) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	return errors.New("recorded (test)")
}

// ResolveChannelAccessHash 模擬真實 Manager 以該賬號反查頻道 access_hash。
func (f *recordingFetcher) ResolveChannelAccessHash(ctx context.Context, channelID int64) (int64, error) {
	return 90000 + channelID, nil
}

// fakeAccountPool 輪詢返回預置的 (賬號 ID, Fetcher)。
type fakeAccountPool struct {
	ids      []int64
	fetchers []telegram.Fetcher
	calls    int
}

func (p *fakeAccountPool) NextFetcher(ctx context.Context) (int64, telegram.Fetcher, error) {
	i := p.calls % len(p.ids)
	p.calls++
	return p.ids[i], p.fetchers[i], nil
}

// 有池時：任務使用分流賬號的 fetcher，tasks.account_id 回填賬號 ID。
func TestTaskSelectsAccountFromPool(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}

	fetcher := &recordingFetcher{}
	pool := &fakeAccountPool{ids: []int64{7}, fetchers: []telegram.Fetcher{fetcher}}
	worker := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		Accounts:     pool,
	})
	// RunTask：選賬號 → 下載失敗（假 fetcher）→ 任務 failed，但分流已生效
	if err := worker.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 不應回錯（單項失敗不中斷）: %v", err)
	}

	got, err := svc.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccountID != 7 {
		t.Errorf("任務應記錄賬號 7，得 %d", got.AccountID)
	}
	if atomic.LoadInt32(&fetcher.fetches) == 0 {
		t.Error("應使用分流賬號的 fetcher（默認 mgr 為 nil，用了即 panic）")
	}
	if pool.calls != 1 {
		t.Errorf("池應被查詢 1 次，得 %d", pool.calls)
	}
}

// 無池（單賬號模式）：account_id 保持 0，默認 mgr 正常使用。
func TestWorkerWithoutPoolUsesDefaultFetcher(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}

	worker := NewWorker(failingFetcher{}, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
	})
	if err := worker.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 不應回錯: %v", err)
	}

	got, _ := svc.Get(ctx, task.ID)
	if got.AccountID != 0 {
		t.Errorf("單賬號模式 account_id 應為 0，得 %d", got.AccountID)
	}
}

// 逐任務輪詢：連續任務輪換賬號（1 → 2 → 3）。
func TestPoolRoundRobinAcrossTasks(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	pool := &fakeAccountPool{
		ids:      []int64{11, 22, 33},
		fetchers: []telegram.Fetcher{&recordingFetcher{}, &recordingFetcher{}, &recordingFetcher{}},
	}
	worker := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir: t.TempDir(),
		TempDir:      t.TempDir(),
		ExtractDir:   t.TempDir(),
		Accounts:     pool,
	})

	want := []int64{11, 22, 33} // fake pool 以 calls % len 輪詢
	for i, w := range want {
		task, err := svc.Create(ctx, CreateParams{
			Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{int64(1001 + i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worker.RunTask(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := svc.Get(ctx, task.ID)
		if got.AccountID != w {
			t.Errorf("任務 %d 應分到賬號 %d，得 %d", i+1, w, got.AccountID)
		}
	}
}
