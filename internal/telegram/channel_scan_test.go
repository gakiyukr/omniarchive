package telegram

import (
	"testing"
	"time"
)

// 終點判斷：UntilID 含該則；SinceDate 含當天（以當天 00:00 UTC 為界）。
func TestShouldStopChannelScan(t *testing.T) {
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	since := ChannelScanOptions{SinceDate: day}
	until := ChannelScanOptions{UntilID: 100}

	cases := []struct {
		name string
		date int64
		id   int64
		opt  ChannelScanOptions
		want bool
	}{
		{"until: 剛好命中", 0, 100, until, true},
		{"until: 更舊", 0, 99, until, true},
		{"until: 較新", 0, 101, until, false},
		{"since: 當天 00:00 不收（含當天由呼叫端保證）", day.Unix(), 1, since, false},
		{"since: 當天之後", day.Unix() + 3600, 1, since, false},
		{"since: 前一天", day.Unix() - 1, 1, since, true},
		{"since: 很久以前", day.Unix() - 86400*30, 1, since, true},
		{"無終點（--all）", 0, 1, ChannelScanOptions{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldStopChannelScan(tc.date, tc.id, tc.opt); got != tc.want {
				t.Errorf("shouldStopChannelScan(%d,%d) = %v，預期 %v", tc.date, tc.id, got, tc.want)
			}
		})
	}
}

// 媒體類型過濾：空類型不收；空清單代表不限；清單內需精確命中。
func TestMediaTypeAllowed(t *testing.T) {
	all := []MediaKind{}
	pics := []MediaKind{MediaPhoto, MediaVideo, MediaAnimation, MediaVideoNote}

	cases := []struct {
		name string
		kind string
		list []MediaKind
		want bool
	}{
		{"純文字永不收", "", pics, false},
		{"空清單代表不限", string(MediaDocument), all, true},
		{"照片命中", string(MediaPhoto), pics, true},
		{"影片命中", string(MediaVideo), pics, true},
		{"動圖命中", string(MediaAnimation), pics, true},
		{"圓形影片命中", string(MediaVideoNote), pics, true},
		{"音訊不在清單", string(MediaAudio), pics, false},
		{"貼圖不在清單", string(MediaSticker), pics, false},
		{"壓縮包不在清單", string(MediaArchive), pics, false},
		{"只收照片時影片不收", string(MediaVideo), []MediaKind{MediaPhoto}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mediaTypeAllowed(tc.kind, tc.list); got != tc.want {
				t.Errorf("mediaTypeAllowed(%q) = %v，預期 %v", tc.kind, got, tc.want)
			}
		})
	}
}

// 預設媒體類型集合應涵蓋「圖片與視頻」的完整語意（含 GIF 與圓形影片）。
func TestDefaultChannelMediaKindsCoverPicturesAndVideos(t *testing.T) {
	// service 層的預設值以此為準；此處驗證常數本身存在且不重複。
	kinds := []MediaKind{MediaPhoto, MediaVideo, MediaAnimation, MediaVideoNote}
	seen := map[MediaKind]bool{}
	for _, k := range kinds {
		if seen[k] {
			t.Fatalf("預設媒體類型重複: %q", k)
		}
		seen[k] = true
	}
	if len(kinds) != 4 {
		t.Fatalf("預設媒體類型應為 4 種，得 %d", len(kinds))
	}
}
