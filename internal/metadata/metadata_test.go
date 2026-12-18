package metadata

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestExtractHashtags(t *testing.T) {
	text := "分享 #Go語言 與 #Telegram_Bot 還有重複的 #Go語言 以及 #2026"
	got := ExtractHashtags(text)
	want := []string{"Go語言", "Telegram_Bot", "2026"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractHashtags = %v, want %v", got, want)
	}
}

func TestBuildLink(t *testing.T) {
	if got := BuildLink("channel", 12345, "@example_ch", 99); got != "https://t.me/example_ch/99" {
		t.Fatalf("公開頻道連結不符: %q", got)
	}
	if got := BuildLink("channel", 12345, "", 99); got != "https://t.me/c/12345/99" {
		t.Fatalf("私有頻道連結不符: %q", got)
	}
	if got := BuildLink("user", 12345, "", 99); got != "" {
		t.Fatalf("無 username 的私聊應回空字串，得 %q", got)
	}
}

func TestWriteSidecar(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "sample.mp4")
	sidecarPath, err := WriteSidecar(mediaPath, FileMetadata{
		Message: MessageInfo{
			ID:   88,
			Text: "測試影片 #歸檔 #測試",
			Link: "https://t.me/example_channel/88",
		},
		File: FileInfo{
			Name: "sample.mp4",
			Size: 1024,
		},
	})
	if err != nil {
		t.Fatalf("WriteSidecar 失敗: %v", err)
	}
	if sidecarPath != mediaPath+SidecarSuffix {
		t.Fatalf("sidecar 路徑不符: %q", sidecarPath)
	}
	raw, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("讀取 sidecar 失敗: %v", err)
	}
	var parsed FileMetadata
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("解析 sidecar JSON 失敗: %v", err)
	}
	if parsed.Version != SchemaVersion || parsed.ArchivedAt == "" {
		t.Fatalf("元資料預設欄位未補齊: %+v", parsed)
	}
	if !reflect.DeepEqual(parsed.Tags, []string{"歸檔", "測試"}) {
		t.Fatalf("自動提取標籤不符: %v", parsed.Tags)
	}
}
