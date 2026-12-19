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
	FormatZIP   Format = "zip"
	Format7Z    Format = "7z"
	FormatRAR   Format = "rar"
	FormatGZIP  Format = "gz"
	FormatBZIP2 Format = "bz2"
	FormatXZ    Format = "xz"
	FormatZSTD  Format = "zst"
	FormatTAR   Format = "tar"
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

// signatures 為格式簽名表（架構 §7.6；覆蓋 ZIP/7z/RAR4/RAR5/GZIP/BZIP2/XZ/ZSTD）。
var signatures = []magicSignature{
	{FormatZIP, []byte{'P', 'K', 0x03, 0x04}, "PK\x03\x04（ZIP 一般檔頭）"},
	{FormatZIP, []byte{'P', 'K', 0x05, 0x06}, "PK\x05\x06（ZIP 空檔案）"},
	{FormatZIP, []byte{'P', 'K', 0x07, 0x08}, "PK\x07\x08（ZIP 跨檔）"},
	{Format7Z, []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}, "37 7A BC AF 27 1C（7z）"},
	{FormatRAR, []byte{'R', 'a', 'r', '!', 0x1A, 0x07}, "Rar!\\x1A\\x07（RAR4/RAR5）"},
	{FormatGZIP, []byte{0x1F, 0x8B, 0x08}, "1F 8B 08（GZIP）"},
	{FormatBZIP2, []byte{'B', 'Z', 'h'}, "BZh（BZIP2）"},
	{FormatXZ, []byte{0xFD, 0x37, 0x7A, 0x58, 0x5A, 0x00}, "FD 37 7A 58 5A 00（XZ）"},
	{FormatZSTD, []byte{0x28, 0xB5, 0x2F, 0xFD}, "28 B5 2F FD（ZSTD）"},
}

// zipEOCDSig 為 ZIP End of Central Directory 簽名（標準多卷 ZIP 的最後一個 .zip 檔頭為截斷資料，須以檔尾 EOCD 驗證）。
var zipEOCDSig = []byte{'P', 'K', 0x05, 0x06}

// tarUstarSig 為 POSIX TAR 檔頭位移 257 位元組處的魔術字元。
var tarUstarSig = []byte("ustar")

// DetectFormat 從檔案頭判斷實際壓縮包格式。
// 副檔名與 MIME 僅用於掃描期候選篩選；本函式為最終格式判定來源（架構 §7.6）。
// 若為標準多卷 ZIP/ZIPX 的入口檔（同目錄存在 .z01/.zx01 且該檔尾含 EOCD 簽名），亦識別為 FormatZIP。
// 回傳空字串表示不是任何已知壓縮包格式。
func DetectFormat(path string) (Format, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("archive: 開啟檔案失敗: %w", err)
	}
	defer f.Close()

	// 最長前置簽名 8 位元組（RAR5 判別需 8 bytes）
	const headerLen = 8
	header := make([]byte, headerLen)
	n, err := io.ReadFull(f, header)
	if err != nil && n < 3 {
		// 檔案過小或讀取失敗：非有效壓縮包
		return "", nil
	}
	header = header[:n]
	if fmtKind := matchSignature(header); fmtKind != "" {
		return fmtKind, nil
	}
	// POSIX TAR：魔術字元 "ustar" 位於檔案位移 257 處
	var tarMagic [5]byte
	if rn, rerr := f.ReadAt(tarMagic[:], 257); rn == len(tarUstarSig) && (rerr == nil || isEOF(rerr)) && bytes.Equal(tarMagic[:], tarUstarSig) {
		return FormatTAR, nil
	}
	// 標準多卷 ZIP/ZIPX（.z01/.z02 + .zip 或 .zx01 + .zipx）：入口檔頭可能不含 PK\x03\x04，僅檔尾含 EOCD 簽名。
	ext := strings.ToLower(filepath.Ext(path))
	if (ext == ".zip" || ext == ".zipx") && hasLegacyZipCompanionOnDisk(path) {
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

// hasLegacyZipCompanionOnDisk 檢查與 .zip/.zipx 同目錄是否存在對應的 .z01/.zx01 分卷檔（不分大小寫）。
func hasLegacyZipCompanionOnDisk(zipPath string) bool {
	dir := filepath.Dir(zipPath)
	base := filepath.Base(zipPath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		return false
	}
	companionExt := ".z01"
	if strings.EqualFold(ext, ".zipx") {
		companionExt = ".zx01"
	}
	want := strings.ToLower(stem + companionExt)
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
	case FormatZIP, Format7Z, FormatRAR, FormatGZIP, FormatBZIP2, FormatXZ, FormatZSTD, FormatTAR:
		return true
	default:
		return false
	}
}

