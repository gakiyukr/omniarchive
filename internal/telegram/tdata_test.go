package telegram

import (
	"testing"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/session/tdesktop"
)

func TestConvertAccountFallbackUpdatesDC(t *testing.T) {
	var key crypto.Key
	key[0] = 0x42

	acc := tdesktop.Account{
		Authorization: tdesktop.MTPAuthorization{
			UserID: 123456,
			MainDC: 2, // MainDC=2 無有效 key，回退取 DC 5 的 key
			Keys: map[int]crypto.Key{
				5: key,
			},
		},
	}

	data, err := convertAccount(acc)
	if err != nil {
		t.Fatalf("convertAccount 失敗: %v", err)
	}
	if data.DC != 5 {
		t.Errorf("回退取得其他 DC 的 key 時，DC 應同步更新為 5，得 %d", data.DC)
	}
	if data.UserID != 123456 {
		t.Errorf("UserID 應為 123456，得 %d", data.UserID)
	}
}
