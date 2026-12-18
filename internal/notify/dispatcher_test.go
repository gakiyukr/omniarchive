package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gakiyukr/tg-archive/internal/crypt"
	"github.com/gakiyukr/tg-archive/internal/database"
)

func TestWebhookCRUDAndHMACDispatch(t *testing.T) {
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	key, err := crypt.EnsureKey(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		gotBody []byte
		gotSig  string
		gotEv   string
		doneCh  = make(chan struct{}, 2)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = b
		gotSig = r.Header.Get("X-TG-Archive-Signature")
		gotEv = r.Header.Get("X-TG-Archive-Event")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case doneCh <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	svc := NewService(db, key, nil)
	svc.http = srv.Client()

	ctx := context.Background()
	secret := "super-secret-hmac-key"
	row, err := svc.Create(ctx, HookInput{
		Name:    "測試 Webhook",
		Kind:    KindWebhook,
		Target:  srv.URL,
		Secret:  secret,
		Events:  []string{EventTaskCompleted},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("Create Webhook 失敗: %v", err)
	}
	if !row.HasSecret {
		t.Fatal("應標記 has_secret=true")
	}

	// 測試內建進程 Listener
	listenerHit := make(chan Event, 1)
	svc.AddListener(func(_ context.Context, ev Event) {
		listenerHit <- ev
	})

	// 派發任務完成事件
	svc.Dispatch(Event{
		Type:   EventTaskCompleted,
		TaskID: 77,
		Title:  "範例任務",
		Status: "completed",
	})

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("逾時未收到 Webhook 派發")
	}
	select {
	case ev := <-listenerHit:
		if ev.TaskID != 77 {
			t.Fatalf("Listener 收到錯誤任務 ID: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("逾時未收到進程內 Listener 事件")
	}

	mu.Lock()
	body, sig, evHdr := gotBody, gotSig, gotEv
	mu.Unlock()

	if evHdr != EventTaskCompleted {
		t.Fatalf("事件標頭不符: %q", evHdr)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if sig != wantSig {
		t.Fatalf("HMAC 簽章不符: got=%q want=%q", sig, wantSig)
	}

	// 驗證 Test 與 Delete
	if err := svc.Test(ctx, row.ID); err != nil {
		t.Fatalf("Test Webhook 失敗: %v", err)
	}
	if err := svc.Delete(ctx, row.ID); err != nil {
		t.Fatalf("Delete Webhook 失敗: %v", err)
	}
}
