package telegram

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gotd/td/tg"
)

// MediaKind 為消息媒體類型（messages.media_type 欄位值域）。
type MediaKind string

const (
	MediaPhoto     MediaKind = "photo"
	MediaVideo     MediaKind = "video"
	MediaAnimation MediaKind = "animation" // Telegram GIF（實為 MP4/WebM，保存原始檔不做轉檔）
	MediaDocument  MediaKind = "document"
	MediaAudio     MediaKind = "audio"
	MediaVideoNote MediaKind = "video_note"
	MediaSticker   MediaKind = "sticker"
	MediaArchive   MediaKind = "archive" // 壓縮包「候選」；實際格式以下載後魔術字元驗證為準（架構 §7.6）
)

// Valid 檢查媒體類型是否為已知值。
func (k MediaKind) Valid() bool {
	switch k {
	case MediaPhoto, MediaVideo, MediaAnimation, MediaDocument,
		MediaAudio, MediaVideoNote, MediaSticker, MediaArchive:
		return true
	default:
		return false
	}
}

// MediaKindFromString 解析逗號分隔的媒體類型清單；出現未知值時回傳錯誤。
func MediaKindFromString(s string) ([]MediaKind, error) {
	var kinds []MediaKind
	for _, part := range strings.Split(s, ",") {
		kind := MediaKind(strings.TrimSpace(part))
		if kind == "" {
			continue
		}
		if !kind.Valid() {
			return nil, fmt.Errorf("未知媒體類型 %q（支援 photo,video,animation,document,audio,video_note,sticker,archive）", part)
		}
		kinds = append(kinds, kind)
	}
	return kinds, nil
}

// 壓縮包候選篩選條件（架構 v1.1 §7.6：副檔名 OR MIME 任一命中；副檔名清單由 archive.IsArchiveCandidateName 統一維護）。
var archiveMIMETypes = map[string]bool{
	"application/zip":              true,
	"application/x-7z-compressed":  true,
	"application/x-rar-compressed": true,
	"application/vnd.rar":          true,
	"application/gzip":             true,
	"application/x-gzip":           true,
	"application/x-bzip2":          true,
	"application/x-xz":             true,
	"application/zstd":             true,
	"application/x-tar":            true,
}

// MediaInfo 為從消息提取的媒體摘要。
// Location 僅於運行期使用（下載定位），絕不持久化（file_reference 有期限）。
type MediaInfo struct {
	Key      string // media_key：'doc:<document_id>' / 'photo:<photo_id>'（架構 v1.1：不使用 Bot API file_unique_id）
	Kind     MediaKind
	FileName string
	Size     int64
	MimeType string
	Location tg.InputFileLocationClass
}

// ExtractMedia 從消息提取媒體資訊；無媒體回傳 ok=false。
func ExtractMedia(msg *tg.Message) (MediaInfo, bool) {
	if msg == nil || msg.Media == nil {
		return MediaInfo{}, false
	}
	switch media := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		return extractPhoto(media)
	case *tg.MessageMediaDocument:
		return extractDocument(media)
	default:
		return MediaInfo{}, false
	}
}

// extractPhoto 解析照片：選擇最大解析度尺寸並構建下載位置。
func extractPhoto(media *tg.MessageMediaPhoto) (MediaInfo, bool) {
	photo, ok := media.Photo.(*tg.Photo)
	if !ok {
		// PhotoEmpty 等情況不可下載
		return MediaInfo{}, false
	}

	best, size := bestPhotoSize(photo)
	info := MediaInfo{
		Key:      fmt.Sprintf("photo:%d", photo.ID),
		Kind:     MediaPhoto,
		FileName: fmt.Sprintf("%d.jpg", photo.ID),
		Size:     int64(size),
		MimeType: "image/jpeg",
		Location: &tg.InputPhotoFileLocation{
			ID:            photo.ID,
			AccessHash:    photo.AccessHash,
			FileReference: photo.FileReference,
			ThumbSize:     best,
		},
	}
	// photo 無原生檔名；保持 <id>.jpg 語意
	return info, true
}

