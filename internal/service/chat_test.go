package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// newTestChatService 建立僅操作資料庫的 ChatService（mgr 為 nil，不觸發連線）。
func newTestChatService(t *testing.T) *ChatService {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return NewChatService(nil, db, nil)
}

func TestSaveChatsAndList(t *testing.T) {
	svc := newTestChatService(t)

	infos := []ChatInfo{
		{Type: telegram.PeerChannel, ID: 1001, Title: "頻道 A", Username: "channela", AccessHash: 111, HasAccessHash: true, Kind: "broadcast"},
		{Type: telegram.PeerChannel, ID: 1002, Title: "超級群 B", AccessHash: 222, HasAccessHash: true, Kind: "megagroup"},
		{Type: telegram.PeerChat, ID: 2001, Title: "普通群 C", Kind: "basic_group"}, // 無 access_hash → NULL
		{Type: telegram.PeerUser, ID: 3001, Title: "王小明", Username: "ming", AccessHash: 333, HasAccessHash: true, Kind: "private"},
	}
	if err := svc.saveChats(infos); err != nil {
		t.Fatalf("saveChats 失敗: %v", err)
	}

	// 全量列出
	chats, err := svc.List(context.Background(), "", "")
	if err != nil {
		t.Fatalf("List 失敗: %v", err)
	}
	if len(chats) != len(infos) {
		t.Fatalf("應列出 %d 筆，得 %d", len(infos), len(chats))
	}

	// chat 型的 access_hash 應為 NULL；channel/user 型應為空 PeerRef 編碼正確
	var foundChatNull, foundChannel bool
	for _, c := range chats {
		switch c.PeerRef {
		case "chat:2001":
			foundChatNull = true
			if c.Kind != "basic_group" {
				t.Errorf("普通群 chat_kind 應為 basic_group，得 %q", c.Kind)
			}
		case "channel:1001":
			foundChannel = true
			if c.Username != "channela" {
				t.Errorf("頻道用戶名應為 channela，得 %q", c.Username)
			}
		}
	}
	if !foundChatNull || !foundChannel {
		t.Errorf("PeerRef 編碼遺漏：chatNull=%v channel=%v", foundChatNull, foundChannel)
	}

	// 搜尋過濾
	chats, err = svc.List(context.Background(), "頻道", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].Title != "頻道 A" {
		t.Errorf("搜尋「頻道」應僅命中頻道 A，得 %v", chats)
	}

	// kind 過濾
	chats, err = svc.List(context.Background(), "", "megagroup")
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].PeerRef != "channel:1002" {
		t.Errorf("kind=megagroup 應僅命中 channel:1002，得 %v", chats)
	}
}

func TestSaveChatsUpsert(t *testing.T) {
	svc := newTestChatService(t)

	// 首次寫入
	if err := svc.saveChats([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 5001, Title: "舊標題", AccessHash: 1, HasAccessHash: true, Kind: "broadcast"},
	}); err != nil {
		t.Fatal(err)
	}

	// 二次同步：標題變更應更新（同一複合主鍵）
	if err := svc.saveChats([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 5001, Title: "新標題", AccessHash: 1, HasAccessHash: true, Kind: "broadcast"},
	}); err != nil {
		t.Fatal(err)
	}

	chats, err := svc.List(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 {
		t.Fatalf("upsert 後應仍為 1 筆，得 %d", len(chats))
	}
	if chats[0].Title != "新標題" {
		t.Errorf("upsert 應更新標題，得 %q", chats[0].Title)
	}
}

func TestSaveChatsAccessHashNullSemantics(t *testing.T) {
	svc := newTestChatService(t)

	// channel 型先無 hash（NULL）後補上（HasAccessHash=true）
	if err := svc.saveChats([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 6001, Title: "未同步 hash"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveChats([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 6001, Title: "已補 hash", AccessHash: 777, HasAccessHash: true, Kind: "broadcast"},
	}); err != nil {
		t.Fatal(err)
	}

	// 資料庫層驗證：upsert 後 hash 應為 777（非 NULL）
	var hash *int64
	if err := svc.db.QueryRow(
		"SELECT access_hash FROM chats WHERE peer_type='channel' AND peer_id=6001",
	).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash == nil || *hash != 777 {
		t.Errorf("upsert 後 access_hash 應為 777，得 %v", hash)
	}
}

// 綁定賬號的聊天同步不得覆寫全域 chats.access_hash（避免多帳號混用），
// 且要把該賬號專屬 hash 寫入 account_chats。
func TestSaveChatsForAccountPreservesGlobalHash(t *testing.T) {
	svc := newTestChatService(t)
	if err := svc.saveChats([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 7001, Title: "global", AccessHash: 111, HasAccessHash: true, Kind: "broadcast"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveChatsForAccount([]ChatInfo{
		{Type: telegram.PeerChannel, ID: 7001, Title: "account5", AccessHash: 222, HasAccessHash: true, Kind: "broadcast"},
	}, 5); err != nil {
		t.Fatal(err)
	}
	var globalHash int64
	if err := svc.db.QueryRow(
		"SELECT access_hash FROM chats WHERE peer_type='channel' AND peer_id=7001").Scan(&globalHash); err != nil {
		t.Fatal(err)
	}
	if globalHash != 111 {
		t.Errorf("全域 chats.access_hash 不應被賬號 5 覆寫，得 %d", globalHash)
	}
	var accHash int64
	if err := svc.db.QueryRow(
		"SELECT access_hash FROM account_chats WHERE account_id=5 AND peer_type='channel' AND peer_id=7001").
		Scan(&accHash); err != nil {
		t.Fatal(err)
	}
	if accHash != 222 {
		t.Errorf("account_chats 應寫入賬號 5 的 hash 222，得 %d", accHash)
	}
}
