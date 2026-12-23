package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

type probeCall struct {
	peer      telegram.PeerRef
	msgID     int64
	groupedID int64
}

type fakeScanTelegram struct {
	resolveUsernameFn  func(ctx context.Context, username string) (telegram.PeerRef, string, error)
	fetchMessageFn     func(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error)
	fetchDiscussionFn  func(ctx context.Context, channel telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error)
	scanCommentsFn     func(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error)
	probeAlbumFn       func(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error)
	resolveChannelIDFn func(ctx context.Context, channelIDs []int64) ([]*tg.Channel, error)

	probeCalls      []probeCall
	fetchMsgCalls   []probeCall
	lastScanFilter  telegram.ScanFilter
	resolveChCalls  int
}

func (f *fakeScanTelegram) ResolveUsername(ctx context.Context, username string) (telegram.PeerRef, string, error) {
	return f.resolveUsernameFn(ctx, username)
}

func (f *fakeScanTelegram) FetchMessage(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error) {
	f.fetchMsgCalls = append(f.fetchMsgCalls, probeCall{peer: peer, msgID: messageID})
	return f.fetchMessageFn(ctx, peer, messageID)
}

func (f *fakeScanTelegram) FetchDiscussion(ctx context.Context, channel telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error) {
	if f.fetchDiscussionFn == nil {
		return telegram.PeerRef{}, 0, "", telegram.ErrNoDiscussion
	}
	return f.fetchDiscussionFn(ctx, channel, postID)
}

func (f *fakeScanTelegram) ScanComments(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error) {
	f.lastScanFilter = filter
	if f.scanCommentsFn == nil {
		return nil, nil
	}
	return f.scanCommentsFn(ctx, discussion, anchorID, filter)
}

func (f *fakeScanTelegram) ProbeAlbumMessages(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error) {
	f.probeCalls = append(f.probeCalls, probeCall{peer: peer, msgID: msgID, groupedID: groupedID})
	if f.probeAlbumFn == nil {
		return []int64{msgID}, nil, nil
	}
	return f.probeAlbumFn(ctx, peer, msgID, groupedID)
}

func (f *fakeScanTelegram) ResolveChannelIDs(ctx context.Context, channelIDs []int64) ([]*tg.Channel, error) {
	f.resolveChCalls++
	if f.resolveChannelIDFn == nil {
		return nil, fmt.Errorf("not found")
	}
	return f.resolveChannelIDFn(ctx, channelIDs)
}

func newTestScanService(t *testing.T, fake *fakeScanTelegram) (*ScanService, *database.DB) {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc := NewScanService(nil, db, nil)
	svc.mgr = fake
	return svc, db
}

func photoMsg(id int, groupedID int64, text string) *tg.Message {
	return &tg.Message{
		ID:        id,
		Date:      1700000000 + id,
		Message:   text,
		GroupedID: groupedID,
		Media:     &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(9000 + id)}},
	}
}

