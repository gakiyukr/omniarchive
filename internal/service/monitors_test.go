package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/config"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

func TestMonitorServiceCRUDAndFilter(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	taskSvc := tasks.NewService(db)
	svc := NewMonitorService(db, taskSvc, nil, nil, nil)

	now := time.Now().UnixMilli()
	res, err := db.ExecContext(ctx, `INSERT INTO channel_monitors
		(peer_type, peer_id, title, username, enabled, interval_seconds, last_message_id,
		 dest_name, target_remote, auto_upload, keep_local, extract, password_mode,
		 password_ids, media_kinds, last_checked_at, last_task_id, last_error, created_at, updated_at)
		VALUES ('channel', 1001, 'Test Channel', 'testch', 1, 300, 50,
		 'testch', 'gdrive:tg', 1, 1, 0, 'none', '[]', '["photo","video"]', 0, 0, '', ?, ?)`,
		now, now)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()

	list, err := svc.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("List 應回傳 1 筆，得 %d (err=%v)", len(list), err)
	}
	if list[0].IntervalSeconds != 300 || len(list[0].MediaKinds) != 2 {
		t.Errorf("讀取監聽欄位不符: %+v", list[0])
	}

	// 更新頻率（低於 30 秒應拒絕）
	badInt := 10
	if _, err := svc.Update(ctx, id, UpdateMonitorParams{IntervalSeconds: &badInt}); err == nil {
		t.Error("頻率 < 30 秒應拒絕")
	}

	goodInt := 120
	updated, err := svc.Update(ctx, id, UpdateMonitorParams{IntervalSeconds: &goodInt})
	if err != nil || updated.IntervalSeconds != 120 {
		t.Fatalf("Update 頻率失敗: %v (%+v)", err, updated)
	}

	toggled, err := svc.Toggle(ctx, id, false)
	if err != nil || toggled.Enabled {
		t.Fatalf("Toggle(false) 失敗: %v", err)
	}

	// 測試媒體過濾與正文正則過濾
	rows := []telegram.MessageRow{
		{MessageID: 51, MediaType: "photo", Text: "#動畫 截圖"},
		{MessageID: 52, MediaType: "document", Text: "附件"},
		{MessageID: 53, MediaType: "video", Text: "#實況 錄影"},
	}
	filtered := filterMonitorRows(rows, updated.MediaKinds, "")
	if len(filtered) != 2 || filtered[0].MessageID != 51 || filtered[1].MessageID != 53 {
		t.Errorf("媒體過濾結果不符: %+v", filtered)
	}
	regexFiltered := filterMonitorRows(rows, updated.MediaKinds, `#動畫`)
	if len(regexFiltered) != 1 || regexFiltered[0].MessageID != 51 {
		t.Errorf("正文正則過濾結果不符: %+v", regexFiltered)
	}

	// 測試 saveMonitorMessages 落庫
	peer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 1001}
	if err := svc.saveMonitorMessages(ctx, peer, filtered); err != nil {
		t.Fatalf("saveMonitorMessages 失敗: %v", err)
	}
	var msgCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM messages WHERE peer_id = 1001").Scan(&msgCount); err != nil || msgCount != 2 {
		t.Errorf("應寫入 2 則訊息，得 %d (err=%v)", msgCount, err)
	}

	if err := svc.Delete(ctx, id); err != nil {
		t.Fatalf("Delete 失敗: %v", err)
	}
	if _, err := svc.Get(ctx, id); err != ErrMonitorNotFound {
		t.Errorf("刪除後應回傳 ErrMonitorNotFound，得 %v", err)
	}
}