// bestPhotoSize 遍歷 Photo.Sizes，回傳最大解析度對應的 Type 字串與位元組大小。
// Progressive 型取其 Sizes 前綴最大值；Stripped/Path 等內聯型別一律跳過。
func bestPhotoSize(photo *tg.Photo) (string, int) {
	var (
		bestType string
		bestSize int
	)
	for _, sizeClass := range photo.Sizes {
		switch s := sizeClass.(type) {
		case *tg.PhotoSize:
			if s.Size > bestSize {
				bestSize = s.Size
				bestType = s.Type
			}
		case *tg.PhotoSizeProgressive:
			m := 0
			for _, v := range s.Sizes {
				if v > m {
					m = v
				}
			}
			if m > bestSize {
				bestSize = m
				bestType = s.Type
			}
		}
	}
	return bestType, bestSize
}

// extractDocument 解析文件類媒體：依 DocumentAttribute 判斷類型，
// 副檔名 / MIME 額外標記壓縮包「候選」（實際格式下載後驗證）。
func extractDocument(media *tg.MessageMediaDocument) (MediaInfo, bool) {
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return MediaInfo{}, false
	}

	var (
		fileName  string
		isAnim    bool
		isVideo   bool
		isRound   bool
		isVoice   bool
		isSticker bool
	)
	for _, attr := range doc.Attributes {
		switch a := attr.(type) {
		case *tg.DocumentAttributeFilename:
			fileName = a.FileName
		case *tg.DocumentAttributeAnimated:
			isAnim = true
		case *tg.DocumentAttributeVideo:
			isVideo = true
			isRound = a.RoundMessage
		case *tg.DocumentAttributeAudio:
			if a.Voice {
				isVoice = true
			}
		case *tg.DocumentAttributeSticker:
			isSticker = true
		}
	}

	kind := MediaDocument
	switch {
	case isAnim:
		// Telegram GIF 實為 MP4/WebM：保留原始檔，不做格式轉換
		kind = MediaAnimation
	case isRound:
		kind = MediaVideoNote
	case isVideo:
		kind = MediaVideo
	case isVoice:
		kind = MediaAudio
	case isSticker:
		kind = MediaSticker
	}

	if fileName == "" {
		fileName = fallbackDocumentName(doc, kind)
	}

	info := MediaInfo{
		Key:      fmt.Sprintf("doc:%d", doc.ID),
		Kind:     kind,
		FileName: fileName,
		Size:     doc.Size,
		MimeType: doc.MimeType,
		Location: doc.AsInputDocumentFileLocation(""),
	}

	// 壓縮包候選標記：副檔名 OR MIME 任一命中（不在此判定實際格式）
	if kind == MediaDocument && isArchiveCandidate(fileName, doc.MimeType) {
		info.Kind = MediaArchive
	}
	return info, true
}

// isArchiveCandidate 依副檔名與 MIME 判斷壓縮包候選（僅篩選用途；涵蓋 .7z.001/.zip.001/.r00/.z01 等分卷）。
func isArchiveCandidate(fileName, mimeType string) bool {
	if mimeType != "" && archiveMIMETypes[strings.ToLower(mimeType)] {
		return true
	}
	return archive.IsArchiveCandidateName(fileName)
}

// fallbackDocumentName 缺檔名屬性時的後備檔名。
func fallbackDocumentName(doc *tg.Document, kind MediaKind) string {
	base := fmt.Sprintf("%d", doc.ID)
	ext := ""
	switch {
	case strings.HasPrefix(doc.MimeType, "video/"):
		ext = ".mp4"
	case strings.HasPrefix(doc.MimeType, "audio/"):
		ext = ".mp3" // MIME 粒度粗；實際副檔名以保存時 mime 推斷可再細化
	case doc.MimeType == "image/webp":
		ext = ".webp"
	case kind == MediaSticker:
		ext = ".webp"
	default:
		ext = ".bin"
	}
	return base + ext
}

// SortInt64Asc 以升冪排序 int64 切片（fingerprint 規範化用）。
func SortInt64Asc(v []int64) {
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
}
