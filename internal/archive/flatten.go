package archive

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FlattenDir 將解壓目錄內所有巢狀子資料夾下的常規檔案直接拉平搬移至 extractDir 根目錄，
// 並清除多餘的子資料夾與系統垃圾檔（如 __MACOSX、.DS_Store、Thumbs.db），
// 讓上傳或本機保存時所有檔案直接落在目標保存資料夾中，不產生壓縮包嵌套子目錄。
//
// 重名保護：若不同子資料夾中存在同名檔案（例如 part1/001.jpg 與 part2/001.jpg），
// 會優先以來源子目錄名作為前綴（part2_001.jpg），若仍衝突則附加遞增序號（_2、_3…），絕不覆蓋丟檔。
// 回傳扁平化後留存的常規檔案總數。
func FlattenDir(extractDir string) (int, error) {
	absRoot, err := filepath.Abs(extractDir)
	if err != nil {
		return 0, fmt.Errorf("archive: 解析解壓目錄失敗: %w", err)
	}

	type fileCandidate struct {
		absPath string
		relPath string // 相對於 absRoot 的斜線路徑
		base    string
		junk    bool
	}

	var all []fileCandidate
	realCount := 0
	err = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		junk := isArchiveJunkFile(slashRel, d.Name())
		if !junk {
			realCount++
		}
		all = append(all, fileCandidate{
			absPath: p,
			relPath: slashRel,
			base:    d.Name(),
			junk:    junk,
		})
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("archive: 掃描待扁平化目錄失敗: %w", err)
	}
	if len(all) == 0 {
		return 0, nil
	}

	// 確保處理順序穩定（頂層既有檔案先保留原名，子目錄檔案再按相對路徑排序搬移）
	sort.Slice(all, func(i, j int) bool {
		topI := !strings.Contains(all[i].relPath, "/")
		topJ := !strings.Contains(all[j].relPath, "/")
		if topI != topJ {
			return topI
		}
		return all[i].relPath < all[j].relPath
	})

	// 追蹤已佔用的根目錄檔名（小寫比對，兼容大小寫不敏感的雲端網盤如 PikPak / OneDrive）。
	// 根目錄已有大小寫重名（IMG.jpg 與 img.jpg）時，僅保留第一個、其餘改名避讓：
	// Linux 可共存，但上傳到大小寫不敏感的後端時會被合併，其中一個檔案靜默消失。
	used := make(map[string]bool, len(all))
	renamedRoot := make(map[string]bool) // 已被避讓改名的根目錄項目（以 relPath 識別）
	for _, f := range all {
		if f.junk && realCount > 0 {
			continue
		}
		if !strings.Contains(f.relPath, "/") {
			key := strings.ToLower(f.base)
			if used[key] {
				// 已有同（不分大小寫）檔名：改名避讓，確保雲端不會合併丟檔
				targetName := pickUniqueFlatName(f.relPath, f.base, used)
				targetPath := filepath.Join(absRoot, targetName)
				if err := os.Rename(f.absPath, targetPath); err != nil {
					return 0, fmt.Errorf("archive: 根目錄重名避讓 %q 失敗: %w", f.base, err)
				}
				used[strings.ToLower(targetName)] = true
				renamedRoot[f.relPath] = true
				continue
			}
			used[key] = true
		}
	}

	kept := len(renamedRoot) // 已避讓改名的根目錄項目同樣計入保留數
	for _, f := range all {
		// 若壓縮包內有實際內容檔，順手清理 macOS / Windows 系統垃圾檔
		if f.junk && realCount > 0 {
			_ = os.Remove(f.absPath)
			continue
		}
		// 已在根目錄者原地保留（避讓改名的已在上方處理）
		if !strings.Contains(f.relPath, "/") {
			if !renamedRoot[f.relPath] {
				kept++
			}
			continue
		}

		targetName := pickUniqueFlatName(f.relPath, f.base, used)
		targetPath := filepath.Join(absRoot, targetName)
		if err := os.Rename(f.absPath, targetPath); err != nil {
			return 0, fmt.Errorf("archive: 扁平化搬移 %q 失敗: %w", f.relPath, err)
		}
		used[strings.ToLower(targetName)] = true
		kept++
	}

	// 清理根目錄下所有已搬空的子目錄
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return kept, fmt.Errorf("archive: 讀取解壓根目錄失敗: %w", err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			if err := os.RemoveAll(filepath.Join(absRoot, ent.Name())); err != nil {
				return kept, fmt.Errorf("archive: 清理已搬空子目錄 %q 失敗: %w", ent.Name(), err)
			}
		}
	}
	return kept, nil
}

// isArchiveJunkFile 判斷是否為常見的壓縮包系統垃圾檔（macOS __MACOSX / ._* / .DS_Store、Windows Thumbs.db / desktop.ini）。
func isArchiveJunkFile(slashRel, base string) bool {
	lowerBase := strings.ToLower(base)
	if lowerBase == ".ds_store" || lowerBase == "thumbs.db" || lowerBase == "desktop.ini" || strings.HasPrefix(base, "._") {
		return true
	}
	for _, seg := range strings.Split(slashRel, "/") {
		if strings.EqualFold(seg, "__MACOSX") {
			return true
		}
	}
	return false
}

// pickUniqueFlatName 為待拉平至根目錄的檔案決定不衝突的目標檔名。
func pickUniqueFlatName(slashRel, base string, used map[string]bool) string {
	if !used[strings.ToLower(base)] {
		return base
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	// 優先取最靠近檔案的父子目錄名作為前綴（例如 part2/001.jpg → part2_001.jpg）
	dirPart := ""
	if idx := strings.LastIndex(slashRel, "/"); idx > 0 {
		parentSeg := slashRel[:idx]
		if slash := strings.LastIndex(parentSeg, "/"); slash >= 0 {
			parentSeg = parentSeg[slash+1:]
		}
		dirPart = sanitizeFlatPrefix(parentSeg)
	}
	if dirPart != "" {
		cand := dirPart + "_" + base
		if !used[strings.ToLower(cand)] {
			return cand
		}
		stem = dirPart + "_" + stem
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s_%d%s", stem, n, ext)
		if !used[strings.ToLower(cand)] {
			return cand
		}
	}
}

func sanitizeFlatPrefix(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			b.WriteRune('_')
		default:
			if r >= 0x20 {
				b.WriteRune(r)
			}
		}
	}
	return strings.Trim(b.String(), " ._")
}
