// Package archive 實作壓縮包處理：格式識別（Magic Bytes）、7zz 預檢與解壓、
// 密碼庫。本包為唯一允許 exec 7zz 的模組（架構 §4 包依賴規則）。
package archive

import (
	"bytes"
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

// zipEOCDSig 為 ZIP End of Central Directory 簽名（標準多卷 ZIP 的最後一個 .zip 檔頭為截斷資料，須以檔尾 EOCD 驗證）。
var zipEOCDSig = []byte{'P', 'K', 0x05, 0x06}

// DetectFormat 從檔案頭判斷實際壓縮包格式。
// 副檔名與 MIME 僅用於掃描期候選篩選；本函式為最終格式判定來源（架構 §7.6）。
// 若為標準多卷 ZIP 的入口檔（同目錄存在 .z01 且該 .zip 檔尾含 EOCD 簽名），亦識別為 FormatZIP。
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
	if fmtKind := matchSignature(header); fmtKind != "" {
		return fmtKind, nil
	}
	// 標準多卷 ZIP（.z01/.z02 + .zip）：入口 .zip 檔頭可能不含 PK\x03\x04，僅檔尾含 EOCD 簽名。
	if strings.EqualFold(filepath.Ext(path), ".zip") && hasLegacyZipCompanionOnDisk(path) {
		if hasZipEOCD(f) {
			return FormatZIP, nil
		}
	}
	return "", nil
}

// hasZipEOCD 檢查檔案尾端最多 65557 位元組（EOCD 固定 22 位元組 + 最長 65535 註解）是否包含 ZIP EOCD 簽名。
func hasZipEOCD(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Size() < 22 {
		return false
	}
	const maxTail = 65535 + 22
	readLen := st.Size()
	if readLen > maxTail {
		readLen = maxTail
	}
	buf := make([]byte, readLen)
	if _, err := f.ReadAt(buf, st.Size()-readLen); err != nil && !isEOF(err) {
		return false
	}
	return bytes.LastIndex(buf, zipEOCDSig) >= 0
}

func isEOF(err error) bool {
	return err == io.EOF || err == io.ErrUnexpectedEOF
}

// hasLegacyZipCompanionOnDisk 檢查與 .zip 同目錄是否存在對應的 .z01 分卷檔（不分大小寫）。
func hasLegacyZipCompanionOnDisk(zipPath string) bool {
	dir := filepath.Dir(zipPath)
	base := filepath.Base(zipPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return false
	}
	want := strings.ToLower(stem + ".z01")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.ToLower(e.Name()) == want {
			return true
		}
	}
	return false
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

// VolumeScheme 標示分卷壓縮包的命名規則類型。
type VolumeScheme string

const (
	VolumeSchemeNone      VolumeScheme = ""
	VolumeSchemePartRar   VolumeScheme = "part_rar"   // foo.part1.rar / foo.part02.rar
	VolumeSchemeSplitNum  VolumeScheme = "split_num"  // foo.7z.001 / foo.zip.002 / foo.rar.001
	VolumeSchemeLegacyRar VolumeScheme = "legacy_rar" // foo.rar + foo.r00 / foo.r01
	VolumeSchemeLegacyZip VolumeScheme = "legacy_zip" // foo.zip + foo.z01 / foo.z02
)

// VolumeInfo 描述單一檔名的分卷解析結果。
type VolumeInfo struct {
	// IsMultipart 表示檔名本身具備明確分卷特徵（.partN.rar / .(7z|zip|rar).NNN / .rNN / .zNN）；
	// 單獨的 .rar 或 .zip 為 false（僅在搭配同組 .rNN/.zNN 時構成舊式分卷組）。
	IsMultipart bool
	Scheme      VolumeScheme
	// GroupKey 為小寫歸一化後的分卷組識別鍵，同組全部成員共用完全一致的鍵值。
	GroupKey string
	// BaseStem 為去除分卷與壓縮副檔名後保留原始大小寫的乾淨基名（供資料夾與標題命名）。
	BaseStem string
	// Index 為 1-based 分卷序號（舊式續卷 .r00/.z01 起算為 >=2）。
	Index int
	// IsSecondary 為 true 表示非入口續卷（7z 解壓首卷時會自動讀取，不可單獨解壓）。
	IsSecondary bool
}

