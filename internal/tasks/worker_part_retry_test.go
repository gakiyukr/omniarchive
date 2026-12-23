package tasks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// ── BUG 回歸：.part 被 rename 後（DB 仍殘留 part_offset）的重試 ──
//
// 下載完成 → rename 成功 → 後續步驟（SHA-256 / 登記 / 結算）失敗時，item
// 停在 downloading 且 DB 保留全檔大小的 part_offset，但 .part 已不存在。
// 沿用該 offset 續傳會以「空檔 + 全檔 offset」產出幾乎全 0 的空洞檔案
// （Telegram），或對超界 Range 收 416 而永遠無法恢復（Telegraph）。
// 正確語意：part 不存在 → 從頭下載。

// TestTelegraphRetryWithoutPartRestartsFromZero 驗證 Telegraph 路徑：
// DB 殘留 part_offset=全檔大小、.part 不存在 → 重新下載不帶 Range（從頭），
// 內容完整、任務完成。
func TestTelegraphRetryWithoutPartRestartsFromZero(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()

	const full = "0123456789"
	var sawRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRange = r.Header.Get("Range")
		// 真實伺服器對「offset == 檔案大小」的超界 Range 回 416
		if sawRange == fmt.Sprintf("bytes=%d-", len(full)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		_, _ = w.Write([]byte(full))
	}))
	defer srv.Close()

	tempDir := t.TempDir()
	filesDir := t.TempDir()
	task, err := svc.CreateTelegraph(ctx, CreateTelegraphParams{
		PagePath: "retry-zero",
		Images:   []TelegraphImage{{URL: srv.URL + "/file/r.jpg"}},
		Config:   Config{DestName: "retry-zero"},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items 取得失敗: %v / %d", err, len(items))
	}

	// 模擬「下載完成、rename 之後在結算前 crash」：
	// DB 保留全檔大小的 part_offset，但 .part 已不存在
	if _, err := svc.db.ExecContext(ctx,
		"UPDATE task_items SET part_offset = ? WHERE id = ?",
		len(full), items[0].ID); err != nil {
		t.Fatal(err)
	}
	// 防禦斷言：part 檔確實不存在（未寫入過）
	if _, err := os.Stat(filepath.Join(tempDir, fmt.Sprintf("%d", task.ID),
		fmt.Sprintf("%d.part", items[0].ID))); !os.IsNotExist(err) {
		t.Fatalf("前置條件：.part 應不存在，err=%v", err)
	}

	w := NewWorker(nil, svc, WorkerOptions{
		DownloadsDir:      t.TempDir(),
		TempDir:           tempDir,
		ExtractDir:        t.TempDir(),
		FilesDir:          filesDir,
		AllowedImageHosts: []string{"127.0.0.1"},
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	if sawRange != "" {
		t.Errorf("part 不存在時不應帶 Range 續傳，得 %q", sawRange)
	}
	b, err := os.ReadFile(filepath.Join(filesDir, "retry-zero", "001-r.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != full {
		t.Errorf("重下載內容 = %q，want %q", b, full)
	}
	got, err := svc.Get(ctx, task.ID)
	if err != nil || got.Status != StatusCompleted {
		t.Errorf("任務應 completed，得 %s / %v", got.Status, err)
	}
}

// offsetRecorder 記錄 DownloadMedia 收到的續傳 offset（Telegram 路徑驗證）。
type offsetRecorder struct {
	sawOffset int64
}

func (f *offsetRecorder) FetchMedia(ctx context.Context, peer telegram.PeerRef, messageID int64) (telegram.MediaInfo, error) {
	return telegram.MediaInfo{
		Key:      fmt.Sprintf("photo:%d", messageID),
		Kind:     telegram.MediaPhoto,
		FileName: fmt.Sprintf("%d.jpg", messageID),
		Size:     10,
		MimeType: "image/jpeg",
	}, nil
}

func (f *offsetRecorder) DownloadMedia(ctx context.Context, info telegram.MediaInfo, partPath string, partOffset int64, threads int, onProgress telegram.DownloadProgress) error {
	f.sawOffset = partOffset
	// 與真實 DownloadMedia 相同：先建暫存目錄再寫 .part
	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return err
	}
	return os.WriteFile(partPath, []byte("0123456789"), 0o640)
}

// TestTelegramRetryWithoutPartRestartsFromZero 驗證 Telegram 路徑：
// DB 殘留 part_offset、.part 不存在 → DownloadMedia 收到 offset=0（從頭），
// 產物內容完整而非空洞檔案。
func TestTelegramRetryWithoutPartRestartsFromZero(t *testing.T) {
	svc, _ := newTestEnv(t)
	ctx := context.Background()

	tempDir := t.TempDir()
	filesDir := t.TempDir()
	task, err := svc.Create(ctx, CreateParams{
		Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := svc.Items(ctx, task.ID, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items 取得失敗: %v / %d", err, len(items))
	}

	// 模擬 rename 後 crash：DB 殘留 offset=100，part 檔不存在
	if _, err := svc.db.ExecContext(ctx,
		"UPDATE task_items SET part_offset = 100 WHERE id = ?",
		items[0].ID); err != nil {
		t.Fatal(err)
	}

	fetcher := &offsetRecorder{}
	downloadsDir := t.TempDir()
	w := NewWorker(fetcher, svc, WorkerOptions{
		DownloadsDir: downloadsDir,
		TempDir:      tempDir,
		ExtractDir:   t.TempDir(),
		FilesDir:     filesDir,
	})
	if err := w.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask 失敗: %v", err)
	}

	if fetcher.sawOffset != 0 {
		t.Errorf("part 不存在時 DownloadMedia 應收到 offset=0，得 %d", fetcher.sawOffset)
	}
	// 產物應為完整下載內容（空洞檔案會是 100 位元組的前綴 0 + 10 位元組資料）；
	// destName 空 → 落 <downloads>/<task_id>/
	b, err := os.ReadFile(filepath.Join(downloadsDir, fmt.Sprintf("%d", task.ID), "1001.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "0123456789" {
		t.Errorf("產物內容 = %q，want 完整下載內容", strings.TrimSpace(string(b)))
	}
}

// TestTelegramResumeOffsetRequiresCheckpoint 驗證 .part 存在時：
//   - 有連續前綴檢查點 → 傳入檢查點值作為續傳 offset；
//   - 無檢查點（舊版殘留，可能含亂序零洞）→ 必須傳 0 從頭下載，
//     絕不可用 st.Size() 或 DB 的 part_offset 猜測。
func TestTelegramResumeOffsetRequiresCheckpoint(t *testing.T) {
	cases := []struct {
		name       string
		checkpoint string // 空 = 不建立檢查點
		wantOffset int64
	}{
		{"with contiguous checkpoint", "10", 10},
		{"legacy part without checkpoint restarts", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newTestEnv(t)
			ctx := context.Background()

			tempDir := t.TempDir()
			filesDir := t.TempDir()
			task, err := svc.Create(ctx, CreateParams{
				Type: TypeMediaDownload, PeerRef: "channel:100", MessageIDs: []int64{1001},
			})
			if err != nil {
				t.Fatal(err)
			}
			items, err := svc.Items(ctx, task.ID, "")
			if err != nil || len(items) != 1 {
				t.Fatalf("items 取得失敗: %v / %d", err, len(items))
			}
			// DB 残留 offset 不可被信任（模擬舊版寫入的進度）
			if _, err := svc.db.ExecContext(ctx,
				"UPDATE task_items SET part_offset = 50 WHERE id = ?", items[0].ID); err != nil {
				t.Fatal(err)
			}

			partPath := filepath.Join(tempDir, fmt.Sprintf("%d", task.ID),
				fmt.Sprintf("%d.part", items[0].ID))
			if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
				t.Fatal(err)
			}
			// 檔案大小 20 故意大於檢查點 10（模擬亂序寫入擴張檔案大小）
			if err := os.WriteFile(partPath, []byte("0123456789abcdefghij"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.checkpoint != "" {
				if err := os.WriteFile(partPath+".contig", []byte(tc.checkpoint), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			fetcher := &offsetRecorder{}
			w := NewWorker(fetcher, svc, WorkerOptions{
				DownloadsDir: t.TempDir(),
				TempDir:      tempDir,
				ExtractDir:   t.TempDir(),
				FilesDir:     filesDir,
			})
			if err := w.RunTask(ctx, task.ID); err != nil {
				t.Fatalf("RunTask 失敗: %v", err)
			}
			if fetcher.sawOffset != tc.wantOffset {
				t.Errorf("續傳 offset = %d，預期 %d", fetcher.sawOffset, tc.wantOffset)
			}
		})
	}
}