func TestParseMonitorTargetInputAndRemoteNorm(t *testing.T) {
	cases := []struct {
		raw      string
		wantUser string
		wantID   int64
		wantErr  bool
	}{
		{"@my_channel", "my_channel", 0, false},
		{"https://t.me/my_channel", "my_channel", 0, false},
		{"t.me/my_channel/1234", "my_channel", 0, false},
		{"https://telegram.me/s/my_channel?foo=1", "my_channel", 0, false},
		{"https://t.me/c/2147483647/99", "", 2147483647, false},
		{"https://t.me/c/2147483647", "", 2147483647, false},
		{"channel:998877", "", 998877, false},
		{"https://t.me/+abcdefg", "", 0, true},
		{"https://t.me/joinchat/abcdefg", "", 0, true},
		{"", "", 0, true},
	}
	for _, tc := range cases {
		u, chID, err := parseMonitorTargetInput(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("輸入 %q 預期失敗但成功（user=%q chID=%d）", tc.raw, u, chID)
			}
			continue
		}
		if err != nil {
			t.Errorf("輸入 %q 解析失敗: %v", tc.raw, err)
			continue
		}
		if u != tc.wantUser {
			t.Errorf("輸入 %q username 預期 %q，得 %q", tc.raw, tc.wantUser, u)
		}
		if chID != tc.wantID {
			t.Errorf("輸入 %q channelID 預期 %d，得 %d", tc.raw, tc.wantID, chID)
		}
	}

	if got := normalizeRemoteSpec("gdrive"); got != "gdrive:" {
		t.Errorf("純 remote 名應補冒號，得 %q", got)
	}
	if got := normalizeRemoteSpec("gdrive:archive/2026"); got != "gdrive:archive/2026" {
		t.Errorf("已含冒號的 remote 應保留，得 %q", got)
	}
	if got := normalizeRemoteSpec("  "); got != "" {
		t.Errorf("空白 remote 應正規化為空字串，得 %q", got)
	}
}

func TestMonitorLookupAccessHashPrefersAccountChats(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	_, err = db.ExecContext(ctx, `INSERT INTO chats (peer_type, peer_id, title, access_hash, created_at, updated_at)
		VALUES ('channel', 2001, 'ch', 1111, ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO accounts (id, label, session_path, enabled, created_at, updated_at)
		VALUES (7, 'acc7', 's7.enc', 1, ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO account_chats (account_id, peer_type, peer_id, access_hash, updated_at)
		VALUES (7, 'channel', 2001, 7777, ?)`, now)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewMonitorService(db, tasks.NewService(db), nil, nil, nil)
	peer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 2001}

	if h, ok := svc.lookupAccessHash(ctx, 7, peer); !ok || h != 7777 {
		t.Errorf("帳號 7 應取得專屬 hash 7777，得 h=%d ok=%v", h, ok)
	}
	if h, ok := svc.lookupAccessHash(ctx, 8, peer); ok {
		t.Errorf("無專屬紀錄的賬號 8 不可回退全域 chats hash 1111，得 h=%d ok=%v", h, ok)
	}
}

// 動態 fallback manager provider：憑證缺失時回錯，寫入憑證後可即時取得 Manager。
func TestMonitorFallbackManagerProvider(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc := NewMonitorService(db, tasks.NewService(db), nil, nil, nil)

	wantErr := errors.New("credentials not set")
	svc.SetFallbackManagerProvider(func(ctx context.Context) (*telegram.Manager, error) {
		return nil, wantErr
	})
	if _, _, err := svc.pickManager(ctx); !errors.Is(err, wantErr) {
		t.Fatalf("provider 錯誤應直接回傳，得 %v", err)
	}

	var key [crypt.KeySize]byte
	mgr, err := telegram.NewManager(config.TelegramConfig{APIID: 1, APIHash: "h"},
		filepath.Join(t.TempDir(), "s.enc"), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetFallbackManagerProvider(func(ctx context.Context) (*telegram.Manager, error) {
		return mgr, nil
	})
	accID, got, err := svc.pickManager(ctx)
	if err != nil || accID != 0 || got != mgr {
		t.Fatalf("provider 應提供動態 Manager，得 accID=%d mgr=%v err=%v", accID, got, err)
	}
}
