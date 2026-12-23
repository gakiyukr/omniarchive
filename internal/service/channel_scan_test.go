package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// fakeRangeScanner 記錄收到的參數並回傳預設結果。
type fakeRangeScanner struct {
	gotPeer telegram.PeerRef
	gotOpt  telegram.ChannelScanOptions
	result  *telegram.ChannelScanResult
	err     error
	calls   int
}

func (f *fakeRangeScanner) ScanChannelRange(_ context.Context, peer telegram.PeerRef,
	opt telegram.ChannelScanOptions, onProgress func(scanned, collected int)) (*telegram.ChannelScanResult, error) {
	f.calls++
	f.gotPeer, f.gotOpt = peer, opt
	if f.err != nil {
		return nil, f.err
	}
	if onProgress != nil {
		onProgress(len(f.result.Rows), len(f.result.Rows))
	}
	return f.result, nil
}

// fakeChannelResolve 提供 peer 解析所需的最小實作。
type fakeChannelResolve struct {
	resolvePeer  telegram.PeerRef
	resolveTitle string
	resolveErr   error
}

func (f *fakeChannelResolve) ResolveUsername(context.Context, string) (telegram.PeerRef, string, error) {
	return f.resolvePeer, f.resolveTitle, f.resolveErr
}
func (f *fakeChannelResolve) FetchMessage(context.Context, telegram.PeerRef, int64) (*tg.Message, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeChannelResolve) FetchDiscussion(context.Context, telegram.PeerRef, int64) (telegram.PeerRef, int64, string, error) {
	return telegram.PeerRef{}, 0, "", errors.New("not implemented")
}
func (f *fakeChannelResolve) ScanComments(context.Context, telegram.PeerRef, int64, telegram.ScanFilter) ([]telegram.MessageRow, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeChannelResolve) ProbeAlbumMessages(context.Context, telegram.PeerRef, int64, int64) ([]int64, []*tg.Message, error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeChannelResolve) ResolveChannelIDs(context.Context, []int64) ([]*tg.Channel, error) {
	return nil, errors.New("not implemented")
}

func newChannelScanTestEnv(t *testing.T, fake *fakeChannelResolve, scanner *fakeRangeScanner) (*ChannelScanService, *database.DB) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	scan := &ScanService{mgr: fake, db: db, log: log}
	return newChannelScanService(scan, scanner, db, log), db
}

// 終點必須明確指定，且只能一種。
func TestChannelScanRequiresExactlyOneStop(t *testing.T) {
	scanner := &fakeRangeScanner{result: &telegram.ChannelScanResult{}}
	svc, _ := newChannelScanTestEnv(t, &fakeChannelResolve{}, scanner)
	ctx := context.Background()

	if _, err := svc.Scan(ctx, ChannelScanRequest{PeerInput: "@ch"}, nil); err == nil {
		t.Fatal("未指定終點應被拒絕")
	}
	if _, err := svc.Scan(ctx, ChannelScanRequest{PeerInput: "@ch", UntilID: 5, All: true}, nil); err == nil {
		t.Fatal("同時指定多種終點應被拒絕")
	}
	if _, err := svc.Scan(ctx, ChannelScanRequest{PeerInput: "@ch", SinceDate: time.Now(), UntilID: 5}, nil); err == nil {
		t.Fatal("日期與 ID 同時指定應被拒絕")
	}
	if scanner.calls != 0 {
		t.Fatalf("驗證失敗不應啟動掃描，得 %d 次", scanner.calls)
	}
}

