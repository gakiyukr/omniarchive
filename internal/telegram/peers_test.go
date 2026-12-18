package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestEncodeDecodePeerRef(t *testing.T) {
	cases := []struct {
		typ  PeerType
		id   int64
		want string
	}{
		{PeerChannel, 1234567890, "channel:1234567890"},
		{PeerChat, 987654321, "chat:987654321"},
		{PeerUser, 54321, "user:54321"},
		{PeerChannel, -100, "channel:-100"}, // 負值理論上不出現，但編碼不應損毀
	}
	for _, tc := range cases {
		got := EncodePeerRef(tc.typ, tc.id)
		if got != tc.want {
			t.Errorf("EncodePeerRef(%s,%d) = %q，預期 %q", tc.typ, tc.id, got, tc.want)
		}
		typ, id, err := DecodePeerRef(got)
		if err != nil {
			t.Fatalf("DecodePeerRef(%q) 失敗: %v", got, err)
		}
		if typ != tc.typ || id != tc.id {
			t.Errorf("往返不一致：(%s,%d) → %q → (%s,%d)", tc.typ, tc.id, got, typ, id)
		}
	}
}

func TestDecodePeerRefInvalid(t *testing.T) {
	for _, ref := range []string{"", "channel:", "channel", ":123", "group:123", "channel:abc", "channel:0"} {
		if _, _, err := DecodePeerRef(ref); err == nil {
			t.Errorf("無效 peer_ref %q 應回傳錯誤", ref)
		}
	}
}

func TestBuildInputPeerChat(t *testing.T) {
	// 普通群組：無 access_hash 也能構建
	peer, err := BuildInputPeer(PeerChat, 987654, 0, false)
	if err != nil {
		t.Fatalf("chat 型構建失敗: %v", err)
	}
	c, ok := peer.(*tg.InputPeerChat)
	if !ok {
		t.Fatalf("應為 *tg.InputPeerChat，得 %T", peer)
	}
	if c.ChatID != 987654 {
		t.Errorf("ChatID 應為 987654，得 %d", c.ChatID)
	}
}

func TestBuildInputPeerChannel(t *testing.T) {
	peer, err := BuildInputPeer(PeerChannel, 123456, 42, true)
	if err != nil {
		t.Fatalf("channel 型構建失敗: %v", err)
	}
	c, ok := peer.(*tg.InputPeerChannel)
	if !ok {
		t.Fatalf("應為 *tg.InputPeerChannel，得 %T", peer)
	}
	if c.ChannelID != 123456 || c.AccessHash != 42 {
		t.Errorf("欄位不符：ID=%d hash=%d", c.ChannelID, c.AccessHash)
	}

	// 缺 access_hash 必須拒絕
	_, err = BuildInputPeer(PeerChannel, 123456, 0, false)
	if err == nil {
		t.Fatal("channel 缺 access_hash 應回傳錯誤")
	}
}

func TestBuildInputPeerUser(t *testing.T) {
	peer, err := BuildInputPeer(PeerUser, 54321, 7, true)
	if err != nil {
		t.Fatalf("user 型構建失敗: %v", err)
	}
	u, ok := peer.(*tg.InputPeerUser)
	if !ok {
		t.Fatalf("應為 *tg.InputPeerUser，得 %T", peer)
	}
	if u.UserID != 54321 || u.AccessHash != 7 {
		t.Errorf("欄位不符：ID=%d hash=%d", u.UserID, u.AccessHash)
	}

	// 缺 access_hash 必須拒絕
	_, err = BuildInputPeer(PeerUser, 54321, 0, false)
	if err == nil {
		t.Fatal("user 缺 access_hash 應回傳錯誤")
	}
}

func TestBuildInputPeerZeroID(t *testing.T) {
	if _, err := BuildInputPeer(PeerChannel, 0, 1, true); err == nil {
		t.Fatal("peer id 為 0 應回傳錯誤")
	}
}

func TestPeerRefMethods(t *testing.T) {
	p := PeerRef{Type: PeerChannel, ID: 100, AccessHash: 9, HasAccessHash: true}
	if p.Ref() != "channel:100" {
		t.Errorf("Ref() = %q", p.Ref())
	}
	ip, err := p.InputPeer()
	if err != nil {
		t.Fatalf("InputPeer() 失敗: %v", err)
	}
	if _, ok := ip.(*tg.InputPeerChannel); !ok {
		t.Fatalf("InputPeer() 型別錯誤：%T", ip)
	}

	// 缺 hash 時 InputPeer() 回傳錯誤
	p2 := PeerRef{Type: PeerChannel, ID: 100}
	if _, err := p2.InputPeer(); err == nil {
		t.Fatal("缺 hash 的 InputPeer() 應回傳錯誤")
	}
}

// TestPeerRefEncodeNegativeID 驗證編碼層不做語意限制：
// 解碼層拒絕 0，但允許其他 int64 值往返。
func TestPeerRefEncodeNegativeID(t *testing.T) {
	typ, id, err := DecodePeerRef("channel:-100")
	if err != nil {
		t.Fatalf("負數 id 解碼失敗: %v", err)
	}
	if typ != PeerChannel || id != -100 {
		t.Errorf("解碼結果不符：%s %d", typ, id)
	}
}
