package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDetectFormatSignatures(t *testing.T) {
	cases := []struct {
		name   string
		header []byte
		want   Format
	}{
		{"zip", []byte("PK\x03\x04\x14\x00\x00\x00"), FormatZIP},
		{"zip-empty", []byte("PK\x05\x06\x00\x00\x00\x00"), FormatZIP},
		{"zip-spanned", []byte("PK\x07\x08\x00\x00\x00\x00"), FormatZIP},
		{"7z", []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C, 0x00, 0x04}, Format7Z},
		{"rar4", []byte{'R', 'a', 'r', '!', 0x1A, 0x07, 0x00, 0x00}, FormatRAR},
		{"rar5", []byte{'R', 'a', 'r', '!', 0x1A, 0x07, 0x01, 0x00}, FormatRAR},
		{"jpg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, ""},
		{"text", []byte("hello world"), ""},
		{"short", []byte("PK"), ""},
	}
	for _, tc := range cases {
		if got := matchSignature(tc.header); got != tc.want {
			t.Errorf("%s: matchSignature = %q，預期 %q", tc.name, got, tc.want)
		}
	}
}

func TestDetectFormatFromFile(t *testing.T) {
	dir := t.TempDir()

	// 7z 實體檔
	p7z := filepath.Join(dir, "test.7z")
	if err := os.WriteFile(p7z, append([]byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}, 0x00, 0x04), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := DetectFormat(p7z)
	if err != nil {
		t.Fatal(err)
	}
	if got != Format7Z {
		t.Errorf("應識別為 7z，得 %q", got)
	}

	// 偽裝 zip 副檔名的圖片 → 實際非壓縮包
	pfake := filepath.Join(dir, "fake.zip")
	if err := os.WriteFile(pfake, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = DetectFormat(pfake)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("偽裝檔不應識別為壓縮包，得 %q", got)
	}
}

// sampleTechList 為 7zz l -slt 的實際輸出樣本（含 Windows 來源包的反斜杠路徑、
// 目錄條目、加密條目、progressive 大小與檔頭區）。
const sampleTechList = `
Path = sample.zip
Type = Zip
Physical Size = 12345

----------
Path = docs\
Folder = +
Size = 0
Packed Size = 0

Path = docs\readme.txt
Size = 120
Packed Size = 80
Encrypted = -

Path = docs\secret.txt
Size = 456
Packed Size = 400
Encrypted = +

Path = images\logo.png
Size = 2048
Packed Size = 2000
Encrypted = -
`

func TestParseTechList(t *testing.T) {
	insp, err := parseTechList(sampleTechList)
	if err != nil {
		t.Fatal(err)
	}
	if insp.FormatHint != "Zip" {
		t.Errorf("FormatHint 應為 Zip，得 %q", insp.FormatHint)
	}
	// 3 個檔案（目錄 docs\ 不計）
	if insp.FileCount != 3 {
		t.Errorf("FileCount 應為 3，得 %d", insp.FileCount)
	}
	// 120+456+2048
	if insp.TotalSize != 120+456+2048 {
		t.Errorf("TotalSize 計算錯誤，得 %d", insp.TotalSize)
	}
	if !insp.Encrypted {
		t.Error("應偵測到加密條目")
	}
	// 反斜杠路徑應正規化為 '/'
	if insp.Entries[1].Path != "docs/readme.txt" {
		t.Errorf("路徑分隔符應正規化，得 %q", insp.Entries[1].Path)
	}
}

func TestCheckEntriesZipSlip(t *testing.T) {
	ok := &Inspection{Entries: []Entry{
		{Path: "docs/readme.txt"},
		{Path: "a/b/c.png"},
	}}
	if err := CheckEntries(ok); err != nil {
		t.Errorf("安全路徑不應報錯: %v", err)
	}

	for _, bad := range []string{"../evil.txt", "..\\evil.txt", "/abs/path.txt", "a/../../escape.txt", "C:\\abs.txt", "C:/abs.txt"} {
		insp := &Inspection{Entries: []Entry{{Path: bad}}}
		if err := CheckEntries(insp); err == nil {
			t.Errorf("不安全路徑 %q 應被拒絕", bad)
		} else if !strings.Contains(err.Error(), "Zip Slip") {
			t.Errorf("錯誤訊息應標明 Zip Slip，得 %v", err)
		}
	}
}