// 成功掃描：預設媒體類型、預設上限、結果落庫、ID 升序。
func TestChannelScanDefaultsAndPersistence(t *testing.T) {
	tgPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 777, AccessHash: 42, HasAccessHash: true}
	scanner := &fakeRangeScanner{result: &telegram.ChannelScanResult{
		Scanned: 10,
		Rows: []telegram.MessageRow{
			{MessageID: 101, Date: 1700000000, MediaType: string(telegram.MediaPhoto), FileName: "a.jpg"},
			{MessageID: 105, Date: 1700000300, MediaType: string(telegram.MediaVideo), FileName: "b.mp4"},
		},
		ReachedStart: true,
	}}
	svc, db := newChannelScanTestEnv(t, &fakeChannelResolve{resolvePeer: tgPeer, resolveTitle: "Demo"}, scanner)

	out, err := svc.Scan(context.Background(), ChannelScanRequest{PeerInput: "@demo", All: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.MessageIDs) != 2 || out.MessageIDs[0] != 101 || out.MessageIDs[1] != 105 {
		t.Fatalf("ID 應升序回傳，得 %v", out.MessageIDs)
	}
	if out.Title != "Demo" || !out.ReachedStart || out.Scanned != 10 {
		t.Fatalf("統計不符: %+v", out)
	}
	// 預設媒體類型與上限
	if len(scanner.gotOpt.MediaKinds) != 4 {
		t.Fatalf("預設應收集圖片與視頻 4 類，得 %v", scanner.gotOpt.MediaKinds)
	}
	if scanner.gotOpt.MaxItems != ChannelScanDefaultMaxItems {
		t.Fatalf("預設上限應為 %d，得 %d", ChannelScanDefaultMaxItems, scanner.gotOpt.MaxItems)
	}
	// 落庫：建立任務時 Create 會逐筆查 messages
	for _, id := range []int64{101, 105} {
		var mediaType, name string
		if err := db.QueryRow(`SELECT media_type, file_name FROM messages
			WHERE peer_type = 'channel' AND peer_id = 777 AND message_id = ?`, id).
			Scan(&mediaType, &name); err != nil {
			t.Fatalf("message %d 未落庫: %v", id, err)
		}
		if mediaType == "" || name == "" {
			t.Fatalf("message %d 欄位不完整: %q %q", id, mediaType, name)
		}
	}
}

// 自訂類型與上限會被傳給掃描器；超過硬上限會被夾住。
func TestChannelScanOptionsPassThroughAndClamp(t *testing.T) {
	tgPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 1, HasAccessHash: true}
	scanner := &fakeRangeScanner{result: &telegram.ChannelScanResult{}}
	svc, _ := newChannelScanTestEnv(t, &fakeChannelResolve{resolvePeer: tgPeer}, scanner)
	ctx := context.Background()

	if _, err := svc.Scan(ctx, ChannelScanRequest{
		PeerInput: "@x", SinceDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		MediaKinds: []telegram.MediaKind{telegram.MediaPhoto}, MaxItems: 50,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if len(scanner.gotOpt.MediaKinds) != 1 || scanner.gotOpt.MediaKinds[0] != telegram.MediaPhoto {
		t.Fatalf("自訂類型應原樣傳入，得 %v", scanner.gotOpt.MediaKinds)
	}
	if scanner.gotOpt.MaxItems != 50 {
		t.Fatalf("自訂上限應為 50，得 %d", scanner.gotOpt.MaxItems)
	}
	if !scanner.gotOpt.SinceDate.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("日期應原樣傳入，得 %v", scanner.gotOpt.SinceDate)
	}

	if _, err := svc.Scan(ctx, ChannelScanRequest{
		PeerInput: "@x", All: true, MaxItems: ChannelScanMaxMaxItems + 1,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if scanner.gotOpt.MaxItems != ChannelScanMaxMaxItems {
		t.Fatalf("超過硬上限應夾住為 %d，得 %d", ChannelScanMaxMaxItems, scanner.gotOpt.MaxItems)
	}
}

// 私有頻道需要已知 access_hash；未知時給可操作的錯誤。
func TestChannelScanPrivatePeerRequiresAccessHash(t *testing.T) {
	scanner := &fakeRangeScanner{result: &telegram.ChannelScanResult{}}
	svc, _ := newChannelScanTestEnv(t, &fakeChannelResolve{}, scanner)

	_, err := svc.Scan(context.Background(), ChannelScanRequest{PeerInput: "channel:12345", All: true}, nil)
	if err == nil {
		t.Fatal("未知 access_hash 的私有頻道應報錯")
	}
	if !strings.Contains(err.Error(), "不在聊天列表") {
		t.Fatalf("錯誤應提示先 chats sync，得 %v", err)
	}
}

// 掃描器回錯時直接回傳，不落庫。
func TestChannelScanPropagatesScannerError(t *testing.T) {
	scanner := &fakeRangeScanner{err: context.Canceled}
	svc, _ := newChannelScanTestEnv(t, &fakeChannelResolve{
		resolvePeer: telegram.PeerRef{Type: telegram.PeerChannel, ID: 9, HasAccessHash: true},
	}, scanner)

	_, err := svc.Scan(context.Background(), ChannelScanRequest{PeerInput: "@x", All: true}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("應回傳掃描器錯誤，得 %v", err)
	}
}
