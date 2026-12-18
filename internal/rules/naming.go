package rules

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// ConflictPolicy 定義同名檔案衝突時的處理策略。
const (
	ConflictRename    = "rename"    // 預設：自動加 _1、_2 序號保留雙方
	ConflictOverwrite = "overwrite" // 覆蓋既有同名檔案
	ConflictSkip      = "skip"      // 跳過已存在的同名檔案
)

// ValidConflictPolicy 檢查衝突策略值是否合法。
func ValidConflictPolicy(p string) bool {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", ConflictRename, ConflictOverwrite, ConflictSkip:
		return true
	default:
		return false
	}
}

// NamingVars 為檔名模板展開時可用的變數集合。
type NamingVars struct {
	Date      time.Time
	MessageID int64
	ChatID    int64
	OrigName  string
	Caption   string
}

// RenderFileName 依使用者自訂模板產生安全檔名（模板為空時回傳清洗後的原檔名）。
//
// 支援變數：
//   - {date}    : YYYYMMDD
//   - {time}    : HHMMSS
//   - {msg_id}  : 訊息 ID
//   - {chat_id} : 聊天 ID
//   - {orig}    : 原始完整檔名（含副檔名）
//   - {name}    : 原始主檔名（不含副檔名）
//   - {ext}     : 副檔名（含點，如 .mp4）
//   - {caption} : 訊息首行正文（安全清洗並截斷至 60 字元）
func RenderFileName(tmpl string, v NamingVars) string {
	orig := SanitizeSegment(filepath.Base(strings.TrimSpace(v.OrigName)))
	if orig == "" {
		orig = fmt.Sprintf("file_%d", v.MessageID)
	}
	ext := filepath.Ext(orig)
	base := strings.TrimSuffix(orig, ext)

	t := strings.TrimSpace(tmpl)
	if t == "" {
		return orig
	}

	ts := v.Date
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	caption := firstLineCaption(v.Caption, 60)
	if caption == "" {
		caption = base
	}

	replacer := strings.NewReplacer(
		"{date}", ts.Format("20060102"),
		"{time}", ts.Format("150405"),
		"{msg_id}", fmt.Sprint(v.MessageID),
		"{chat_id}", fmt.Sprint(v.ChatID),
		"{orig}", orig,
		"{name}", base,
		"{ext}", ext,
		"{caption}", caption,
	)
	out := SanitizeSegment(replacer.Replace(t))
	if out == "" {
		return orig
	}
	// 若模板未顯式含 {ext}/{orig} 且輸出尾端與原副檔名不同，補回原副檔名，
	// 避免正文含點號（如 "v1.2 更新"）被 filepath.Ext 誤判為已有副檔名而遺失 .mp4。
	hasExtToken := strings.Contains(t, "{ext}") || strings.Contains(t, "{orig}")
	if ext != "" && !hasExtToken && !strings.EqualFold(filepath.Ext(out), ext) {
		out += ext
	}
	return out
}

func firstLineCaption(text string, maxRunes int) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		text = text[:idx]
	}
	text = SanitizeSegment(text)
	runes := []rune(text)
	if len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes]))
	}
	return text
}

// SanitizeSegment 清洗單段檔名／資料夾名，阻擋路徑穿越與各作業系統非法字元。
func SanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	res := strings.Trim(b.String(), ". ")
	res = strings.ReplaceAll(res, "..", "_")
	return res
}