func TestResolveLinkCommentAlbumProbesDiscussionPeer(t *testing.T) {
	pubPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 1001, AccessHash: 11, HasAccessHash: true}
	discPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 2002, AccessHash: 22, HasAccessHash: true}
	c901 := photoMsg(901, 999, "評論圖1")
	c902 := photoMsg(902, 999, "")

	fake := &fakeScanTelegram{
		resolveUsernameFn: func(ctx context.Context, username string) (telegram.PeerRef, string, error) {
			return pubPeer, "公開頻道", nil
		},
		fetchDiscussionFn: func(ctx context.Context, ch telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error) {
			return discPeer, 800, "頻道討論群", nil
		},
		fetchMessageFn: func(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error) {
			if peer.ID != discPeer.ID || messageID != 901 {
				return nil, fmt.Errorf("unexpected FetchMessage(%s#%d)", peer.Ref(), messageID)
			}
			return c901, nil
		},
		probeAlbumFn: func(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error) {
			return []int64{901, 902}, []*tg.Message{c901, c902}, nil
		},
	}

	svc, db := newTestScanService(t, fake)
	res, err := svc.ResolveLink(context.Background(), "https://t.me/pubch/50?comment=901")
	if err != nil {
		t.Fatalf("ResolveLink 失敗: %v", err)
	}
	if res.PeerRef != "channel:2002" || res.MessageID != 901 {
		t.Fatalf("PeerRef/MessageID = %s#%d，預期 channel:2002#901", res.PeerRef, res.MessageID)
	}
	if len(fake.probeCalls) != 1 {
		t.Fatalf("ProbeAlbumMessages 呼叫 %d 次，預期 1", len(fake.probeCalls))
	}
	if fake.probeCalls[0].peer.ID != 2002 || fake.probeCalls[0].msgID != 901 {
		t.Errorf("ProbeAlbumMessages 參數 = %s#%d，預期 channel:2002#901",
			fake.probeCalls[0].peer.Ref(), fake.probeCalls[0].msgID)
	}
	if len(res.AlbumIDs) != 2 || res.AlbumIDs[0] != 901 || res.AlbumIDs[1] != 902 {
		t.Errorf("AlbumIDs = %v，預期 [901 902]", res.AlbumIDs)
	}

	var count int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM messages WHERE peer_type = 'channel' AND peer_id = 2002 AND message_id IN (901, 902)",
	).Scan(&count); err != nil || count != 2 {
		t.Errorf("討論群訊息應落庫 2 筆，實際 %d (err=%v)", count, err)
	}
}

func TestResolveLinkUserAlbumAndForwardMeta(t *testing.T) {
	userPeer := telegram.PeerRef{Type: telegram.PeerUser, ID: 3003, AccessHash: 33, HasAccessHash: true}
	m42 := photoMsg(42, 555, "私聊相冊")
	m42.FwdFrom = tg.MessageFwdHeader{
		FromID:      &tg.PeerChannel{ChannelID: 4004},
		ChannelPost: 88,
	}
	m43 := photoMsg(43, 555, "")

	fake := &fakeScanTelegram{
		resolveUsernameFn: func(ctx context.Context, username string) (telegram.PeerRef, string, error) {
			return userPeer, "Alice", nil
		},
		fetchMessageFn: func(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error) {
			return m42, nil
		},
		probeAlbumFn: func(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error) {
			return []int64{42, 43}, []*tg.Message{m42, m43}, nil
		},
	}

	svc, db := newTestScanService(t, fake)
	// 先寫入原頻道中繼資料，驗證轉發來源能補全標題與 @username
	srcPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 4004, AccessHash: 44, HasAccessHash: true}
	if err := svc.upsertChat(srcPeer, "來源頻道", "srcchan", "broadcast"); err != nil {
		t.Fatal(err)
	}

	res, err := svc.ResolveLink(context.Background(), "https://t.me/alice/42")
	if err != nil {
		t.Fatalf("ResolveLink 失敗: %v", err)
	}
	if len(res.AlbumIDs) != 2 || res.AlbumIDs[0] != 42 || res.AlbumIDs[1] != 43 {
		t.Errorf("PeerUser 相冊未還原：%v", res.AlbumIDs)
	}
	if res.Forwarded == nil || res.Forwarded.Title != "來源頻道" || res.Forwarded.Username != "srcchan" {
		t.Errorf("轉發來源應帶標題與 username，得 %+v", res.Forwarded)
	}

	var storedUser string
	if err := db.QueryRow("SELECT COALESCE(username,'') FROM chats WHERE peer_type='user' AND peer_id=3003").Scan(&storedUser); err != nil || storedUser != "alice" {
		t.Errorf("chats.username = %q (err=%v)，預期 alice", storedUser, err)
	}
}

