// Package telegraph 解析 telegra.ph（Telegraph）頁面並收集其中的圖片。
//
// Telegraph 是 Telegram 的發布平台。頁面內容可經官方 API
// （api.telegra.ph/getPage/<path>?return_content=true）取得 JSON，其中
// 圖片節點為 {"tag":"img","attrs":{"src":"/file/xxx.jpg"}}，通常包在
// figure 節點內。本包只做「取得頁面 → 收集圖片 URL」，實際下載由
// tasks.Worker 以 HTTP 完成，因此不依賴 Telegram 帳號或 MTProto。
package telegraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
)

const (
	// Host 為 Telegraph 頁面主機（api 子網域用於取內容）。
	Host = "telegra.ph"
	// defaultAPIBase 為官方 getPage 端點前綴。
	defaultAPIBase = "https://api.telegra.ph/getPage/"
	// userAgent 避免部分 CDN 對空 UA 的封鎖。
	userAgent = "omniarchive/1.0 (telegraph image archiver)"
	// maxPageBytes 為頁面 JSON 上限，防止異常回應吃滿記憶體。
	maxPageBytes = 8 << 20
)

// ErrInvalidURL 表示輸入不是可解析的 telegra.ph 頁面連結。
var ErrInvalidURL = errors.New("不是有效的 telegra.ph 連結（格式如 https://telegra.ph/some-page-11-16）")

// ParsePath 從連結取出頁面 path。
// 接受 https://telegra.ph/<path>、telegra.ph/<path>、含 query 或結尾斜線的形式；
// 拒絕其他主機與多段路徑（telegra.ph 的頁面 path 只有一段）。
func ParsePath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrInvalidURL
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", ErrInvalidURL
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host != Host {
		return "", fmt.Errorf("%w：目前只支援 %s，收到 %q", ErrInvalidURL, Host, u.Host)
	}
	p := strings.Trim(u.Path, "/")
	if p == "" || strings.Contains(p, "/") {
		return "", ErrInvalidURL
	}
	return p, nil
}

// Node 為頁面內容節點（Telegraph 的 content 是節點樹）。
//
// 注意：children 的成員可能是節點物件，也可能是純文字字串
// （例如 {"tag":"p","children":["一段文字"]}），因此以自訂 UnmarshalJSON
// 處理混合型別——純字串會轉為 Text 欄位的葉節點。
type Node struct {
	Tag      string            `json:"tag"`
	Attrs    map[string]string `json:"attrs"`
	Text     string            `json:"-"`
	Children []Node            `json:"children"`
}

// UnmarshalJSON 解析節點，容許 children 內混合「節點物件」與「純文字」。
func (n *Node) UnmarshalJSON(data []byte) error {
	var raw struct {
		Tag      string            `json:"tag"`
		Attrs    map[string]string `json:"attrs"`
		Children []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	n.Tag = raw.Tag
	n.Attrs = raw.Attrs
	n.Text = ""
	n.Children = n.Children[:0]
	for _, child := range raw.Children {
		trimmed := bytes.TrimSpace(child)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return err
			}
			n.Children = append(n.Children, Node{Text: s})
			continue
		}
		var node Node
		if err := json.Unmarshal(trimmed, &node); err != nil {
			return err
		}
		n.Children = append(n.Children, node)
	}
	return nil
}

// Image 為頁面中的一張圖片。
type Image struct {
	URL      string `json:"url"`
	FileName string `json:"file_name"`
}

// Page 為解析後的頁面（含按出現順序去重後的圖片清單）。
type Page struct {
	Path        string  `json:"path"`
	URL         string  `json:"url"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Author      string  `json:"author_name"`
	Images      []Image `json:"images"`
}

// apiResponse 為 getPage 回應結構（只取需要的欄位）。
type apiResponse struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error"`
	Result struct {
		Path        string `json:"path"`
		URL         string `json:"url"`
		Title       string `json:"title"`
		Description string `json:"description"`
		AuthorName  string `json:"author_name"`
		Content     []Node `json:"content"`
	} `json:"result"`
}

// Client 存取 Telegraph 公開 API（無需登入）。
type Client struct {
	HTTP    *http.Client
	APIBase string
}

// NewClient 建立預設客戶端。
func NewClient() *Client {
	return &Client{
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		APIBase: defaultAPIBase,
	}
}

