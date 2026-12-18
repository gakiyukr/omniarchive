package server

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildTestZip 生成含指定檔案的 zip 位元組流。
func buildTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractZipLimitedZipSlip(t *testing.T) {
	zipBytes := buildTestZip(t, map[string]string{
		"../evil.txt": "pwned",
	})
	dest := t.TempDir()
	src := seekerReaderAt{
		SectionReader: io.NewSectionReader(bytes.NewReader(zipBytes), 0, int64(len(zipBytes))),
	}
	err := extractZipLimited(src, dest)
	if err == nil || !strings.Contains(err.Error(), "不安全路徑") {
		t.Fatalf("Zip Slip 條目應被拒絕，得 %v", err)
	}
}

// seekerReaderAt 模擬 multipart.File：ReaderAt + Seeker（小檔為
// SectionReader 包裝），大小僅可透過 Seek(0, End) 取得——
// 回歸測試：Go 1.24+ Stat() 型別變更曾使斷言失敗、長度取 0。
type seekerReaderAt struct {
	*io.SectionReader
}

func TestExtractZipLimitedViaSeeker(t *testing.T) {
	files := map[string]string{
		"key_datas": "local-key-content",
		"datas":     "mtp-data-content",
	}
	zipBytes := buildTestZip(t, files)

	dest := t.TempDir()
	src := seekerReaderAt{
		SectionReader: io.NewSectionReader(bytes.NewReader(zipBytes), 0, int64(len(zipBytes))),
	}
	if err := extractZipLimited(src, dest); err != nil {
		t.Fatalf("Seeker 路徑解壓應成功: %v", err)
	}
	for name, content := range files {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("解壓產物 %s 缺失: %v", name, err)
		}
		if string(got) != content {
			t.Errorf("解壓內容不符: %s", name)
		}
	}
}

func TestExtractZipLimitedTotalSize(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	chunk := bytes.Repeat([]byte("A"), 40<<20) // 40 MiB (< tdataMaxEntryBytes 64 MiB，但兩份合計 80 MiB > 64 MiB)
	for _, name := range []string{"part1.bin", "part2.bin"} {
		fh := &zip.FileHeader{Name: name, Method: zip.Deflate}
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	b := buf.Bytes()
	err := extractZipLimited(bytes.NewReader(b), dest)
	if err == nil {
		t.Fatal("超過累積總大小上限（64 MiB）時應拒絕解壓")
	}
	if !strings.Contains(err.Error(), "總大小") {
		t.Errorf("錯誤應說明超過總大小上限，得 %v", err)
	}
}
