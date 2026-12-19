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
		{"pack.part1.7z", false},
		{"pack.part2.7z", true},
		{"pack.part1.zip", false},
		{"pack.part2.zip", true},
		{"pack.7z.001", false},
		{"pack.7z.002", true},
		{"pack.7z.01", false},
		{"pack.7z.02", true},
		{"pack.zip.001", false},
		{"pack.zip.003", true},
		{"pack.tar.gz.001", false},
		{"pack.tar.gz.002", true},
		{"pack.r00", true},
		{"pack.s00", true},
		{"pack.t05", true},
		{"pack.z01", true},
		{"pack.zx01", true},
		{"pack.001", false},
		{"pack.002", true},
		{"pack.rar", false},
		{"pack.zip", false},
		{"pack.zipx", false},
	}
	for _, tc := range cases {
		if got := IsSecondaryVolume(tc.name); got != tc.want {
			t.Errorf("IsSecondaryVolume(%q) = %v，預期 %v", tc.name, got, tc.want)
		}
	}
}

func TestTrimArchiveStemAndVolumeGroupKey(t *testing.T) {
	stemCases := []struct {
		in   string
		want string
	}{
		{"DJAWA Photo - Cool Mint.part1.rar", "DJAWA Photo - Cool Mint"},
		{"DJAWA Photo - Cool Mint.part02.rar", "DJAWA Photo - Cool Mint"},
		{"Album.7z.001", "Album"},
		{"Album.zip.002", "Album"},
		{"Album.tar.gz.001", "Album"},
		{"Album.part2.7z", "Album"},
		{"Album.001", "Album"},
		{"Album.002", "Album"},
		{"Album.r00", "Album"},
		{"Album.s01", "Album"},
		{"Album.z01", "Album"},
		{"Album.zx01", "Album"},
		{"Album.tar.gz", "Album"},
		{"Album.Vol2.Ver.rar", "Album.Vol2.Ver"},
	}
	for _, tc := range stemCases {
		if got := TrimArchiveStem(tc.in); got != tc.want {
			t.Errorf("TrimArchiveStem(%q) = %q，預期 %q", tc.in, got, tc.want)
		}
	}

	g1, p1, s1 := VolumeGroupKeyForFile("Pack.part1.rar")
	g2, p2, s2 := VolumeGroupKeyForFile("pack.part2.rar")
	if g1 == "" || g1 != g2 || !p1 || s1 || p2 || !s2 {
		t.Fatalf("partN.rar 分卷組判定不符：(%q,%v,%v) vs (%q,%v,%v)", g1, p1, s1, g2, p2, s2)
	}

	lg1, lp1, ls1 := VolumeGroupKeyForFile("Legacy.rar")
	lg2, lp2, ls2 := VolumeGroupKeyForFile("Legacy.r00")
	if lg1 == "" || lg1 != lg2 || !lp1 || ls1 || lp2 || !ls2 {
		t.Fatalf("legacy rar 分卷組判定不符：(%q,%v,%v) vs (%q,%v,%v)", lg1, lp1, ls1, lg2, lp2, ls2)
	}

	zg1, zp1, zs1 := VolumeGroupKeyForFile("Spanned.zip")
	zg2, zp2, zs2 := VolumeGroupKeyForFile("Spanned.z01")
	if zg1 == "" || zg1 != zg2 || !zp1 || zs1 || zp2 || !zs2 {
		t.Fatalf("legacy zip 分卷組判定不符：(%q,%v,%v) vs (%q,%v,%v)", zg1, zp1, zs1, zg2, zp2, zs2)
	}
}

func TestDetectFormatSpannedZipAndDiskHelpers(t *testing.T) {
	dir := t.TempDir()
	// 構造標準多卷 ZIP：.z01 存在，.zip 檔頭非 PK\x03\x04 但檔尾含 EOCD (PK\x05\x06)
	z01Path := filepath.Join(dir, "album.z01")
	zipPath := filepath.Join(dir, "album.zip")
	if err := os.WriteFile(z01Path, []byte{'P', 'K', 0x07, 0x08, 0x00, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := append([]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11, 0x22}, make([]byte, 32)...)
	payload = append(payload, 'P', 'K', 0x05, 0x06, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	if err := os.WriteFile(zipPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	fmtKind, err := DetectFormat(zipPath)
	if err != nil {
		t.Fatalf("DetectFormat 失敗: %v", err)
	}
	if fmtKind != FormatZIP {
		t.Fatalf("標準多卷 .zip 應識別為 zip，得 %q", fmtKind)
	}
	if !HasPrimaryVolumeOnDisk(z01Path) {
		t.Fatalf("應偵測到同目錄入口首卷 album.zip")
	}
	siblings := SiblingVolumePaths(zipPath)
	if len(siblings) != 1 || filepath.Base(siblings[0]) != "album.z01" {
		t.Fatalf("SiblingVolumePaths 應回傳 album.z01，得 %v", siblings)
	}
}
