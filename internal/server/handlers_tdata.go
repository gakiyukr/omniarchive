package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/telegram"
)

// tdata 上傳限制。
const (
	tdataMaxZipBytes   = 64 << 20 // 64 MiB（tdata 的 session 相關檔案極小；zip 含媒體快取也不應超過）
	tdataMaxFiles      = 2000
	tdataMaxEntryBytes = 64 << 20
	tdataMaxTotalBytes = 64 << 20
)

// handleTelegramTDDataUpload 上傳 Telegram Desktop 的 tdata 目錄（zip），
// 解析授權 session 並驗證有效性，成功即完成登入（無需 SMS/QR）。
//
// multipart 欄位：file（.zip）、passcode（可選；Telegram Desktop 本地密碼）。
func (s *Server) handleTelegramTDDataUpload(w http.ResponseWriter, r *http.Request) {
	// 提前硬限：超過 64MiB 立即斷連（避免慢隧道上白傳數百 MB）
	r.Body = http.MaxBytesReader(w, r.Body, tdataMaxZipBytes+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusBadRequest, "TOO_LARGE",
				fmt.Sprintf("上傳超過 %d MiB 上限；tdata 匯入僅需 key_datas 與 datas 兩個檔案（詳見說明）", tdataMaxZipBytes>>20))
			return
		}
		writeError(w, http.StatusBadRequest, "INVALID", "上傳格式錯誤（需 multipart：file=zip）")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少上傳檔案欄位 file")
		return
	}
	defer file.Close()
	if header.Size > tdataMaxZipBytes {
		writeError(w, http.StatusBadRequest, "INVALID", "檔案過大（上限 64 MiB；tdata 壓縮時請排除媒體快取目錄）")
		return
	}
	passcode := r.FormValue("passcode")

	// ── 安全解壓到臨時目錄（ZipSlip 防護 + 大小/數量限額）──
	tmpRoot, err := os.MkdirTemp(s.cfg.Paths.Temp, "tdata-import-")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "建立臨時目錄失敗")
		return
	}
	defer os.RemoveAll(tmpRoot)

	if err := extractZipLimited(file, tmpRoot); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	// ── 定位 tdata 根（含 key_datas 檔案的目錄）──
	root, err := findTDDataRoot(tmpRoot)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	// ── 解析 tdata → 全部已授權賬號 ──
	datas, err := telegram.ImportTDataAll(root, []byte(passcode))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	// ── 逐賬號建卡 + 全新連線驗證授權 + 回填顯示資訊 ──
	// 驗證與建卡用獨立逾時：避免慢隧道下請求取消中斷落卡。
	impCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	type importedAccount struct {
		ID       int64  `json:"id"`
		UserID   int64  `json:"user_id"`
		Name     string `json:"name"`
		Username string `json:"username"`
		Verified bool   `json:"verified"`
		Error    string `json:"error,omitempty"`
	}
	imported := make([]importedAccount, 0, len(datas))
	verifiedCount := 0
	for _, data := range datas {
		item := importedAccount{UserID: data.UserID}
		acc, cerr := s.accounts.Create(impCtx, service.CreateAccountParams{Data: data})
		if cerr != nil {
			item.Error = cerr.Error()
			imported = append(imported, item)
			continue
		}
		item.ID = acc.ID
		mgr, merr := s.accounts.ManagerByID(impCtx, acc.ID)
		if merr != nil {
			_ = s.accounts.RemoveLocal(impCtx, acc.ID)
			item.ID = 0
			item.Error = merr.Error()
			imported = append(imported, item)
			continue
		}
		user, verr := mgr.VerifySession(impCtx)
		if verr != nil {
			_ = s.accounts.RemoveLocal(impCtx, acc.ID)
			item.ID = 0
			item.Error = "驗證失敗（session 可能已失效）：" + verr.Error()
			imported = append(imported, item)
			continue
		}
		name := telegram.UserDisplayName(user)
		item.UserID = user.ID
		item.Name = name
		item.Username = user.Username
		item.Verified = true
		verifiedCount++
		if perr := s.accounts.UpdateProfile(impCtx, acc.ID, user.ID, name, user.Username); perr != nil {
			s.log.Warn("回填賬號資訊失敗", "account_id", acc.ID, "error", perr)
		}
		imported = append(imported, item)
	}
	s.log.Info("tdata 匯入完成", "accounts", len(imported), "verified", verifiedCount)
	if verifiedCount == 0 {
		writeError(w, http.StatusBadRequest, "VERIFY_FAILED",
			"tdata 匯入後全部賬號驗證失敗（session 可能已失效）")
		return
	}

	writeJSON(w, map[string]any{
		"ok":       true,
		"accounts": imported,
		"verified": verifiedCount,
	})
}