// GetPage 取得指定頁面並收集圖片。
func (c *Client) GetPage(ctx context.Context, pagePath string) (*Page, error) {
	if pagePath == "" {
		return nil, ErrInvalidURL
	}
	base := c.APIBase
	if base == "" {
		base = defaultAPIBase
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	endpoint := base + url.PathEscape(pagePath) + "?return_content=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("telegraph: 建立請求失敗: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegraph: 取得頁面失敗: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	if err != nil {
		return nil, fmt.Errorf("telegraph: 讀取頁面失敗: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegraph: 取得頁面失敗（HTTP %d）", resp.StatusCode)
	}

	var payload apiResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("telegraph: 回應格式無法解析: %w", err)
	}
	if !payload.OK {
		if payload.Error != "" {
			return nil, fmt.Errorf("telegraph: %s", payload.Error)
		}
		return nil, fmt.Errorf("telegraph: 頁面不存在或已刪除")
	}

	page := &Page{
		Path:        payload.Result.Path,
		URL:         payload.Result.URL,
		Title:       strings.TrimSpace(payload.Result.Title),
		Description: strings.TrimSpace(payload.Result.Description),
		Author:      strings.TrimSpace(payload.Result.AuthorName),
	}
	if page.Path == "" {
		page.Path = pagePath
	}
	if page.URL == "" {
		page.URL = "https://" + Host + "/" + page.Path
	}
	page.Images = ExtractImages(payload.Result.Content)
	return page, nil
}

// ExtractImages 遞迴走訪節點樹，按出現順序收集圖片（同一 URL 只保留一次）。
func ExtractImages(nodes []Node) []Image {
	seen := make(map[string]bool)
	out := make([]Image, 0, 8)

	var walk func(ns []Node)
	walk = func(ns []Node) {
		for _, n := range ns {
			if n.Tag == "img" {
				if src := absoluteImageURL(n.Attrs["src"]); src != "" && !seen[src] {
					seen[src] = true
					out = append(out, Image{URL: src, FileName: FileNameFromURL(src)})
				}
			}
			if len(n.Children) > 0 {
				walk(n.Children)
			}
		}
	}
	walk(nodes)
	return out
}

// allowedImageHosts 為 Telegraph 官方圖片站台白名單。
// Telegraph 頁面內容由第三方撰寫，img src 可能是任意 URL；若照單全收，
// Worker 會代攻擊者對內網發出請求（SSRF），或下載超大檔案塞爆磁碟。
var allowedImageHosts = []string{Host, "telegraph.org"}

// AllowedImageHost 判斷圖片 URL 是否為允許的 http(s) Telegraph 站台。
// 同時供 Worker 在下載前再次驗證（舊資料可能是在加上白名單前寫入的）。
func AllowedImageHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range allowedImageHosts {
		if host == allowed || strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}

// absoluteImageURL 把節點 src 正規化為絕對 URL，並拒絕非 Telegraph 站台。
func absoluteImageURL(src string) string {
	s := strings.TrimSpace(src)
	switch {
	case s == "":
		return ""
	case strings.HasPrefix(s, "data:"):
		return "" // 內嵌 base64，不當作檔案下載
	case strings.HasPrefix(s, "//"):
		s = "https:" + s
	case strings.HasPrefix(s, "/"):
		s = "https://" + Host + s
	case strings.HasPrefix(s, "http://"), strings.HasPrefix(s, "https://"):
		// 已是絕對 URL
	default:
		return ""
	}
	if !AllowedImageHost(s) {
		return ""
	}
	return s
}

// FileNameFromURL 由圖片 URL 推導檔名（去掉 query/編碼，缺檔名時回退 image）。
func FileNameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "image"
	}
	base := path.Base(u.Path)
	if base == "" || base == "." || base == "/" {
		return "image"
	}
	if decoded, derr := url.PathUnescape(base); derr == nil {
		base = decoded
	}
	return base
}

// MimeType 依副檔名推斷圖片 MIME（Telegraph 以 jpg/png/gif/webp 為主）。
func MimeType(fileName string) string {
	switch strings.ToLower(path.Ext(fileName)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".svg":
		return "image/svg+xml"
	default:
		return "image/jpeg"
	}
}

// SuggestFolder 由頁面標題（或 path）推導資料夾名，僅作為表單預填。
// 只保留安全字元，並限制長度，避免成為路徑或超出檔案系統上限。
func SuggestFolder(p *Page) string {
	if p == nil {
		return ""
	}
	name := sanitizeFolder(p.Title)
	if name == "" {
		name = sanitizeFolder(p.Path)
	}
	if len([]rune(name)) > 60 {
		name = string([]rune(name)[:60])
	}
	return strings.TrimRight(name, " .")
}

// sanitizeFolder 移除路徑分隔符與控制字元，把空白收斂為單個底線。
func sanitizeFolder(s string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		switch {
		case r == '/' || r == '\\' || r == ':':
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
		case r < 0x20 || r == 0x7f:
		case unicode.IsSpace(r):
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
		default:
			b.WriteRune(r)
			prevUnderscore = false
		}
	}
	return strings.Trim(strings.TrimSpace(b.String()), "_")
}
