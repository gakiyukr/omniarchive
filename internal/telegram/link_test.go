package telegram

import "testing"

func TestParseLinkWithoutScheme(t *testing.T) {
	got, err := ParseTMeLink("t.me/mychannel/1234")
	if err != nil {
		t.Fatalf("無 https:// 前綴的 t.me 連結應可解析: %v", err)
	}
	if got.Username != "mychannel" || got.MessageID != 1234 {
		t.Errorf("解析結果不符: %+v", got)
	}
}

func TestParseTMeLinkWebPreviewPath(t *testing.T) {
	got, err := ParseTMeLink("https://t.me/s/mychannel/1234")
	if err != nil {
		t.Fatalf("t.me/s/ 預覽連結應可解析: %v", err)
	}
	if got.Username != "mychannel" || got.MessageID != 1234 {
		t.Errorf("預覽連結解析結果不符: %+v", got)
	}

	got, err = ParseTMeLink("t.me/s/mychannel/1234?comment=56")
	if err != nil {
		t.Fatalf("t.me/s/ 評論連結應可解析: %v", err)
	}
	if got.Username != "mychannel" || got.MessageID != 1234 || got.CommentID != 56 {
		t.Errorf("預覽評論連結解析結果不符: %+v", got)
	}

	if _, err := ParseTMeLink("https://t.me/s/mychannel"); err == nil {
		t.Error("缺少消息 ID 的預覽連結應無效")
	}
}