// extractZipLimited 安全解壓 zip：逐條目驗證路徑（ZipSlip）與大小/數量限額。
func extractZipLimited(src io.ReaderAt, dest string) error {
	zr, err := zip.NewReader(src, fileSizeOf(src))
	if err != nil {
		return fmt.Errorf("無法讀取 zip：%w", err)
	}
	if len(zr.File) > tdataMaxFiles {
		return fmt.Errorf("zip 檔案數過多（%d > %d）", len(zr.File), tdataMaxFiles)
	}

	var totalWritten int64
	for _, zf := range zr.File {
		// 路徑安全：以 POSIX path.Clean 配合 fs.ValidPath，避免 Windows filepath.Clean 產生反斜線誤判
		name := strings.ReplaceAll(zf.Name, "\\", "/")
		clean := path.Clean(name)
		if !fs.ValidPath(clean) || strings.HasPrefix(clean, "../") ||
			strings.HasPrefix(clean, "/") || filepath.IsAbs(clean) {
			return fmt.Errorf("zip 含不安全路徑 %q（Zip Slip 防護）", zf.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(clean))
		if !strings.HasPrefix(target, filepath.Clean(dest)+string(os.PathSeparator)) &&
			target != filepath.Clean(dest) {
			return fmt.Errorf("zip 含不安全路徑 %q（Zip Slip 防護）", zf.Name)
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
			continue
		}
		if zf.UncompressedSize64 > tdataMaxEntryBytes {
			return fmt.Errorf("zip 條目 %q 過大", zf.Name)
		}
		remaining := tdataMaxTotalBytes - totalWritten
		if remaining <= 0 || zf.UncompressedSize64 > uint64(remaining) {
			return fmt.Errorf("zip 解壓總大小超過上限（>%d MiB）", tdataMaxTotalBytes>>20)
		}
		limit := int64(tdataMaxEntryBytes)
		if remaining < limit {
			limit = remaining
		}

		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("zip 條目開啟失敗: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			rc.Close()
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			rc.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
		out.Close()
		rc.Close()
		if copyErr != nil {
			return fmt.Errorf("zip 條目寫入失敗: %w", copyErr)
		}
		if n > limit {
			return fmt.Errorf("zip 解壓實際大小超過上限（條目 %q）", zf.Name)
		}
		totalWritten += n
	}
	return nil
}

// fileSizeOf 取 ReaderAt 的總長度（zip.NewReader 需要）。
//
// multipart.File 以 io.Seeker 取大小（Seek(0, End)）：
// 小檔是 SectionReader 包裝（非 *os.File），且 Go 1.24+ 的 Stat()
// 返回型別為 FileHeaderFileInfo，介面斷言 fs.FileInfo 簽名不匹配——
// 導致靜默回退、長度取 0，zip.NewReader 必然 ErrFormat。
// ReadAt 語意不受 Seek 影響，仍先記錄並還原偏移。
func fileSizeOf(src io.ReaderAt) int64 {
	if sk, ok := src.(io.Seeker); ok {
		if cur, err := sk.Seek(0, io.SeekCurrent); err == nil {
			if size, err := sk.Seek(0, io.SeekEnd); err == nil {
				_, _ = sk.Seek(cur, io.SeekStart)
				return size
			}
			_, _ = sk.Seek(cur, io.SeekStart)
		}
	}
	if f, ok := src.(*os.File); ok {
		if st, err := f.Stat(); err == nil {
			return st.Size()
		}
	}
	return 0
}

// findTDDataRoot 在解壓結果中定位 tdata 根目錄（含 key_datas 檔案的目錄）。
// 容忍用戶上傳 zip 的頂層差異（zip 根即 tdata / 或含一層 tdata/ 目錄）。
func findTDDataRoot(base string) (string, error) {
	var found string
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && (d.Name() == "key_datas" || strings.HasPrefix(d.Name(), "key_")) {
			found = filepath.Dir(path)
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", errors.New("上傳內容中找不到 tdata（需含 key_datas 的 Telegram Desktop tdata 目錄壓縮檔）")
	}
	return found, nil
}
