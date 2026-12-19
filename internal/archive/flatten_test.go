package archive

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestFlattenDirRemovesNestingAndJunkAndResolvesCollisions(t *testing.T) {
	root := t.TempDir()

	// 構造多層嵌套、重名檔與 macOS 垃圾檔
	files := map[string]string{
		"AlbumA/sub1/001.jpg":         "a1",
		"AlbumA/sub1/002.jpg":         "a2",
		"AlbumA/sub2/001.jpg":         "b1", // 與 sub1/001.jpg 重名
		"__MACOSX/AlbumA/._001.jpg":   "junk",
		"AlbumA/.DS_Store":            "junk2",
		"AlbumA/sub1/Thumbs.db":       "junk3",
	}
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	kept, err := FlattenDir(root)
	if err != nil {
		t.Fatalf("FlattenDir 失敗: %v", err)
	}
	if kept != 3 {
		t.Fatalf("應保留 3 個實際檔案，得 %d", kept)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			t.Fatalf("扁平化後不應殘留子目錄: %q", e.Name())
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{"001.jpg", "002.jpg", "sub2_001.jpg"}
	if len(names) != len(want) {
		t.Fatalf("檔案清單不符：得 %v，預期 %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("第 %d 個檔名不符：得 %q，預期 %q（全部：%v）", i, names[i], want[i], names)
		}
	}
	// 驗證沒有互相覆蓋
	b1, err := os.ReadFile(filepath.Join(root, "sub2_001.jpg"))
	if err != nil || string(b1) != "b1" {
		t.Fatalf("重名重命名檔內容應為 b1，得 %q err=%v", string(b1), err)
	}
}

func TestIsSecondaryVolume(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"pack.part1.rar", false},
		{"pack.part01.rar", false},
		{"pack.part2.rar", true},
		{"pack.part02.rar", true},
		{"pack.part10.rar", true},
		{"pack.7z.001", false},
		{"pack.7z.002", true},
		{"pack.zip.001", false},
		{"pack.zip.003", true},
		{"pack.r00", true},
		{"pack.z01", true},
		{"pack.rar", false},
		{"pack.zip", false},
	}
	for _, tc := range cases {
		if got := IsSecondaryVolume(tc.name); got != tc.want {
			t.Errorf("IsSecondaryVolume(%q) = %v，預期 %v", tc.name, got, tc.want)
		}
	}
}