func TestInspectForwardedEdgeCases(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		msg      *tg.Message
		wantNote string
		check    func(t *testing.T, ins *ForwardInspection)
	}{
		{
			name:     "non-forwarded",
			msg:      photoMsg(1, 0, "plain"),
			wantNote: "不是轉發",
		},
		{
			name: "privacy-protected",
			msg: &tg.Message{
				ID:      2,
				FwdFrom: tg.MessageFwdHeader{FromName: "隱私用戶"},
			},
			wantNote: "隱私保護",
			check: func(t *testing.T, ins *ForwardInspection) {
				if ins.Source == nil || ins.Source.FromName != "隱私用戶" {
					t.Errorf("Source.FromName = %+v，預期 隱私用戶", ins.Source)
				}
			},
		},
		{
			name: "basic-group-peer-chat",
			msg: &tg.Message{
				ID:      3,
				FwdFrom: tg.MessageFwdHeader{FromID: &tg.PeerChat{ChatID: 777}},
			},
			wantNote: "普通群組",
			check: func(t *testing.T, ins *ForwardInspection) {
				if ins.Source == nil || ins.Source.ChatID != 777 {
					t.Errorf("Source.ChatID = %+v，預期 777", ins.Source)
				}
			},
		},
		{
			name: "supergroup-zero-channel-post",
			msg: &tg.Message{
				ID:      4,
				FwdFrom: tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 888}, ChannelPost: 0},
			},
			wantNote: "未包含原頻道貼文 ID",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeScanTelegram{
				fetchMessageFn: func(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error) {
					if peer.Type == telegram.PeerChannel && peer.ID == 888 {
						t.Fatalf("不應對 ChannelPost=0 呼叫 FetchMessage")
					}
					return tc.msg, nil
				},
			}
			svc, _ := newTestScanService(t, fake)
			// 使用 chat:7001（普通群組無 access_hash）驗證不報缺少 access_hash
			ins, err := svc.InspectForwarded(ctx, "chat:7001", int64(tc.msg.ID), nil)
			if err != nil {
				t.Fatalf("InspectForwarded 失敗: %v", err)
			}
			if !strings.Contains(ins.Original.Note, tc.wantNote) {
				t.Errorf("Original.Note = %q，預期包含 %q", ins.Original.Note, tc.wantNote)
			}
			if tc.check != nil {
				tc.check(t, ins)
			}
		})
	}
}

