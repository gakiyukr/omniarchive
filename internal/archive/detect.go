// Package archive 實作壓縮包處理：格式識別（Magic Bytes）、7zz 預檢與解壓、
// 密碼庫。本包為唯一允許 exec 7zz 的模組（架構 §4 包依賴規則）。
package archive

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Format 為壓縮包格式（魔術字元驗證後的實際格式）。
type Format string

const (
	FormatZIP Format = "zip"
	Format7Z  Format = "7z"
	FormatRAR Format = "rar"
)

// String 回傳字串形式。
func (f Format) String() string { return string(f) }

// magicSignature 為單一格式簽名定義。
type magicSignature struct {
	format Format
	bytes  []byte
	// name 為日誌/錯誤顯示用的簽名描述。
	name string
}

// signatures 為格式簽名表（架構 §7.6；覆蓋 ZIP 三種頭、7-Zip、RAR4/RAR5）。
var signatures = []magicSignature{
	{FormatZIP, []byte{'P', 'K', 0x03, 0x04}, "PK\x03\x04（ZIP 一般檔頭）"},
	{FormatZIP, []byte{'P', 'K', 0x05, 0x06}, "PK\x05\x06（ZIP 空檔案）"},
	{FormatZIP, []byte{'P', 'K', 0x07, 0x08}, "PK\x07\x08（ZIP 跨檔）"},
	{Format7Z, []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}, "37 7A BC AF 27 1C（7z）"},
	{FormatRAR, []byte{'R', 'a', 'r', '!', 0x1A, 0x07}, "Rar!\\x1A\\x07（RAR4/RAR5）"},
}

// DetectFormat 從檔案頭判斷實際壓縮包格式。
// 副檔名與 MIME 僅用於掃描期候選篩選；本函式為最終格式判定來源（架構 §7.6）。
// 回傳空字串表示不是任何已知壓縮包格式。
func DetectFormat(path string) (Format, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("archive: 開啟檔案失敗: %w", err)
	}
	defer f.Close()

	// 最長簽名 8 位元組（RAR5 判別需 8 bytes）
	const headerLen = 8
	header := make([]byte, headerLen)
	n, err := io.ReadFull(f, header)
	if err != nil && n < 4 {
		// 檔案過小或讀取失敗：非有效壓縮包
		return "", nil
	}
	header = header[:n]
	return matchSignature(header), nil
}

// matchSignature 依簽名表比對檔案頭。
func matchSignature(header []byte) Format {
	for _, sig := range signatures {
		if len(header) >= len(sig.bytes) && bytesPrefix(header, sig.bytes) {
			// RAR：以第 8 位元組細分 RAR4（0x00）/RAR5（0x01 0x00），
			// 但對解壓流程無影響（7zz 自動處理），統一回 rar
			return sig.format
		}
	}
	return ""
}

// bytesPrefix 等效 bytes.HasPrefix（避免為單一調用引入 bytes 包差異）。
func bytesPrefix(s, prefix []byte) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := range prefix {
		if s[i] != prefix[i] {
			return false
		}
	}
	return true
}

// IsArchiveFormat 檢查字串是否為已知格式值。
func IsArchiveFormat(s string) bool {
	switch Format(s) {
	case FormatZIP, Format7Z, FormatRAR:
		return true
	default:
		return false
	}
}

var (
	rePartRar      = regexp.MustCompile(`(?i)\.part(\d+)\.rar$`)
	reSplitNumeric = regexp.MustCompile(`(?i)\.(?:7z|zip|rar)\.(\d{3,})$`)
	reLegacySplit  = regexp.MustCompile(`(?i)\.[rz]\d{2}$`)
)

// IsSecondaryVolume 判斷檔名是否為分卷壓縮包的非第一分卷（例如 .part2.rar、.part02.rar、
// .7z.002、.zip.002、.r00、.z01）。7z 解壓首卷時會自動合併讀取後續分卷，
// 對非首卷再次單獨呼叫 7z 會直接報錯退出碼 2，因此解壓階段應直接略過。
func IsSecondaryVolume(fileName string) bool {
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" {
		return false
	}
	if m := rePartRar.FindStringSubmatch(base); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 1 {
			return true
		}
		return false
	}
	if m := reSplitNumeric.FindStringSubmatch(base); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 1 {
			return true
		}
		return false
	}
	return reLegacySplit.MatchString(base)
}
