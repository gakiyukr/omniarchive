package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrorKind 為解壓失敗分類（架構 §7.6 保守策略）。
type ErrorKind string

const (
	// ErrKindWrongPassword 僅在「退出碼 2 + stderr 含 wrong password 文本」同時成立時判定。
	ErrKindWrongPassword ErrorKind = "wrong_password"
	// ErrKindFailed 為一般解壓錯誤：無法確定原因時一律歸此類（不猜測、不自動續試候選）。
	ErrKindFailed ErrorKind = "failed"
	// ErrKindUsage 為命令列錯誤（7z 退出碼 7）。
	ErrKindUsage ErrorKind = "usage"
	// ErrKindOOM 為記憶體不足（退出碼 8）。
	ErrKindOOM ErrorKind = "out_of_memory"
	// ErrKindCancelled 為操作被 context 取消／逾時中止（非解壓本身失敗）。
	ErrKindCancelled ErrorKind = "cancelled"
)

// Result 為解壓執行結果。
type Result struct {
	Format       Format
	ExtractedDir string
	FileCount    int
	TotalSize    int64 // 預檢估計值
	PasswordUsed bool  // 是否動用了密碼（不記錄密碼內容）
}

// ExtractError 為分類後的解壓錯誤。
type ExtractError struct {
	Kind    ErrorKind
	Exit    int
	Message string // stderr 摘要（永不包含密碼內容）
	// Cause 保留底層原因（如 context.Canceled），供 errors.Is 判斷取消。
	Cause error
}

func (e *ExtractError) Error() string {
	return fmt.Sprintf("archive: 解壓失敗（%s，退出碼 %d）: %s", e.Kind, e.Exit, e.Message)
}

// Unwrap 暴露底層原因（context 取消等）給 errors.Is / errors.As。
func (e *ExtractError) Unwrap() error {
	return e.Cause
}

// Extractor 執行 7zz 解壓。
type Extractor struct {
	SevenZipPath string
	// MaxExtractSize / MaxFileCount 為 Zip Bomb 防護上限（<=0 = 不限，不建議）。
	MaxExtractSize int64
	MaxFileCount   int
}

// Extract 解壓 archivePath 到全新空目錄 extractDir（呼叫方保證為獨立任務目錄）。
//
// 安全防護（架構 §7.6）：
//  1. `l -slt` 預檢：條目路徑 Zip Slip 驗證 + 解壓大小/檔案數限額；
//  2. `x -y` 解壓到獨立 tempdir；
//  3. 解壓後 PostCheck 複查（symlink / 越界 / 數量一致性）。
//
// password 為空表示嘗試無密碼解壓；密碼以 `-p` 合成單一 argv 傳遞
// （exec 不經 shell，無注入風險；/proc cmdline 暴露風險見架構風險 #6）。
func (x *Extractor) Extract(ctx context.Context, archivePath, extractDir string, password string) (*Result, error) {
	// ── 1. 預檢 ──
	insp, err := InspectWithPassword(ctx, x.SevenZipPath, archivePath, password)
	if err != nil {
		var ee *ExtractError
		if errors.As(err, &ee) {
			return nil, ee
		}
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error()}
	}
	if err := CheckEntries(insp); err != nil {
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error()}
	}
	if err := CheckLimits(insp, x.MaxExtractSize, x.MaxFileCount); err != nil {
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error()}
	}

	// ── 2. 解壓 ──
	if err := os.MkdirAll(extractDir, 0o750); err != nil {
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error()}
	}

	// 密碼與 -p 合成單一 argv（空密碼也傳 "-p" 避免 7zz 在 stdin 等待輸入）；
	// exec.CommandContext 直走 argv 不經 shell
	args := []string{"x", "-y", fmt.Sprintf("-o%s", extractDir), "-p" + password}
	// archive 路徑必須在 -- 之前（7zz 語意：-- 之後全為檔名過濾模式）
	args = append(args, archivePath, "--")

	cmd := exec.CommandContext(ctx, x.SevenZipPath, args...)
	cmd.Stdin = strings.NewReader("")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	exit := 0
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &ExtractError{Kind: ErrKindCancelled, Exit: -1,
				Message: ctxErr.Error(), Cause: ctxErr}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		} else {
			// 進程未能啟動（如 7zz 不存在）
			return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error(), Cause: err}
		}
	}

	// ── 3. 保守分類（架構 §7.6：僅「退出碼 2 + stderr 明確證據」才判密碼錯）──
	// 退出碼 1（warning）不再視為成功：部分檔案未解出時靜默當完整產物是資料風險。
	if exit != 0 {
		_ = os.RemoveAll(extractDir)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, &ExtractError{Kind: ErrKindCancelled, Exit: exit,
				Message: ctxErr.Error(), Cause: ctxErr}
		}
		errText := combineSevenZipError(stderr.String(), stdout.String())
		if password != "" {
			errText = strings.ReplaceAll(errText, password, "***")
		}
		return nil, classifyFailure(exit, errText)
	}

	// ── 4. 解壓後複查（Zip Slip 與實際體積防護第二層）──
	count, totalBytes, err := PostCheck(extractDir, extractDir)
	if err != nil {
		_ = os.RemoveAll(extractDir)
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1, Message: err.Error()}
	}
	if x.MaxFileCount > 0 && count > x.MaxFileCount {
		_ = os.RemoveAll(extractDir)
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1,
			Message: fmt.Sprintf("archive: 解壓後實際檔案數 %d 超過安全上限 %d", count, x.MaxFileCount)}
	}
	// 宣告尺寸可被偽造（0／負數），必須以實際落盤總量做第二層大小防護
	if x.MaxExtractSize > 0 && totalBytes > x.MaxExtractSize {
		_ = os.RemoveAll(extractDir)
		return nil, &ExtractError{Kind: ErrKindFailed, Exit: -1,
			Message: fmt.Sprintf("archive: 解壓後實際總大小 %d 位元組超過安全上限 %d", totalBytes, x.MaxExtractSize)}
	}

	format := Format("")
	switch strings.ToLower(strings.TrimSpace(insp.FormatHint)) {
	case "zip":
		format = FormatZIP
	case "7z":
		format = Format7Z
	case "rar", "rar5":
		format = FormatRAR
	case "gzip":
		format = FormatGZIP
	case "bzip2":
		format = FormatBZIP2
	case "xz":
		format = FormatXZ
	case "zstd":
		format = FormatZSTD
	case "tar":
		format = FormatTAR
	}
	return &Result{
		Format:       format,
		ExtractedDir: extractDir,
		FileCount:    count,
		TotalSize:    insp.TotalSize,
		PasswordUsed: password != "",
	}, nil
}

