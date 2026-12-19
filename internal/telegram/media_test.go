package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

// makeDocument 構造測試用 Document。
func makeDocument(id int64, size int64, mime string, attrs ...tg.DocumentAttributeClass) *tg.Document {
	return &tg.Document{
		ID:            id,
		AccessHash:    100,
		FileReference: []byte("ref"),
		MimeType:      mime,
		Size:          size,
		DCID:          2,
		Attributes:    attrs,
	}
}

func TestExtractMediaPhoto(t *testing.T) {
	photo := &tg.Photo{
		ID:            777,
		AccessHash:    1,
		FileReference: []byte("ref"),
		Sizes: []tg.PhotoSizeClass{
			&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1}},
			&tg.PhotoSize{Type: "x", W: 320, H: 240, Size: 20480},
			&tg.PhotoSize{Type: "y", W: 1280, H: 960, Size: 204800},
			&tg.PhotoSizeProgressive{Type: "z", W: 2560, H: 1920, Sizes: []int{50000, 100000, 300000}},
		},
	}
	msg := &tg.Message{ID: 1, Media: &tg.MessageMediaPhoto{Photo: photo}}

	info, ok := ExtractMedia(msg)
	if !ok {
		t.Fatal("應識別出照片")
	}
	if info.Key != "photo:777" {
		t.Errorf("media_key 應為 photo:777，得 %s", info.Key)
	}
	if info.Kind != MediaPhoto {
		t.Errorf("類型應為 photo，得 %s", info.Kind)
	}
	if info.Size != 300000 {
		t.Errorf("應取 progressive 最大前綴 300000，得 %d", info.Size)
	}
	loc, ok := info.Location.(*tg.InputPhotoFileLocation)
	if !ok {
		t.Fatalf("位置型別錯誤：%T", info.Location)
	}
	if loc.ThumbSize != "z" || loc.ID != 777 {
		t.Errorf("位置欄位錯誤：thumb=%s id=%d", loc.ThumbSize, loc.ID)
	}
}

func TestExtractMediaDocumentKinds(t *testing.T) {
	cases := []struct {
		name string
		doc  *tg.Document
		want MediaKind
	}{
		{"plain", makeDocument(1, 100, "application/pdf"), MediaDocument},
		{"video", makeDocument(2, 200, "video/mp4", &tg.DocumentAttributeVideo{}), MediaVideo},
		{"round", makeDocument(3, 300, "video/mp4", &tg.DocumentAttributeVideo{RoundMessage: true}), MediaVideoNote},
		{"animation", makeDocument(4, 400, "video/mp4",
			&tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeFilename{FileName: "gif.mp4"}), MediaAnimation},
		{"voice", makeDocument(5, 500, "audio/ogg", &tg.DocumentAttributeAudio{Voice: true}), MediaAudio},
		{"sticker", makeDocument(6, 600, "image/webp", &tg.DocumentAttributeSticker{}), MediaSticker},
		{"zip", makeDocument(7, 700, "application/zip", &tg.DocumentAttributeFilename{FileName: "a.zip"}), MediaArchive},
		{"7z-ext", makeDocument(8, 800, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "b.7z"}), MediaArchive},
		{"rar-mime", makeDocument(9, 900, "application/vnd.rar", &tg.DocumentAttributeFilename{FileName: "c"}), MediaArchive},
		{"7z-001", makeDocument(10, 1000, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "pack.7z.001"}), MediaArchive},
		{"zip-002", makeDocument(11, 1100, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "pack.zip.002"}), MediaArchive},
		{"rar-part2", makeDocument(12, 1200, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "pack.part2.rar"}), MediaArchive},
		{"legacy-r00", makeDocument(13, 1300, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "pack.r00"}), MediaArchive},
		{"legacy-z01", makeDocument(14, 1400, "application/octet-stream", &tg.DocumentAttributeFilename{FileName: "pack.z01"}), MediaArchive},
	}
	for _, tc := range cases {
		msg := &tg.Message{ID: 10, Media: &tg.MessageMediaDocument{Document: tc.doc}}
		info, ok := ExtractMedia(msg)
		if !ok {
			t.Fatalf("%s: 應識別出媒體", tc.name)
		}
		if info.Kind != tc.want {
			t.Errorf("%s: 應為 %s，得 %s", tc.name, tc.want, info.Kind)
		}
		if info.Key != "doc:"+string(rune('0'+int(info.Size%10))) && info.Key == "" {
			t.Errorf("%s: media_key 不可為空", tc.name)
		}
	}
}

func TestExtractMediaArchiveNotFlaggedForVideos(t *testing.T) {
	// mp4 動圖即便檔名含 .zip 也不應誤判（僅 document 類做候選標記）
	doc := makeDocument(20, 50, "video/mp4",
		&tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeFilename{FileName: "weird.zip"})
	msg := &tg.Message{ID: 11, Media: &tg.MessageMediaDocument{Document: doc}}
	info, _ := ExtractMedia(msg)
	if info.Kind != MediaAnimation {
		t.Errorf("動圖應保持 animation，得 %s", info.Kind)
	}
}

func TestExtractMediaNoMedia(t *testing.T) {
	if _, ok := ExtractMedia(&tg.Message{ID: 1}); ok {
		t.Error("無媒體消息不應識別成功")
	}
	if _, ok := ExtractMedia(&tg.Message{ID: 1, Media: &tg.MessageMediaEmpty{}}); ok {
		t.Error("空媒體不應識別成功")
	}
	if _, ok := ExtractMedia(nil); ok {
		t.Error("nil 消息不應識別成功")
	}
}

func TestDocumentFallbackName(t *testing.T) {
	doc := makeDocument(31, 10, "video/mp4", &tg.DocumentAttributeVideo{})
	msg := &tg.Message{ID: 12, Media: &tg.MessageMediaDocument{Document: doc}}
	info, _ := ExtractMedia(msg)
	if info.FileName == "" {
		t.Error("缺檔名屬性時應給後備檔名")
	}
}

func TestMediaKindFromString(t *testing.T) {
	kinds, err := MediaKindFromString("photo,video")
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) != 2 {
		t.Fatalf("應解析 2 個類型，得 %d", len(kinds))
	}
	if _, err := MediaKindFromString("photo,bogus"); err == nil {
		t.Error("未知類型應報錯")
	}
}

func TestSortInt64Asc(t *testing.T) {
	v := []int64{5, 3, 1}
	SortInt64Asc(v)
	if v[0] != 1 || v[2] != 5 {
		t.Errorf("排序失敗：%v", v)
	}
}