var (
	rePartRar      = regexp.MustCompile(`(?i)^(.+?)\.part(\d+)\.rar$`)
	reSplitNumeric = regexp.MustCompile(`(?i)^(.+?)\.(7z|zip|rar)\.(\d{3,})$`)
	reLegacyRar    = regexp.MustCompile(`(?i)^(.+?)\.r(\d{2})$`)
	reLegacyZip    = regexp.MustCompile(`(?i)^(.+?)\.z(\d{2})$`)
	reCompoundTar  = regexp.MustCompile(`(?i)^(.+?)\.tar\.(gz|xz|bz2|zst)$`)
)

// ParseVolume 解析檔名的明確分卷資訊；一般非明確分卷檔回傳零值（IsMultipart=false）。
func ParseVolume(fileName string) VolumeInfo {
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" {
		return VolumeInfo{}
	}
	if m := rePartRar.FindStringSubmatch(base); len(m) == 3 {
		idx, err := strconv.Atoi(m[2])
		if err != nil {
			return VolumeInfo{}
		}
		return VolumeInfo{
			IsMultipart: true,
			Scheme:      VolumeSchemePartRar,
			GroupKey:    "part_rar:" + strings.ToLower(m[1]),
			BaseStem:    m[1],
			Index:       idx,
			IsSecondary: idx > 1,
		}
	}
	if m := reSplitNumeric.FindStringSubmatch(base); len(m) == 4 {
		idx, err := strconv.Atoi(m[3])
		if err != nil {
			return VolumeInfo{}
		}
		ext := strings.ToLower(m[2])
		return VolumeInfo{
			IsMultipart: true,
			Scheme:      VolumeSchemeSplitNum,
			GroupKey:    "split_num:" + strings.ToLower(m[1]) + "." + ext,
			BaseStem:    m[1],
			Index:       idx,
			IsSecondary: idx > 1,
		}
	}
	if m := reLegacyRar.FindStringSubmatch(base); len(m) == 3 {
		idx, _ := strconv.Atoi(m[2])
		return VolumeInfo{
			IsMultipart: true,
			Scheme:      VolumeSchemeLegacyRar,
			GroupKey:    "legacy_rar:" + strings.ToLower(m[1]),
			BaseStem:    m[1],
			Index:       idx + 2, // .rar 視為首卷 1，.r00 視為 2
			IsSecondary: true,
		}
	}
	if m := reLegacyZip.FindStringSubmatch(base); len(m) == 3 {
		idx, _ := strconv.Atoi(m[2])
		return VolumeInfo{
			IsMultipart: true,
			Scheme:      VolumeSchemeLegacyZip,
			GroupKey:    "legacy_zip:" + strings.ToLower(m[1]),
			BaseStem:    m[1],
			Index:       idx + 1, // .zip 視為入口首卷 1，.z01 視為 2
			IsSecondary: true,
		}
	}
	return VolumeInfo{}
}

// VolumeGroupKeyForFile 回傳檔名所屬的分卷組鍵與入口/續卷角色：
//   - 明確分卷（.partN.rar / .7z.NNN / .zip.NNN / .rar.NNN / .rNN / .zNN）回傳其組鍵；
//   - .rar / .zip 亦回傳對應的 legacy_rar / legacy_zip 組鍵（isPrimary=true），
//     以便與同組的 .r00 / .z01 自動關聯；
//   - 非壓縮包回傳 ("", false, false)。
func VolumeGroupKeyForFile(fileName string) (groupKey string, isPrimary bool, isSecondary bool) {
	v := ParseVolume(fileName)
	if v.IsMultipart {
		return v.GroupKey, !v.IsSecondary, v.IsSecondary
	}
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" {
		return "", false, false
	}
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return "", false, false
	}
	switch ext {
	case ".rar":
		return "legacy_rar:" + strings.ToLower(stem), true, false
	case ".zip":
		return "legacy_zip:" + strings.ToLower(stem), true, false
	default:
		return "", false, false
	}
}