// classifyFailure 依退出碼與 stderr 分類失敗原因（永不包含密碼內容）。
func classifyFailure(exit int, stderrText string) *ExtractError {
	kind := ErrKindFailed
	switch exit {
	case 7:
		kind = ErrKindUsage
	case 8:
		kind = ErrKindOOM
	case 2:
		// 唯一允許判定 wrong_password 的路徑：退出碼 2 且 stderr 有明確文本證據；
		// 其餘（文本不匹配、語言差異、CRC 損毀等）一律保守記為一般解壓錯誤
		if strings.Contains(strings.ToLower(stderrText), "wrong password") {
			kind = ErrKindWrongPassword
		}
	}
	return &ExtractError{
		Kind:    kind,
		Exit:    exit,
		Message: summarize(stderrText, 400),
	}
}

// summarize 取 stderr 末數行並截斷（記錄用，避免日誌膨脹）。
func summarize(text string, maxLen int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	start := len(lines) - 3
	if start < 0 {
		start = 0
	}
	summary := strings.TrimSpace(strings.Join(lines[start:], " | "))
	if len([]rune(summary)) > maxLen {
		summary = string([]rune(summary)[:maxLen]) + "…"
	}
	return summary
}

// combineSevenZipError 彙整 7z 失敗輸出：7z 25.x 常把 Missing volume、Unexpected end of archive
// 等實際錯誤寫在 stdout 而非 stderr；stderr 為空時從 stdout 篩出錯誤行避免冒號後空白。
func combineSevenZipError(stderrText, stdoutText string) string {
	if s := strings.TrimSpace(stderrText); s != "" {
		return s
	}
	var picked []string
	for _, raw := range strings.Split(stdoutText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.Contains(low, "error") ||
			strings.Contains(low, "missing volume") ||
			strings.Contains(low, "cannot open") ||
			strings.Contains(low, "can not open") ||
			strings.Contains(low, "wrong password") ||
			strings.Contains(low, "unexpected end") ||
			strings.Contains(low, "sub items errors") {
			picked = append(picked, line)
		}
	}
	if len(picked) > 0 {
		return strings.Join(picked, "\n")
	}
	return strings.TrimSpace(stdoutText)
}

// PostCheck 解壓後複查（架構 §7.6 第二層防護）：
// walk 輸出目錄確認無 symlink、無越界路徑，並統計實際檔案數與總位元組數。
// 大小必須以實際落盤量測：預檢只信壓縮檔宣告的尺寸，惡意包可宣告 0／負數繞過上限。
func PostCheck(root, base string) (count int, totalBytes int64, err error) {
	absBase, berr := filepath.Abs(base)
	if berr != nil {
		return 0, 0, fmt.Errorf("archive: 解析基準目錄失敗: %w", berr)
	}
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		absPath, perr := filepath.Abs(path)
		if perr != nil {
			return perr
		}
		rel, rerr := filepath.Rel(absBase, absPath)
		if rerr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return fmt.Errorf("archive: 解壓產物路徑越界 %q（安全防護）", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		// symlink 一律拒絕（防 CVE-2025-11001 型攻擊；7zz ≥25.00 已修復，雙保險）
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive: 解壓產物含 symlink %q（安全防護）", path)
		}
		if !d.IsDir() {
			count++
			totalBytes += info.Size()
		}
		return nil
	})
	if walkErr != nil {
		return 0, 0, fmt.Errorf("archive: 解壓後複查失敗: %w", walkErr)
	}
	return count, totalBytes, nil
}

// ClearDir 清空解壓產物目錄（重解壓前使用；失敗不靜默）。
func ClearDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("archive: 清空解壓目錄失敗: %w", err)
	}
	return os.MkdirAll(dir, 0o750)
}