func TestInspectForwardedFullFlowAndCommentsFilter(t *testing.T) {
	ctx := context.Background()
	localPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 100, AccessHash: 101, HasAccessHash: true}
	discPeer := telegram.PeerRef{Type: telegram.PeerChannel, ID: 600, AccessHash: 601, HasAccessHash: true}

	localMsg := &tg.Message{
		ID: 10,
		FwdFrom: tg.MessageFwdHeader{
			FromID:      &tg.PeerChannel{ChannelID: 500},
			ChannelPost: 20,
		},
	}
	orig19 := photoMsg(19, 8888, "原帖正文")
	orig20 := photoMsg(20, 8888, "")

	newBaseFake := func() *fakeScanTelegram {
		return &fakeScanTelegram{
			resolveChannelIDFn: func(ctx context.Context, ids []int64) ([]*tg.Channel, error) {
				return []*tg.Channel{{ID: 500, AccessHash: 5005, Title: "原頻道標題", Username: "origchan"}}, nil
			},
			fetchMessageFn: func(ctx context.Context, peer telegram.PeerRef, messageID int64) (*tg.Message, error) {
				if peer.ID == 100 && messageID == 10 {
					return localMsg, nil
				}
				if peer.ID == 500 && messageID == 20 {
					return orig20, nil
				}
				return nil, fmt.Errorf("unexpected fetch %s#%d", peer.Ref(), messageID)
			},
			probeAlbumFn: func(ctx context.Context, peer telegram.PeerRef, msgID int64, groupedID int64) ([]int64, []*tg.Message, error) {
				return []int64{19, 20}, []*tg.Message{orig19, orig20}, nil
			},
			fetchDiscussionFn: func(ctx context.Context, ch telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error) {
				return discPeer, 700, "原帖討論群", nil
			},
		}
	}

	t.Run("album-and-filtered-comments", func(t *testing.T) {
		fake := newBaseFake()
		fake.scanCommentsFn = func(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error) {
			return []telegram.MessageRow{
				{MessageID: 701, Date: 1, MediaType: "photo", FileSize: 100},
			}, nil
		}
		svc, db := newTestScanService(t, fake)
		if err := svc.upsertChat(localPeer, "轉發頻道", "fwdch", "broadcast"); err != nil {
			t.Fatal(err)
		}

		kinds := []telegram.MediaKind{telegram.MediaPhoto, telegram.MediaVideo}
		ins, err := svc.InspectForwarded(ctx, "channel:100", 10, kinds)
		if err != nil {
			t.Fatal(err)
		}
		if !ins.Original.Found || ins.Original.Title != "原頻道標題" || ins.Original.Username != "origchan" {
			t.Fatalf("Original 中繼資料錯誤：%+v", ins.Original)
		}
		if ins.Original.Text != "原帖正文" {
			t.Errorf("Original.Text = %q，預期取相冊首條文案「原帖正文」", ins.Original.Text)
		}
		if len(ins.Original.AlbumIDs) != 2 || ins.Original.AlbumIDs[0] != 19 || ins.Original.AlbumIDs[1] != 20 {
			t.Errorf("Original.AlbumIDs = %v", ins.Original.AlbumIDs)
		}
		if len(fake.lastScanFilter.MediaKinds) != 2 || fake.lastScanFilter.MediaKinds[0] != telegram.MediaPhoto {
			t.Errorf("MediaKinds 未傳入 ScanComments：%v", fake.lastScanFilter.MediaKinds)
		}
		if ins.Comments == nil || ins.Comments.WithMedia != 1 || ins.CommentsNote != "" {
			t.Errorf("Comments 統計異常：%+v note=%q", ins.Comments, ins.CommentsNote)
		}
		var savedUsername string
		_ = db.QueryRow("SELECT COALESCE(username,'') FROM chats WHERE peer_id=500").Scan(&savedUsername)
		if savedUsername != "origchan" {
			t.Errorf("原頻道 username 未落庫：%q", savedUsername)
		}
	})

	t.Run("zero-media-comments-json-empty-array", func(t *testing.T) {
		fake := newBaseFake()
		fake.scanCommentsFn = func(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error) {
			return []telegram.MessageRow{{MessageID: 702, Date: 1, Text: "純文字評論"}}, nil
		}
		svc, _ := newTestScanService(t, fake)
		if err := svc.upsertChat(localPeer, "轉發頻道", "", "broadcast"); err != nil {
			t.Fatal(err)
		}
		ins, err := svc.InspectForwarded(ctx, "channel:100", 10, []telegram.MediaKind{telegram.MediaPhoto})
		if err != nil {
			t.Fatal(err)
		}
		if ins.Comments == nil || ins.Comments.WithMedia != 0 {
			t.Fatalf("預期 0 媒體評論：%+v", ins.Comments)
		}
		if !strings.Contains(ins.CommentsNote, "無符合篩選條件的媒體") {
			t.Errorf("CommentsNote = %q", ins.CommentsNote)
		}
		raw, err := json.Marshal(ins.Comments)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"media_ids":[]`) {
			t.Errorf("media_ids 應序列化為 []，實際 JSON: %s", string(raw))
		}
	})

	t.Run("no-discussion", func(t *testing.T) {
		fake := newBaseFake()
		fake.fetchDiscussionFn = func(ctx context.Context, ch telegram.PeerRef, postID int64) (telegram.PeerRef, int64, string, error) {
			return telegram.PeerRef{}, 0, "", telegram.ErrNoDiscussion
		}
		svc, _ := newTestScanService(t, fake)
		_ = svc.upsertChat(localPeer, "轉發頻道", "", "broadcast")
		ins, err := svc.InspectForwarded(ctx, "channel:100", 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ins.CommentsNote, "未開啟評論區") {
			t.Errorf("CommentsNote = %q", ins.CommentsNote)
		}
	})

	t.Run("scan-comments-error", func(t *testing.T) {
		fake := newBaseFake()
		fake.scanCommentsFn = func(ctx context.Context, discussion telegram.PeerRef, anchorID int64, filter telegram.ScanFilter) ([]telegram.MessageRow, error) {
			return nil, errors.New("FLOOD_WAIT_10")
		}
		svc, _ := newTestScanService(t, fake)
		_ = svc.upsertChat(localPeer, "轉發頻道", "", "broadcast")
		ins, err := svc.InspectForwarded(ctx, "channel:100", 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ins.CommentsNote, "掃描失敗") {
			t.Errorf("CommentsNote 應透傳掃描失敗原因，得 %q", ins.CommentsNote)
		}
	})
}