// IsMultipartVolume 判斷檔名是否具備明確分卷特徵（含首卷 .part1.rar/.7z.001 與續卷 .part2.rar/.r00/.z01）。
func IsMultipartVolume(fileName string) bool {
	return ParseVolume(fileName).IsMultipart
}

// IsSecondaryVolume 判斷檔名是否為分卷壓縮包的非第一分卷（例如 .part2.rar、.part02.rar、
// .7z.002、.zip.002、.r00、.z01）。7z 解壓首卷時會自動合併讀取後續分卷，
// 對非首卷再次單獨呼叫 7z 會直接報錯退出碼 2，因此解壓階段應直接略過。
func IsSecondaryVolume(fileName string) bool {
	return ParseVolume(fileName).IsSecondary
}

// IsArchiveCandidateName 依檔名判斷是否為壓縮包候選（涵蓋單卷 .zip/.7z/.rar 與各類分卷副檔名）。
func IsArchiveCandidateName(fileName string) bool {
	if IsMultipartVolume(fileName) {
		return true
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filepath.Base(fileName)))) {
	case ".zip", ".7z", ".rar":
		return true
	default:
		return false
	}
}

// TrimArchiveStem 去除分卷與壓縮包副檔名（例如 .part1.rar / .7z.001 / .zip.001 / .r00 / .tar.gz / .rar），
// 回傳乾淨的作品／資料夾名稱；非壓縮包則比照一般單層副檔名去除。
func TrimArchiveStem(fileName string) string {
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	if v := ParseVolume(base); v.IsMultipart && strings.TrimSpace(v.BaseStem) != "" {
		return strings.TrimSpace(v.BaseStem)
	}
	if m := reCompoundTar.FindStringSubmatch(base); len(m) == 3 && strings.TrimSpace(m[1]) != "" {
		return strings.TrimSpace(m[1])
	}
	ext := filepath.Ext(base)
	if ext == "" || ext == base {
		return base
	}
	return strings.TrimSpace(strings.TrimSuffix(base, ext))
}

// HasPrimaryVolumeOnDisk 檢查磁碟同目錄中是否存在與續卷同組的入口首卷（不分大小寫）。
func HasPrimaryVolumeOnDisk(secondaryPath string) bool {
	if strings.TrimSpace(secondaryPath) == "" {
		return false
	}
	groupKey, _, isSecondary := VolumeGroupKeyForFile(secondaryPath)
	if !isSecondary || groupKey == "" {
		return false
	}
	dir := filepath.Dir(secondaryPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ek, isPrimary, _ := VolumeGroupKeyForFile(e.Name())
		if isPrimary && ek == groupKey {
			return true
		}
	}
	return false
}

// SiblingVolumePaths 掃描主卷所在目錄，回傳同分卷組內所有其他續卷的完整路徑（排除自身）。
// 供解壓後清理原壓縮包時一併移除 part2/part3 等續卷，避免磁碟殘留。
func SiblingVolumePaths(primaryPath string) []string {
	if strings.TrimSpace(primaryPath) == "" {
		return nil
	}
	groupKey, _, _ := VolumeGroupKeyForFile(primaryPath)
	if groupKey == "" {
		return nil
	}
	dir := filepath.Dir(primaryPath)
	selfLower := strings.ToLower(filepath.Base(primaryPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.ToLower(e.Name()) == selfLower {
			continue
		}
		ek, _, isSecondary := VolumeGroupKeyForFile(e.Name())
		if isSecondary && ek == groupKey {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}
