package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gotd/td/session"

	"github.com/gakiyukr/omniarchive/internal/crypt"
)

func newTestStorage(t *testing.T) *EncryptedFileStorage {
	t.Helper()
	key, err := crypt.EnsureKey(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	return &EncryptedFileStorage{
		Path: filepath.Join(t.TempDir(), "session.enc"),
		Key:  key,
	}
}

func TestStorageRoundtrip(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()

	data := []byte(`{"Version":1,"Data":{"AuthKey":"…"}}`)
	if err := s.StoreSession(ctx, data); err != nil {
		t.Fatalf("儲存失敗: %v", err)
	}
	if !s.Exists() {
		t.Fatal("儲存後 session 檔應存在")
	}

	got, err := s.LoadSession(ctx)
	if err != nil {
		t.Fatalf("載入失敗: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("往返資料不一致")
	}
}

func TestStorageEncryptedOnDisk(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()

	plain := []byte("這是明文 session 內容，絕不可直接出現在磁碟檔案中")
	if err := s.StoreSession(ctx, plain); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, plain) {
		t.Fatal("session 檔案內容不得包含明文")
	}
}

func TestLoadSessionNotFound(t *testing.T) {
	s := newTestStorage(t)
	_, err := s.LoadSession(context.Background())
	if !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("無 session 時應回傳 session.ErrNotFound，得 %v", err)
	}
}

func TestLoadSessionWrongKey(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	if err := s.StoreSession(ctx, []byte("payload")); err != nil {
		t.Fatal(err)
	}

	// 換一把 master key（模擬金鑰遺失後重新生成）
	key2, err := crypt.EnsureKey(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	s.Key = key2

	if _, err := s.LoadSession(ctx); err == nil {
		t.Fatal("錯誤金鑰解密 session 應回傳錯誤")
	}
}

func TestClear(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()

	// 不存在時 Clear 不應報錯
	if err := s.Clear(ctx); err != nil {
		t.Fatalf("Clear 不存在的 session 不應報錯: %v", err)
	}

	if err := s.StoreSession(ctx, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatalf("Clear 失敗: %v", err)
	}
	if s.Exists() {
		t.Fatal("Clear 後 session 檔不應存在")
	}
}

func TestStoreSessionOverwrites(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()

	if err := s.StoreSession(ctx, []byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreSession(ctx, []byte("new")); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Fatalf("重複儲存應覆寫，得 %q", got)
	}
}

// TestStorageConcurrentWrites 驗證多執行緒同時讀寫同一份加密 session 檔：
// 過去共用固定 .tmp 會互相截斷／rename 失敗或寫出混合密文；現在必須全部成功。
func TestStorageConcurrentWrites(t *testing.T) {
	s := newTestStorage(t)
	const (
		workers = 8
		iters   = 25
	)
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf(`{"worker":%d,"pad":"%s"}`,
				id, strings.Repeat("x", 256)))
			for i := 0; i < iters; i++ {
				if err := s.StoreSession(context.Background(), payload); err != nil {
					errCh <- fmt.Errorf("worker %d store: %w", id, err)
					return
				}
				got, err := s.LoadSession(context.Background())
				if err != nil {
					errCh <- fmt.Errorf("worker %d load: %w", id, err)
					return
				}
				if !bytes.Equal(got, payload) &&
					(!bytes.HasPrefix(got, []byte(`{"worker":`)) || !bytes.HasSuffix(got, []byte("}"))) {
					errCh <- fmt.Errorf("worker %d 讀到損毀內容 %q", id, got)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if _, err := s.LoadSession(context.Background()); err != nil {
		t.Fatalf("併發寫入後最終 session 無法讀取: %v", err)
	}
}
