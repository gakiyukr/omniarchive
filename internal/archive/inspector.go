package archive

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Entry 為 7zz l -slt 技術列表的單一條目。
type Entry struct {
	Path      string
	Size      int64 // 解壓後大小（Zip Bomb 預估依據）
	Encrypted bool  // 加密狀態（+/−）
	IsDir     bool  // 目錄條目（Folder = +）
	Symlink   bool  // 符號連結條目（Symbolic Link 欄位或 Unix mode 的 l 開頭）
}

// Inspection 為壓縮包預檢結果。
type Inspection struct {
	FormatHint string  // 7zz 判斷的檔案類型（如 Zip、7z）
	TotalSize  int64   // 解壓後總大小（全部條目 Size 加總）
	FileCount  int     // 檔案數（不含目錄）
	Encrypted  bool    // 任一條目加密
	Entries    []Entry // 全部條目（路徑安全預檢用）
}

// Inspect 以 `7zz l -slt` 列出壓縮包內容並解析（無密碼模式）。
// 解壓前必經步驟：條目路徑安全預檢（Zip Slip）、解壓大小/數量限額依據。
func Inspect(ctx context.Context, sevenZipPath, archivePath string) (*Inspection, error) {
	return InspectWithPassword(ctx, sevenZipPath, archivePath, "")
}

// InspectWithPassword 以 `7zz l -slt -y -p<password>` 列出壓縮包內容並解析。
// 一律帶 `-p` 避免 7zz 在遇到頭部加密時於 stdin 阻塞；若退出碼為 2 且為密碼錯誤，
// 回傳 *ExtractError{Kind: ErrKindWrongPassword} 供上層繼續嘗試下一個密碼候選。
func InspectWithPassword(ctx context.Context, sevenZipPath, archivePath, password string) (*Inspection, error) {
	// 與 Extract 一致：archive 路徑置於 -- 之前，避免以 '-' 開頭的檔名被當成開關。
	args := []string{"l", "-slt", "-y", "-p" + password, archivePath, "--"}
	cmd := exec.CommandContext(ctx, sevenZipPath, args...)
	var stdout bytes.Buffer
	var stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &ExtractError{Kind: ErrKindCancelled, Exit: -1,
				Message: ctxErr.Error(), Cause: ctxErr}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			errText := combineSevenZipError(stderr.String(), stdout.String())
			if password != "" {
				errText = strings.ReplaceAll(errText, password, "***")
			}
			return nil, classifyFailure(exitErr.ExitCode(), errText)
		}
		return nil, fmt.Errorf("archive: 7zz l -slt 失敗（%s）: %w", err, err)
	}
	return parseTechList(stdout.String())
}

