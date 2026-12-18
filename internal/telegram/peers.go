// Package telegram 封裝 gotd/td（MTProto）的所有交互。
//
// 依架構文件 §4 包依賴規則：本包為整個系統唯一允許 import gotd 的包，
// 任務系統與未來 Web 層不得直接接觸 MTProto 細節。
package telegram

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
)

// PeerType 為聊天在本系統中的類型標識，與 MTProto 三種 Peer 一一對應
// （架構文件 v1.1 §5.1 的 peer_type 欄位）。
type PeerType string

const (
	// PeerUser 對應 tg.PeerUser（私人聊天）。
	PeerUser PeerType = "user"
	// PeerChat 對應 tg.PeerChat（普通群組；協議上無 access_hash）。
	PeerChat PeerType = "chat"
	// PeerChannel 對應 tg.PeerChannel（頻道與超級群組；需 access_hash）。
	PeerChannel PeerType = "channel"
)

// Valid 檢查 PeerType 是否為已知值。
func (t PeerType) Valid() bool {
	switch t {
	case PeerUser, PeerChat, PeerChannel:
		return true
	default:
		return false
	}
}

// PeerRef 為聊天身份的完整表示（資料庫 chats 表的記憶體映射）。
type PeerRef struct {
	Type PeerType
	ID   int64
	// AccessHash / HasAccessHash：channel 與 user 型必需；chat 型永不需要。
	AccessHash    int64
	HasAccessHash bool
}

// Ref 回傳 "<peer_type>:<peer_id>" 編碼（CLI 輸出、API 與檔案系統路徑共用）。
func (p PeerRef) Ref() string {
	return EncodePeerRef(p.Type, p.ID)
}

// InputPeer 依 Peer 類型構建 MTProto InputPeer；詳見 BuildInputPeer。
func (p PeerRef) InputPeer() (tg.InputPeerClass, error) {
	return BuildInputPeer(p.Type, p.ID, p.AccessHash, p.HasAccessHash)
}

// EncodePeerRef 編碼 PeerRef 為 "<peer_type>:<peer_id>" 字串。
func EncodePeerRef(t PeerType, id int64) string {
	return string(t) + ":" + strconv.FormatInt(id, 10)
}

// DecodePeerRef 解析 PeerRef 字串；格式或類型錯誤回傳明確錯誤。
func DecodePeerRef(ref string) (PeerType, int64, error) {
	typ, idStr, found := strings.Cut(ref, ":")
	if !found {
		return "", 0, fmt.Errorf("無效 peer_ref %q（預期格式 <type>:<id>，如 channel:1234567890）", ref)
	}
	t := PeerType(typ)
	if !t.Valid() {
		return "", 0, fmt.Errorf("無效 peer_ref %q：未知 peer 類型 %q（支援 user/chat/channel）", ref, typ)
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id == 0 {
		return "", 0, fmt.Errorf("無效 peer_ref %q：peer id 非法", ref)
	}
	return t, id, nil
}

// BuildInputPeer 依 Peer 類型構建 MTProto InputPeer（架構文件 v1.1 §5.1 構建規則表）。
//
//   - chat（普通群組）    → tg.InputPeerChat{ChatID}，協議上無 access_hash
//   - channel（頻道/超群） → tg.InputPeerChannel{ChannelID, AccessHash}，hash 必需
//   - user（私人聊天）    → tg.InputPeerUser{UserID, AccessHash}，hash 必需
//
// hasAccessHash 為 false 且類型需要 hash 時拒絕構建，提示重新同步聊天列表；
// 絕不以 0 hash 嘗試請求（伺服端會回 ACCESS_HASH_INVALID 之類難以解讀的錯誤）。
func BuildInputPeer(t PeerType, id int64, accessHash int64, hasAccessHash bool) (tg.InputPeerClass, error) {
	if id == 0 {
		return nil, fmt.Errorf("peer id 不可為 0")
	}
	switch t {
	case PeerChat:
		return &tg.InputPeerChat{ChatID: id}, nil
	case PeerChannel:
		if !hasAccessHash {
			return nil, missingAccessHashErr(t, id)
		}
		return &tg.InputPeerChannel{ChannelID: id, AccessHash: accessHash}, nil
	case PeerUser:
		if !hasAccessHash {
			return nil, missingAccessHashErr(t, id)
		}
		return &tg.InputPeerUser{UserID: id, AccessHash: accessHash}, nil
	default:
		return nil, fmt.Errorf("未知 peer 類型 %q", t)
	}
}

func missingAccessHashErr(t PeerType, id int64) error {
	return fmt.Errorf("peer %s 缺少 access_hash，無法構建 InputPeer；請先執行 chats sync 重新同步聊天列表",
		EncodePeerRef(t, id))
}