func TestCheckLimits(t *testing.T) {
	insp := &Inspection{TotalSize: 100, FileCount: 5}

	if err := CheckLimits(insp, 200, 10); err != nil {
		t.Errorf("未超限不應報錯: %v", err)
	}
	if err := CheckLimits(insp, 50, 10); err == nil {
		t.Error("大小超限應報錯")
	}
	if err := CheckLimits(insp, 200, 3); err == nil {
		t.Error("數量超限應報錯")
	}
}

func TestClassifyFailure(t *testing.T) {
	cases := []struct {
		name   string
		exit   int
		stderr string
		want   ErrorKind
	}{
		{"wrong-password", 2, "\nERROR: Data Error in encrypted file. Wrong password? : a.txt", ErrKindWrongPassword},
		{"wrong-password-case", 2, "WRONG PASSWORD", ErrKindWrongPassword},
		{"crc-corrupt", 2, "\nERROR: CRC Failed in encrypted file", ErrKindFailed}, // 無密碼證據 → 一般錯誤
		{"other-fatal", 2, "\nERROR: Cannot open file", ErrKindFailed},             // 文本不匹配 → 一般錯誤
		{"usage", 7, "Command line error", ErrKindUsage},
		{"oom", 8, "not enough memory", ErrKindOOM},
	}
	for _, tc := range cases {
		got := classifyFailure(tc.exit, tc.stderr)
		if got.Kind != tc.want {
			t.Errorf("%s: 應分類為 %s，得 %s", tc.name, tc.want, got.Kind)
		}
		// 密碼內容永不落入錯誤訊息（以 -p 前綴偵測）
		if strings.Contains(got.Message, "-p") {
			t.Errorf("%s: 錯誤訊息不得包含命令列參數（密碼防洩露）", tc.name)
		}
	}
}

func TestSummarize(t *testing.T) {
	long := strings.Repeat("x", 1000)
	s := summarize("line1\nline2\n"+long, 100)
	if len([]rune(s)) > 101 {
		t.Errorf("摘要應截斷至 100 字，得 %d", len([]rune(s)))
	}
	if !strings.Contains(s, "line2") {
		t.Error("摘要應保留末段行")
	}
}

