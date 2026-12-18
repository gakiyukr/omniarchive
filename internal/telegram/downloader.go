package telegram

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	gotdTelegram "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
)

// DownloadProgress 為單檔下載的進度回調參數（done 已含續傳起點，total 為全檔大小）。
type DownloadProgress func(done, total int64)

// downloadChunkSizeKB 為進度回調節流間隔（毫秒）；gotd 每 chunk 觸發一次回調，
// 直接落庫會造成 SQLite 寫入過載（架構風險 #5）。
const progressThrottle = 200 * time.Millisecond

// partSize 為 gotd Downloader 預設分塊大小；withOffset 必須對齊此倍數。
const partSize = 512 * 1024

// partCheckpointSuffix 為連續前綴檢查點檔後綴（與 .part 同目錄）。
const partCheckpointSuffix = ".contig"

func partCheckpointPath(partPath string) string {
	return partPath + partCheckpointSuffix
}

// LoadPartCheckpoint 讀取 .part 的連續前綴檢查點（DownloadMedia 維護）。
// ok=false 表示檢查點不存在或無效（例如舊版本殘留的 .part）：呼叫方必須
// 從頭下載，絕不可用檔案大小猜測可續傳前綴。
func LoadPartCheckpoint(partPath string) (int64, bool) {
	data, err := os.ReadFile(partCheckpointPath(partPath))
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// writePartCheckpoint 以 temp + rename 原子寫入連續前綴（僅同一下載者使用）。
func writePartCheckpoint(partPath string, offset int64) error {
	path := partCheckpointPath(partPath)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(offset, 10)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// partTracker 包裝 .part 的 WriterAt，追蹤由起始 offset 起「連續已寫入」
// 的位元組前綴。gotd 多執行緒下 WriteAt 可能亂序（高位移先寫入使檔案大小
// 超前於實際連續前綴）；只有本追蹤器的前綴可安全作為續傳起點，直接信任
// st.Size() 會跳過未寫入區段，續傳出充滿零洞的損壞檔。
type partTracker struct {
	mu      sync.Mutex
	w       io.WriterAt
	prefix  int64
	pending map[int64]int64 // start > prefix 的區間 [start,end)，待缺口補上後合併
}

func newPartTracker(w io.WriterAt, start int64) *partTracker {
	return &partTracker{w: w, prefix: start, pending: make(map[int64]int64)}
}

// WriteAt 直接寫入底層檔案（保留平行下載效能），並更新連續前綴。
func (t *partTracker) WriteAt(p []byte, off int64) (int, error) {
	n, err := t.w.WriteAt(p, off)
	if n > 0 {
		t.mu.Lock()
		t.mark(off, off+int64(n))
		t.mu.Unlock()
	}
	return n, err
}

// mark 記錄已寫入區間 [start,end) 並向前合併所有可接續的 pending 區間。
func (t *partTracker) mark(start, end int64) {
	if end <= t.prefix {
		return
	}
	if start < t.prefix {
		start = t.prefix
	}
	if start > t.prefix {
		if old, ok := t.pending[start]; !ok || end > old {
			t.pending[start] = end
		}
		return
	}
	t.prefix = end
	for {
		advanced := false
		for s, e := range t.pending {
			if s > t.prefix {
				continue
			}
			if e > t.prefix {
				t.prefix = e
			}
			delete(t.pending, s)
			advanced = true
		}
		if !advanced {
			break
		}
	}
}

// Contiguous 回傳目前連續前綴（可安全續傳的絕對位元組位移）。
func (t *partTracker) Contiguous() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.prefix
}

// DownloadMedia 下載媒體到 partPath（.part 檔），支持 offset 斷點續傳。
//
// 續傳語意（架構 §6.5 規則 R3）：呼叫方傳入的 partOffset 必須是「連續
// 已寫入前綴」（Worker 從與 .part 同目錄的檢查點讀取）。gotd 多執行緒
// 寫入可能亂序，故函式會：
//  1. 將 offset 對齊到 partSize 倍數並截斷檔案至該位置（丟棄亂序尾端與
//     舊版無檢查點的不可信內容）；
//  2. 以 partTracker 追蹤連續前綴，進度回調與 .contig 檢查點只記錄該前綴；
//  3. 完成後驗證連續前綴等於檔案大小（已知 size 時），否則視為未完成。
//
// fileReference 刷新由呼叫方先行完成（FetchMessage → ExtractMedia）。
func (m *Manager) DownloadMedia(ctx context.Context, info MediaInfo, partPath string, partOffset int64, threads int, onProgress DownloadProgress) error {
	if err := os.MkdirAll(filepath.Dir(partPath), 0o750); err != nil {
		return fmt.Errorf("telegram: 建立下載目錄失敗: %w", err)
	}

	// 以讀寫模式開啟既有 .part（不存在則建立）；不使用 O_TRUNC 因為可能續傳。
	file, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("telegram: 開啟 part 檔失敗: %w", err)
	}
	defer file.Close()

	fi, err := file.Stat()
	if err != nil {
		return fmt.Errorf("telegram: 讀取 part 檔狀態失敗: %w", err)
	}
	offset := partOffset
	if offset < 0 || offset > fi.Size() {
		offset = 0
	}
	if offset > 0 {
		offset -= offset % partSize
	}
	// 截斷到安全對齊點：移除亂序寫入的高位移資料，也移除上一個不完整區塊
	// （該區塊會從 offset 起重新下載，換取檔案前綴嚴格連續）。
	if err := file.Truncate(offset); err != nil {
		return fmt.Errorf("telegram: 截斷 part 檔失敗: %w", err)
	}
	if offset == 0 {
		_ = os.Remove(partCheckpointPath(partPath))
	}

	tracker := newPartTracker(file, offset)

	err = m.Run(ctx, func(ctx context.Context, client *gotdTelegram.Client, api *tg.Client) error {
		// api 必須傳給 builder：後續 hashes 等請求需要
		d := downloader.NewDownloader()
		builder := d.Download(api, info.Location).
			WithThreads(threads).
			WithSize(info.Size)
		if offset > 0 {
			builder = builder.WithOffset(offset)
		}

		var (
			mu       sync.Mutex
			lastCall time.Time
		)
		builder = builder.WithProgress(func(done, total int64) {
			now := time.Now()
			mu.Lock()
			shouldEmit := now.Sub(lastCall) >= progressThrottle || (total > 0 && done >= total)
			if shouldEmit {
				lastCall = now
			}
			mu.Unlock()
			if !shouldEmit {
				return
			}
			// 只回報連續前綴：Worker 落庫的 part_offset 必須可安全續傳
			contig := tracker.Contiguous()
			_ = writePartCheckpoint(partPath, contig)
			if onProgress != nil {
				onProgress(contig, total)
			}
		})

		if _, err := builder.Parallel(ctx, tracker); err != nil {
			// 失敗／取消：同步已寫入資料與連續前綴檢查點，供下次安全續傳
			_ = file.Sync()
			_ = writePartCheckpoint(partPath, tracker.Contiguous())
			return fmt.Errorf("telegram: 下載失敗: %w", err)
		}

		// 成功：先刷寫檔案再驗證連續前綴是否涵蓋完整內容
		if err := file.Sync(); err != nil {
			return fmt.Errorf("telegram: 刷寫 part 檔失敗: %w", err)
		}
		contig := tracker.Contiguous()
		if info.Size > 0 && contig != info.Size {
			_ = writePartCheckpoint(partPath, contig)
			return fmt.Errorf("telegram: 下載長度不符（連續前綴 %d，預期 %d）", contig, info.Size)
		}
		// 清除可能超出連續前綴的亂序尾端
		if err := file.Truncate(contig); err != nil {
			return fmt.Errorf("telegram: 調整 part 檔長度失敗: %w", err)
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("telegram: 刷寫 part 檔失敗: %w", err)
		}
		// 成功：檢查點功成身退（part 檔由呼叫方 rename 發布）
		_ = os.Remove(partCheckpointPath(partPath))
		return nil
	})
	return err
}