// VolumeScheme 標示分卷壓縮包的命名規則類型。
type VolumeScheme string

const (
	VolumeSchemeNone       VolumeScheme = ""
	VolumeSchemePartRar    VolumeScheme = "part_rar"    // foo.part1.rar / foo.part02.rar
	VolumeSchemePartOther  VolumeScheme = "part_other"  // foo.part1.7z / foo.part1.zip / foo.part1.zipx
	VolumeSchemeSplitNum   VolumeScheme = "split_num"   // foo.7z.001 / foo.zip.002 / foo.tar.gz.001
	VolumeSchemeLegacyRar  VolumeScheme = "legacy_rar"  // foo.rar + foo.r00~r99 / foo.s00~s99 / foo.t00~t99
	VolumeSchemeLegacyZip  VolumeScheme = "legacy_zip"  // foo.zip + foo.z01~z99
	VolumeSchemeLegacyZipx VolumeScheme = "legacy_zipx" // foo.zipx + foo.zx01~zx99
	VolumeSchemeRawNum     VolumeScheme = "raw_num"     // foo.001 / foo.002（無中間壓縮副檔名的純數字分卷）
)

// VolumeInfo 描述單一檔名的分卷解析結果。
type VolumeInfo struct {
	// IsMultipart 表示檔名本身具備明確分卷特徵；
	// 單獨的 .rar / .zip / .zipx 為 false（僅在搭配同組舊式續卷時構成舊式分卷組）。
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

// ══════════ 常見壓縮格式與分卷匹配清單（表驅動集中維護）══════════

// singleArchiveExtensions 為常見單檔壓縮格式副檔名清單（小寫，含前導點）。
var singleArchiveExtensions = map[string]bool{
	".zip":  true,
	".zipx": true,
	".7z":   true,
	".rar":  true,
	".tar":  true,
	".tgz":  true,
	".txz":  true,
	".tbz":  true,
	".tbz2": true,
	".tzst": true,
	".gz":   true,
	".xz":   true,
	".bz2":  true,
	".zst":  true,
}

// compoundArchiveSuffixes 為常見複合壓縮副檔名清單（用於剝離乾淨資料夾名）。
var compoundArchiveSuffixes = []string{
	".tar.gz",
	".tar.xz",
	".tar.bz2",
	".tar.zst",
	".tar.lzma",
}

// legacyPrimarySchemes 將舊式分卷的入口副檔名對應至其分卷組前綴，
// 讓單檔入口與對應續卷（.rar↔.r00/.s00/.t00、.zip↔.z01、.zipx↔.zx01）共用同一組鍵。
var legacyPrimarySchemes = map[string]VolumeScheme{
	".rar":  VolumeSchemeLegacyRar,
	".zip":  VolumeSchemeLegacyZip,
	".zipx": VolumeSchemeLegacyZipx,
}

type multipartRule struct {
	name   string
	scheme VolumeScheme
	re     *regexp.Regexp
	parse  func(m []string) (stem, groupKey string, index int, isSecondary bool, ok bool)
}

// multipartVolumeRules 為有序分卷匹配規則列表（精確規則在前、通用純數字規則在後）。
// 新增支援的分卷命名格式時，只需在此列表補上一筆規則即可自動套用於掃描、拆單、解壓、清理與命名。
var multipartVolumeRules = []multipartRule{
	{
		name:   "rar_part_n", // foo.part1.rar / foo.part01.rar / foo.part002.rar
		scheme: VolumeSchemePartRar,
		re:     regexp.MustCompile(`(?i)^(.+?)\.part(\d+)\.rar$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			idx, err := strconv.Atoi(m[2])
			if err != nil || idx <= 0 {
				return "", "", 0, false, false
			}
			return m[1], string(VolumeSchemePartRar) + ":" + strings.ToLower(m[1]), idx, idx > 1, true
		},
	},
	{
		name:   "other_part_n", // foo.part1.7z / foo.part1.zip / foo.part1.zipx
		scheme: VolumeSchemePartOther,
		re:     regexp.MustCompile(`(?i)^(.+?)\.part(\d+)\.(7z|zip|zipx)$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			idx, err := strconv.Atoi(m[2])
			if err != nil || idx <= 0 {
				return "", "", 0, false, false
			}
			ext := strings.ToLower(m[3])
			return m[1], string(VolumeSchemePartOther) + ":" + strings.ToLower(m[1]) + "." + ext, idx, idx > 1, true
		},
	},
	{
		name:   "compound_tar_split_num", // foo.tar.gz.001 / foo.tar.xz.001 / foo.tar.bz2.001 / foo.tar.zst.001
		scheme: VolumeSchemeSplitNum,
		re:     regexp.MustCompile(`(?i)^(.+?)\.(tar\.(?:gz|xz|bz2|zst|lzma))\.(\d{2,})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			idx, err := strconv.Atoi(m[3])
			if err != nil || idx <= 0 {
				return "", "", 0, false, false
			}
			ext := strings.ToLower(m[2])
			return m[1], string(VolumeSchemeSplitNum) + ":" + strings.ToLower(m[1]) + "." + ext, idx, idx > 1, true
		},
	},
	{
		name:   "archive_split_num", // foo.7z.001 / foo.zip.001 / foo.zipx.001 / foo.rar.001 / foo.tar.001 / foo.tgz.001 ...
		scheme: VolumeSchemeSplitNum,
		re:     regexp.MustCompile(`(?i)^(.+?)\.(7z|zip|zipx|rar|tar|tgz|txz|tbz|tbz2|tzst|gz|xz|bz2|zst)\.(\d{2,})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			idx, err := strconv.Atoi(m[3])
			if err != nil || idx <= 0 {
				return "", "", 0, false, false
			}
			ext := strings.ToLower(m[2])
			return m[1], string(VolumeSchemeSplitNum) + ":" + strings.ToLower(m[1]) + "." + ext, idx, idx > 1, true
		},
	},
	{
		name:   "legacy_rar_r_s_t", // foo.r00~r99 / foo.s00~s99 / foo.t00~t99（對應入口 foo.rar）
		scheme: VolumeSchemeLegacyRar,
		re:     regexp.MustCompile(`(?i)^(.+?)\.([rst])(\d{2})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			n, err := strconv.Atoi(m[3])
			if err != nil {
				return "", "", 0, false, false
			}
			letterOffset := int(strings.ToLower(m[2])[0]-'r') * 100
			// .rar 為首卷 1；.r00 起算為 2，.s00 為 102，.t00 為 202
			return m[1], string(VolumeSchemeLegacyRar) + ":" + strings.ToLower(m[1]), letterOffset + n + 2, true, true
		},
	},
	{
		name:   "legacy_zipx_zx", // foo.zx01~zx99（對應入口 foo.zipx）
		scheme: VolumeSchemeLegacyZipx,
		re:     regexp.MustCompile(`(?i)^(.+?)\.zx(\d{2})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			n, err := strconv.Atoi(m[2])
			if err != nil || n <= 0 {
				return "", "", 0, false, false
			}
			return m[1], string(VolumeSchemeLegacyZipx) + ":" + strings.ToLower(m[1]), n + 1, true, true
		},
	},
	{
		name:   "legacy_zip_z", // foo.z01~z99（對應入口 foo.zip）
		scheme: VolumeSchemeLegacyZip,
		re:     regexp.MustCompile(`(?i)^(.+?)\.z(\d{2})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			n, err := strconv.Atoi(m[2])
			if err != nil || n <= 0 {
				return "", "", 0, false, false
			}
			return m[1], string(VolumeSchemeLegacyZip) + ":" + strings.ToLower(m[1]), n + 1, true, true
		},
	},
	{
		name:   "raw_numeric_split", // foo.001 / foo.002 / foo.003（無中間壓縮副檔名的純數字分卷）
		scheme: VolumeSchemeRawNum,
		re:     regexp.MustCompile(`(?i)^(.+?)\.(\d{3,})$`),
		parse: func(m []string) (string, string, int, bool, bool) {
			idx, err := strconv.Atoi(m[2])
			if err != nil || idx <= 0 {
				return "", "", 0, false, false
			}
			return m[1], string(VolumeSchemeRawNum) + ":" + strings.ToLower(m[1]), idx, idx > 1, true
		},
	},
}

// ParseVolume 依 multipartVolumeRules 列表解析檔名的明確分卷資訊；一般非分卷檔回傳零值（IsMultipart=false）。
func ParseVolume(fileName string) VolumeInfo {
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" {
		return VolumeInfo{}
	}
	for _, rule := range multipartVolumeRules {
		m := rule.re.FindStringSubmatch(base)
		if len(m) == 0 {
			continue
		}
		stem, gk, idx, isSecondary, ok := rule.parse(m)
		if !ok {
			continue
		}
		return VolumeInfo{
			IsMultipart: true,
			Scheme:      rule.scheme,
			GroupKey:    gk,
			BaseStem:    stem,
			Index:       idx,
			IsSecondary: isSecondary,
		}
	}
	return VolumeInfo{}
}

// VolumeGroupKeyForFile 回傳檔名所屬的分卷組鍵與入口/續卷角色：
//   - 命中 multipartVolumeRules 的明確分卷回傳其組鍵；
//   - 命中 legacyPrimarySchemes 的 .rar / .zip / .zipx 亦回傳對應舊式分卷組鍵（isPrimary=true），
//     以便與同組的 .r00/.s00/.z01/.zx01 自動關聯；
//   - 其餘非分卷檔案回傳 ("", false, false)。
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
	if scheme, ok := legacyPrimarySchemes[ext]; ok {
		return string(scheme) + ":" + strings.ToLower(stem), true, false
	}
	return "", false, false
}

// IsMultipartVolume 判斷檔名是否具備明確分卷特徵（含首卷 .part1.rar/.7z.001/.001 與各類續卷）。
func IsMultipartVolume(fileName string) bool {
	return ParseVolume(fileName).IsMultipart
}

// IsSecondaryVolume 判斷檔名是否為分卷壓縮包的非第一分卷（例如 .part2.rar、.7z.002、.r00、.z01、.002）。
// 7z 解壓首卷時會自動合併讀取後續分卷，對非首卷再次單獨呼叫 7z 會直接報錯退出碼 2，因此解壓階段應略過。
func IsSecondaryVolume(fileName string) bool {
	return ParseVolume(fileName).IsSecondary
}

// IsArchiveCandidateName 依檔名判斷是否為壓縮包候選（涵蓋單檔清單與全部分卷規則表）。
func IsArchiveCandidateName(fileName string) bool {
	if IsMultipartVolume(fileName) {
		return true
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filepath.Base(fileName))))
	return singleArchiveExtensions[ext]
}

// TrimArchiveStem 去除分卷與壓縮包副檔名（例如 .part1.rar / .7z.001 / .tar.gz.001 / .001 / .r00 / .tar.gz / .rar），
// 回傳乾淨的作品／資料夾名稱；非壓縮包則比照一般單層副檔名去除。
func TrimArchiveStem(fileName string) string {
	base := strings.TrimSpace(filepath.Base(fileName))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	if v := ParseVolume(base); v.IsMultipart && strings.TrimSpace(v.BaseStem) != "" {
		return strings.TrimSpace(v.BaseStem)
	}
	lower := strings.ToLower(base)
	for _, suf := range compoundArchiveSuffixes {
		if strings.HasSuffix(lower, suf) && len(base) > len(suf) {
			return strings.TrimSpace(base[:len(base)-len(suf)])
		}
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