func TestInspectWithPasswordHeaderEncryptedRetry(t *testing.T) {
	t.Setenv("GO_WANT_7ZZ_HELPER", "1")
	helper := os.Args[0]
	ctx := context.Background()

	// 空密碼與錯誤密碼應傳入 -p / -pwrong，並回傳 ErrKindWrongPassword
	for _, pass := range []string{"", "wrong"} {
		_, err := InspectWithPassword(ctx, helper, "dummy.7z", pass)
		var ee *ExtractError
		if !errors.As(err, &ee) || ee.Kind != ErrKindWrongPassword {
			t.Fatalf("password=%q 應回傳 ErrKindWrongPassword，得 %v", pass, err)
		}
	}

	// 正確密碼應通過頭部解密並回傳解析結果
	insp, err := InspectWithPassword(ctx, helper, "dummy.7z", "secret")
	if err != nil {
		t.Fatalf("正確密碼應預檢成功: %v", err)
	}
	if insp.FormatHint != "7z" || insp.FileCount != 1 || insp.TotalSize != 12 {
		t.Errorf("預檢結果異常: %+v", insp)
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_7ZZ_SLEEP") == "1" && containsArg(os.Args[1:], "x") {
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	if os.Getenv("GO_WANT_7ZZ_SLEEP_INSPECT") == "1" && !containsArg(os.Args[1:], "x") {
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	if os.Getenv("GO_WANT_7ZZ_SLEEP") == "1" || os.Getenv("GO_WANT_7ZZ_SLEEP_INSPECT") == "1" {
		fmt.Print("Type = 7z\n----------\nPath = ok.txt\nSize = 12\nFolder = -\nEncrypted = -\n")
		os.Exit(0)
	}
	if os.Getenv("GO_WANT_7ZZ_EXIT1") == "1" {
		if containsArg(os.Args[1:], "x") {
			fmt.Fprintln(os.Stderr, "WARNING: some files could not be extracted")
			os.Exit(1)
		}
		fmt.Print("Type = 7z\n----------\nPath = ok.txt\nSize = 12\nFolder = -\nEncrypted = -\n")
		os.Exit(0)
	}
	if os.Getenv("GO_WANT_7ZZ_HELPER") == "1" {
		hasSecret := false
		hasPFlag := false
		for _, a := range os.Args[1:] {
			if strings.HasPrefix(a, "-p") {
				hasPFlag = true
				if a == "-psecret" {
					hasSecret = true
				}
			}
		}
		if !hasPFlag {
			fmt.Fprintln(os.Stderr, "ERROR: missing -p flag")
			os.Exit(7)
		}
		if !hasSecret {
			fmt.Fprintln(os.Stderr, "ERROR: dummy.7z : Can not open encrypted archive. Wrong password?")
			os.Exit(2)
		}
		fmt.Print("Type = 7z\n----------\nPath = ok.txt\nSize = 12\nFolder = -\nEncrypted = +\n")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// containsArg 檢查子進程參數是否包含指定旗標（測試輔助）。
func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestParseTechListSizeOverflow(t *testing.T) {
	raw := "Type = 7z\n----------\nPath = a.bin\nSize = 9223372036854775807\nFolder = -\n\nPath = b.bin\nSize = 10\nFolder = -\n"
	if _, err := parseTechList(raw); err == nil {
		t.Fatal("Size 加總溢位時應回傳錯誤")
	}
}

// TestExtractCancelReturnsContextError 驗證 7zz 被 context 取消時回傳
// ErrKindCancelled 且 errors.Is(context.DeadlineExceeded) 成立，供 Worker
// 判定為乾淨停止而非一般解壓失敗。
func TestExtractCancelReturnsContextError(t *testing.T) {
	t.Setenv("GO_WANT_7ZZ_SLEEP", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ex := &Extractor{SevenZipPath: os.Args[0]}
	_, err := ex.Extract(ctx, "dummy.7z", filepath.Join(t.TempDir(), "out"), "")
	var ee *ExtractError
	if !errors.As(err, &ee) || ee.Kind != ErrKindCancelled {
		t.Fatalf("取消應分類為 cancelled，得 %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("取消錯誤應保留 context.DeadlineExceeded 錯誤鏈，得 %v", err)
	}
}

// TestInspectCancelReturnsContextError 驗證預檢 7zz l 被取消同樣回傳 context 錯誤。
func TestInspectCancelReturnsContextError(t *testing.T) {
	t.Setenv("GO_WANT_7ZZ_SLEEP_INSPECT", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := InspectWithPassword(ctx, os.Args[0], "dummy.7z", "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("預檢取消應回傳 context.DeadlineExceeded，得 %v", err)
	}
}

// TestExtractExit1TreatedAsFailure 驗證 7zz 退出碼 1（warning）不再被當成功。
func TestExtractExit1TreatedAsFailure(t *testing.T) {
	t.Setenv("GO_WANT_7ZZ_EXIT1", "1")
	ex := &Extractor{SevenZipPath: os.Args[0]}
	_, err := ex.Extract(context.Background(), "dummy.7z", filepath.Join(t.TempDir(), "out"), "")
	var ee *ExtractError
	if !errors.As(err, &ee) || ee.Kind != ErrKindFailed || ee.Exit != 1 {
		t.Fatalf("退出碼 1 應視為一般失敗（exit=1），得 %v", err)
	}
}

// 預檢必須在解壓前拒絕 symlink 條目（Attributes Unix mode 或 Symbolic Link 欄位）。
func TestParseTechListSymlinkAndCheckEntries(t *testing.T) {
	raw := "Type = Zip\n----------\n" +
		"Path = link\nSize = 0\nAttributes = A_ lrwxrwxrwx\n\n" +
		"Path = target.txt\nSize = 5\nAttributes = A_ -rw-r--r--\n\n" +
		"Path = other\nSize = 0\nSymbolic Link = /etc/passwd\n"
	insp, err := parseTechList(raw)
	if err != nil {
		t.Fatalf("解析失敗: %v", err)
	}
	if len(insp.Entries) != 3 {
		t.Fatalf("應解析 3 條目，得 %d", len(insp.Entries))
	}
	if !insp.Entries[0].Symlink || insp.Entries[1].Symlink || !insp.Entries[2].Symlink {
		t.Fatalf("symlink 標記不符：%+v", insp.Entries)
	}
	if err := CheckEntries(insp); err == nil || !strings.Contains(err.Error(), "符號連結") {
		t.Fatalf("含 symlink 應被 CheckEntries 拒絕，得 %v", err)
	}

	// 一般普通檔案不受影響
	okInsp, err := parseTechList("Type = Zip\n----------\nPath = ok.txt\nSize = 5\nAttributes = A_ -rw-r--r--\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckEntries(okInsp); err != nil {
		t.Fatalf("普通檔案不應被拒絕: %v", err)
	}
}
