package service

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// 綁定賬號的 ScanService：
//   - 只讀該賬號 account_chats 的 hash，不回退全域值；
//   - 缺專屬 hash 時以該賬號解析頻道並寫回 account_chats；
//   - upsertChat 不覆寫全域 chats.access_hash。
func TestScanServiceAccountAccessHashIsolation(t *testing.T) {
	fake := &fakeScanTelegram{
		resolveChannelIDFn: func(ctx context.Context, ids []int64) ([]*tg.Channel, error) {
			return []*tg.Channel{{ID: 5001, AccessHash: 888, Title: "CH", Username: "ch"}}, nil
		},
	}
	_, db := newTestScanService(t, fake)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `INSERT INTO chats
		(peer_type, peer_id, title, username, access_hash, chat_kind, created_at, updated_at)
		VALUES ('channel', 5001, 'global', 'ch', 111, 'broadcast', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO account_chats
		(account_id, peer_type, peer_id, access_hash, updated_at)
		VALUES (7, 'channel', 5001, 777, 1)`); err != nil {
		t.Fatal(err)
	}
	peer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 5001}

	svc7 := NewScanServiceForAccount(7, nil, db, nil)
	svc7.mgr = fake
	if h, ok, err := svc7.chatAccessHash(ctx, peer); err != nil || !ok || h != 777 {
		t.Fatalf("賬號 7 應取得專屬 hash 777，得 h=%d ok=%v err=%v", h, ok, err)
	}
	if fake.resolveChCalls != 0 {
		t.Errorf("已有專屬 hash 時不應重新解析，呼叫 %d 次", fake.resolveChCalls)
	}

	// 賬號 8 無專屬紀錄：以該賬號解析並寫回 account_chats，不可借用全域 111
	svc8 := NewScanServiceForAccount(8, nil, db, nil)
	svc8.mgr = fake
	if h, ok, err := svc8.chatAccessHash(ctx, peer); err != nil || !ok || h != 888 {
		t.Fatalf("賬號 8 應解析並取得 hash 888，得 h=%d ok=%v err=%v", h, ok, err)
	}
	if fake.resolveChCalls != 1 {
		t.Errorf("賬號 8 應呼叫 ResolveChannelIDs 一次，得 %d", fake.resolveChCalls)
	}
	var cached int64
	if err := db.QueryRow(`SELECT access_hash FROM account_chats
		WHERE account_id = 8 AND peer_type = 'channel' AND peer_id = 5001`).Scan(&cached); err != nil || cached != 888 {
		t.Fatalf("應寫回賬號 8 專屬 hash 888，得 %d (err=%v)", cached, err)
	}
	var globalHash int64
	if err := db.QueryRow(`SELECT access_hash FROM chats
		WHERE peer_type = 'channel' AND peer_id = 5001`).Scan(&globalHash); err != nil || globalHash != 111 {
		t.Fatalf("全域 chats.access_hash 應維持 111，得 %d (err=%v)", globalHash, err)
	}

	// upsertChat 綁定賬號時不能覆寫全域 hash
	if err := svc7.upsertChat(telegram.PeerRef{
		Type: telegram.PeerChannel, ID: 5001, AccessHash: 777, HasAccessHash: true,
	}, "CH", "ch", "broadcast"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT access_hash FROM chats
		WHERE peer_type = 'channel' AND peer_id = 5001`).Scan(&globalHash); err != nil || globalHash != 111 {
		t.Fatalf("upsertChat 不應覆寫全域 hash，得 %d (err=%v)", globalHash, err)
	}

	// 非頻道 peer 缺專屬 hash 時不可回退全域值（直接報錯）
	svc9 := NewScanServiceForAccount(9, nil, db, nil)
	svc9.mgr = fake
	if _, ok, err := svc9.chatAccessHash(ctx, telegram.PeerRef{Type: telegram.PeerUser, ID: 42}); err == nil || ok {
		t.Fatalf("無專屬 hash 的用戶 peer 應報錯而非回退全域，得 ok=%v err=%v", ok, err)
	}
}
