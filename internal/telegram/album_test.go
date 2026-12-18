package telegram

import (
	"reflect"
	"testing"

	"github.com/gotd/td/tg"
)

// makeGrouped 構造一條帶相冊組標記與媒體的消息。
func makeGrouped(id int64, groupedID int64, withMedia bool) tg.MessageClass {
	m := &tg.Message{ID: int(id), PeerID: &tg.PeerChannel{ChannelID: 100}}
	if groupedID != 0 {
		m.GroupedID = groupedID
	}
	if withMedia {
		m.Media = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 7000 + id}}
	}
	return m
}

func TestAlbumIDsFromFiltersSameGroup(t *testing.T) {
	const group = 14327063194347597
	list := []tg.MessageClass{
		makeGrouped(100, 0, true),        // 無組標記 → 排除
		makeGrouped(101, group, true),    // 同組
		makeGrouped(102, group+1, true),  // 不同組 → 排除
		makeGrouped(103, group, false),   // 同組但無媒體 → 排除（已清理成員）
		makeGrouped(104, group, true),    // 同組
		&tg.MessageEmpty{ID: 105},        // 殘樁 → 排除
		makeGrouped(106, group, true),    // 同組
	}
	got := albumIDsFrom(list, 101, group)
	if !reflect.DeepEqual(got, []int64{101, 104, 106}) {
		t.Errorf("應過濾出同組帶媒體的消息 [101 104 106]，得 %v", got)
	}
}

func TestAlbumIDsFromAlwaysIncludesSelf(t *testing.T) {
	// 響應中沒有目標自身（伺服器省略）時，仍應補回
	got := albumIDsFrom([]tg.MessageClass{makeGrouped(200, 55, true)}, 199, 55)
	if !reflect.DeepEqual(got, []int64{199, 200}) {
		t.Errorf("目標自身應被補回並升冪，得 %v", got)
	}
}

func TestAlbumIDsFromSortsAscending(t *testing.T) {
	const group = 9
	// 響應順序故意打亂
	list := []tg.MessageClass{
		makeGrouped(303, group, true),
		makeGrouped(301, group, true),
		makeGrouped(302, group, true),
	}
	got := albumIDsFrom(list, 302, group)
	if !reflect.DeepEqual(got, []int64{301, 302, 303}) {
		t.Errorf("輸出應升冪，得 %v", got)
	}
}

func TestAlbumMembersFromReturnsSortedMessagesAndDedups(t *testing.T) {
	const group = 778899
	list := []tg.MessageClass{
		makeGrouped(405, group, true),
		makeGrouped(402, group+1, true), // 不同組
		makeGrouped(403, group, false),  // 無媒體
		&tg.MessageEmpty{ID: 404},       // 空消息
		makeGrouped(401, group, true),
		makeGrouped(405, group, true), // 重覆 ID 應去重
	}
	// 目標自身 (400) 不在響應中
	ids, msgs := albumMembersFrom(list, 400, group)
	wantIDs := []int64{400, 401, 405}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Fatalf("ids = %v，預期 %v", ids, wantIDs)
	}
	if len(msgs) != 2 {
		t.Fatalf("msgs 數量 = %d，預期 2（400 缺失、405 去重）", len(msgs))
	}
	if msgs[0].ID != 401 || msgs[1].ID != 405 {
		t.Errorf("msgs IDs = [%d, %d]，預期 [401, 405]", msgs[0].ID, msgs[1].ID)
	}
}