// parseTechList 解析 7zz -slt 技術列表格式：
//
//	檔頭區（---------- 分隔線前）：Type = Zip 等
//	條目區：Path/Size/Encrypted/CRC 等 key = value，條目間以空行分隔
func parseTechList(text string) (*Inspection, error) {
	insp := &Inspection{}

	// 以 ---------- 分隔檔頭與條目區
	headerPart, entryPart, _ := strings.Cut(text, "\n----------")

	// 檔頭：Type 行
	scanner := bufio.NewScanner(strings.NewReader(headerPart))
	for scanner.Scan() {
		key, value, ok := splitKV(scanner.Text())
		if ok && key == "Type" {
			insp.FormatHint = value
		}
	}

	// 條目區：空行分隔的 key=value 區塊
	var (
		current   Entry
		hasFields bool
		overflow  bool
	)
	flush := func() {
		if hasFields {
			if !current.IsDir {
				insp.FileCount++
			}
			if current.Size > 0 && insp.TotalSize > math.MaxInt64-current.Size {
				overflow = true
			} else if current.Size > 0 {
				insp.TotalSize += current.Size
			}
			if current.Encrypted {
				insp.Encrypted = true
			}
			insp.Entries = append(insp.Entries, current)
			current = Entry{}
			hasFields = false
		}
	}
	scanner = bufio.NewScanner(strings.NewReader(entryPart))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		key, value, ok := splitKV(line)
		if !ok {
			continue
		}
		hasFields = true
		switch key {
		case "Path":
			// Windows 來源壓縮包沿用 '\' 分隔符；統一為 '/' 供後續檢查
			current.Path = strings.ReplaceAll(value, "\\", "/")
		case "Size":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil {
				current.Size = n
			}
		case "Folder":
			current.IsDir = value == "+"
		case "Encrypted":
			current.Encrypted = value == "+"
		case "Attributes":
			// Unix 壓縮包的 symlink 在 Attributes 的 mode 欄以 'l' 開頭
			// （如 "A_ lrwxrwxrwx"）
			if attributesIndicateSymlink(value) {
				current.Symlink = true
			}
		case "Symbolic Link":
			if strings.TrimSpace(value) != "" {
				current.Symlink = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("archive: 讀取 7zz 列表輸出失敗（單行過長或串流錯誤）: %w", err)
	}
	flush()

	if overflow {
		return nil, fmt.Errorf("archive: 壓縮包宣告大小總和溢位")
	}
	if len(insp.Entries) == 0 {
		return nil, fmt.Errorf("archive: 7zz 列表解析失敗（無任何條目）")
	}
	return insp, nil
}

// splitKV 解析 "Key = Value" 行（7zz 固定單空格包夾等號）。
func splitKV(line string) (string, string, bool) {
	_, rest, found := strings.Cut(line, " = ")
	if !found {
		return "", "", false
	}
	key, _, _ := strings.Cut(line, " = ")
	return strings.TrimSpace(key), strings.TrimSpace(rest), true
}

// attributesIndicateSymlink 解析 7zz Attributes 欄位的 Unix mode token，
// 判斷是否為符號連結（首字元 l + 9 個權限字元）。
func attributesIndicateSymlink(value string) bool {
	for _, field := range strings.Fields(value) {
		if len(field) < 10 || field[0] != 'l' {
			continue
		}
		ok := true
		for _, r := range field[1:10] {
			switch r {
			case 'r', 'w', 'x', 's', 'S', 't', 'T', '-':
			default:
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// hasWindowsDrivePrefix 偵測 Windows 磁碟機盤符前綴（例如 "C:\..."、"C:/..."、"C:"）。
// Linux 上 filepath.IsLocal 不識別盤符語法，因此必須顯式跨平台拒絕。
func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// CheckEntries 預檢全部條目路徑（Zip Slip 防護第一層，架構 §7.6）：
// 跨平台統一分隔符後，拒絕絕對路徑、Windows 盤符路徑與 .. 逃逸；
// 並在解壓前拒絕符號連結條目（7zz 解壓後 PostCheck 已太晚）。
// 7zz 本身會剝除 ../ 前綴，但「惡意壓縮包拒絕解壓」比「默默剝除」更符合歸檔場景。
func CheckEntries(insp *Inspection) error {
	for _, e := range insp.Entries {
		if e.Symlink {
			return fmt.Errorf("archive: 壓縮包含符號連結條目 %q（拒絕解壓）", e.Path)
		}
		norm := strings.ReplaceAll(e.Path, "\\", "/")
		if norm == "" || strings.HasPrefix(norm, "/") || hasWindowsDrivePrefix(norm) {
			return fmt.Errorf("archive: 壓縮包含不安全路徑 %q（Zip Slip 防護）", e.Path)
		}
		clean := filepath.Clean(filepath.FromSlash(norm))
		// filepath.IsLocal 拒絕絕對路徑、盤符路徑與 .. 逃逸（Go 1.20+）
		if !filepath.IsLocal(clean) {
			return fmt.Errorf("archive: 壓縮包含不安全路徑 %q（Zip Slip 防護）", e.Path)
		}
	}
	return nil
}

// CheckLimits 預檢解壓大小與檔案數限額（Zip Bomb 防護）。
func CheckLimits(insp *Inspection, maxTotalSize int64, maxFileCount int) error {
	if maxTotalSize > 0 && insp.TotalSize > maxTotalSize {
		return fmt.Errorf("archive: 解壓後總大小 %d 位元組超過上限 %d（Zip Bomb 防護）",
			insp.TotalSize, maxTotalSize)
	}
	if maxFileCount > 0 && insp.FileCount > maxFileCount {
		return fmt.Errorf("archive: 檔案數 %d 超過上限 %d（Zip Bomb 防護）",
			insp.FileCount, maxFileCount)
	}
	return nil
}

// CheckVersion 確認 7zz 可用並回傳版本描述（部署依賴檢查）。
func CheckVersion(ctx context.Context, sevenZipPath string) (string, error) {
	out, err := exec.CommandContext(ctx, sevenZipPath, "-h").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("archive: 無法執行 7zz（%s）: %w", sevenZipPath, err)
	}
	// 首行即版本描述（如 "7-Zip 25.01 (x64) : Copyright (c) 1999-2024 ..."）
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line), nil
		}
	}
	return "（無版本輸出）", nil
}
