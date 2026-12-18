// Package metadata 建構與輸出標準化媒體元資料 Sidecar（.meta.json），
// 在歸檔媒體時保留來源訊息脈絡、#標籤、原帖連結與檔案技術屬性。
package metadata

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// SchemaVersion 為 .meta.json 結構版本號。
const SchemaVersion = 1

// SidecarSuffix 為伴隨元資料檔的副檔名。
const SidecarSuffix = ".meta.json"

type ChatInfo struct {
	PeerType string `json:"peer_type,omitempty"`
	PeerID   int64  `json:"peer_id,omitempty"`
	Title    string `json:"title,omitempty"`
	Username string `json:"username,omitempty"`
}

type MessageInfo struct {
	ID           int64    `json:"id,omitempty"`
	Date         string   `json:"date,omitempty"`
	Chat         ChatInfo `json:"chat,omitempty"`
	Text         string   `json:"text,omitempty"`
	MediaGroupID string   `json:"media_group_id,omitempty"`
	Link         string   `json:"link,omitempty"`
	SourceURL    string   `json:"source_url,omitempty"`
}

type FileInfo struct {
	Name         string `json:"name,omitempty"`
	OriginalName string `json:"original_name,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	Size         int64  `json:"size,omitempty"`
	ContentHash  string `json:"content_hash,omitempty"`
	MediaKey     string `json:"media_key,omitempty"`
}

// FileMetadata 為單一歸檔媒體的標準化元資料。
type FileMetadata struct {
	Version    int         `json:"version"`
	ArchivedAt string      `json:"archived_at"`
	Message    MessageInfo `json:"message"`
	File       FileInfo    `json:"file"`
	Tags       []string    `json:"tags,omitempty"`
}

// hashtagRe 支援中英文、數字與底線的 Telegram #標籤 提取。
var hashtagRe = regexp.MustCompile(`#([\p{L}\p{N}_]{1,64})`)

// ExtractHashtags 從訊息正文提取不重複的 #標籤 清單（保留出現順序）。
func ExtractHashtags(text string) []string {
	matches := hashtagRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	tags := make([]string, 0, len(matches))
	for _, m := range matches {
		t := m[1]
		if !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	return tags
}

// BuildLink 組合 Telegram 原帖連結（公開頻道用 username，私有頻道用 /c/<id>/<msg>）。
func BuildLink(peerType string, peerID int64, username string, messageID int64) string {
	if messageID <= 0 {
		return ""
	}
	if u := strings.TrimPrefix(strings.TrimSpace(username), "@"); u != "" {
		return fmt.Sprintf("https://t.me/%s/%d", u, messageID)
	}
	if peerType == "channel" && peerID > 0 {
		return fmt.Sprintf("https://t.me/c/%d/%d", peerID, messageID)
	}
	return ""
}

// Normalize 補齊版本號、歸檔時間與自動提取的標籤，回傳序列化 JSON。
func (m FileMetadata) Marshal() ([]byte, error) {
	if m.Version == 0 {
		m.Version = SchemaVersion
	}
	if m.ArchivedAt == "" {
		m.ArchivedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if len(m.Tags) == 0 && m.Message.Text != "" {
		m.Tags = ExtractHashtags(m.Message.Text)
	}
	return json.MarshalIndent(m, "", "  ")
}

// WriteSidecar 在媒體檔同目錄寫入 `<filePath>.meta.json`（權限 0600）。
func WriteSidecar(filePath string, meta FileMetadata) (string, error) {
	data, err := meta.Marshal()
	if err != nil {
		return "", err
	}
	sidecarPath := filePath + SidecarSuffix
	if err := os.WriteFile(sidecarPath, append(data, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("metadata: 寫入 sidecar 失敗: %w", err)
	}
	return sidecarPath, nil
}
