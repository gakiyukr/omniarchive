package external

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/archive"
)

const (
	defaultMediaFireBaseURL = "https://www.mediafire.com"
	mediaFireBrowserUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	mediaFireMaxFolderDepth = 10
	mediaFireMaxFolderFiles = 2000
)

// MediaFireOptions 控制 MediaFire 解析與下載行為（可供單元測試替換 HTTPClient 與位址）。
type MediaFireOptions struct {
	HTTPClient   *http.Client
	AllowPrivate bool
	APIBaseURL   string // 預設 https://www.mediafire.com
	ProxyURL     string // 選填：僅用於解析（或配合 ProxyDownload 用於下載），支援 http/https/socks5/socks5h
	// Engine 為下載引擎（chrome / auto / http），空值視為 http。解析階段僅在 Engine 非 http
	// 且 API 與抓頁面都失敗時，改以 Browser 取得檔名。
	Engine  string
	Browser BrowserSession // 選填：Engine 非 http 時供解析回退使用的瀏覽器工作階段
}

func (o MediaFireOptions) baseURL() string {
	if b := strings.TrimRight(strings.TrimSpace(o.APIBaseURL), "/"); b != "" {
		return b
	}
	return defaultMediaFireBaseURL
}

func (o MediaFireOptions) client(timeout time.Duration) (*http.Client, error) {
	if o.HTTPClient != nil {
		return o.HTTPClient, nil
	}
	return NewSafeHTTPClientWithProxy(timeout, o.AllowPrivate, o.ProxyURL, false, true)
}

// MediaFireFile 代表從 MediaFire 單檔或資料夾展開的單個可下載檔案。
type MediaFireFile struct {
	QuickKey string `json:"quick_key"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	PageURL  string `json:"page_url"`
	SubPath  string `json:"sub_path,omitempty"`
	Hash     string `json:"hash,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

// MediaFireResolveResult 為預覽展開 MediaFire 分享連結的結果。
type MediaFireResolveResult struct {
	Kind            string          `json:"kind"` // file | folder | mixed
	Title           string          `json:"title"`
	SuggestedFolder string          `json:"suggested_folder"`
	TotalSize       int64           `json:"total_size"`
	Items           []MediaFireFile `json:"items"`
}

// MediaFireDownloadRequest 描述單筆 MediaFire 檔案的即時解析與斷點續傳下載請求。
type MediaFireDownloadRequest struct {
	PageURL        string
	PartPath       string
	ProxyURL       string       // 選填：出口代理（http/https/socks5/socks5h），預設僅用於解析取得 download*.mediafire.com 直鏈
	ProxyDownload  bool         // false=拿到直鏈後轉本機直連下載（省代理流量）；true=解析與下載皆走代理
	HTTPClient     *http.Client // 測試用：覆寫解析頁客戶端
	DownloadClient *http.Client // 測試用：覆寫檔案直連下載客戶端
	AllowPrivate   bool
	OnProgress     func(done, total int64)
	// Engine 選擇下載引擎：chrome（一律以瀏覽器）、auto（先 HTTP，遇人機驗證等可解決的失敗才改瀏覽器）、
	// http（僅 HTTP）。空值視為 http。
	Engine string
	// ChromeMode 決定 chrome 引擎的作法：browser（由瀏覽器直接下載）或 hybrid（瀏覽器取得直鏈、
	// Cookie 與 UA 後交 HTTP 下載，被拒時再回退 browser）。空值視為 browser。
	ChromeMode string
	// Browser 為 chrome / auto 引擎使用的工作階段；未提供時一律退回 HTTP。
	Browser BrowserSession
	// OnStage 選填：引擎切換時回報階段說明，供任務事件顯示。
	OnStage func(stage string)
}

var (
	mfKeyRe         = regexp.MustCompile(`^[A-Za-z0-9]{8,24}$`)
	mfDirectHostRe  = regexp.MustCompile(`^download\d*\.mediafire\.com$`)
	mfURLInTextRe   = regexp.MustCompile(`https?://(?:(?:www\.|m\.|app\.|download\d*\.)?mediafire\.com)/[^\s<>"'\]\)]+`)
	mfAnchorTagRe   = regexp.MustCompile(`(?is)<a\b[^>]*\bid\s*=\s*(?:"downloadButton"|'downloadButton'|downloadButton\b)[^>]*>`)
	mfScrambledRe   = regexp.MustCompile(`(?i)\bdata-scrambled-url\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	mfHrefRe        = regexp.MustCompile(`(?i)\bhref\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	mfDirectCDNRe   = regexp.MustCompile(`https?://download\d*\.mediafire\.com/[^\s"'<>]+`)
	mfOGTitleRe     = regexp.MustCompile(`(?is)<meta\b[^>]*property\s*=\s*["']og:title["'][^>]*content\s*=\s*["']([^"']+)["']`)
	mfTitleTagRe    = regexp.MustCompile(`(?is)<title[^>]*>([^<]+)</title>`)
	mfDownloadBtnRe = regexp.MustCompile(`(?is)class\s*=\s*["'][^"']*dl-btn-label[^"']*["'][^>]*title\s*=\s*["']([^"']+)["']`)
)

// IsMediaFireURL 判斷字串是否為可辨識的 MediaFire 分享連結。
func IsMediaFireURL(rawURL string) bool {
	_, _, ok := ParseMediaFireURL(rawURL)
	return ok
}

// ParseMediaFireURL 解析 MediaFire 單檔或資料夾分享連結，回傳 (kind, keys, ok)。
// 支援格式：
//   - https://www.mediafire.com/file/<key>/<name>/file
//   - https://www.mediafire.com/file_premium/<key>/<name>/file
//   - https://www.mediafire.com/download/<key>
//   - https://www.mediafire.com/view/<key>
//   - https://www.mediafire.com/folder/<key1>[,<key2>]/<name>
//   - https://www.mediafire.com/?<key>（kind 回傳 "auto"，由解析器自動判別檔案或資料夾）
func ParseMediaFireURL(rawURL string) (string, []string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", nil, false
	}
	host := strings.ToLower(u.Hostname())
	if mfDirectHostRe.MatchString(host) && strings.Trim(u.Path, "/") != "" {
		return "direct", []string{u.String()}, true
	}
	if host != "mediafire.com" && host != "www.mediafire.com" && host != "m.mediafire.com" && host != "app.mediafire.com" {
		return "", nil, false
	}

	segs := make([]string, 0, 4)
	for _, s := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}

	extractKeys := func(raw string) []string {
		var out []string
		seen := make(map[string]bool)
		for _, part := range strings.Split(raw, ",") {
			k := strings.TrimSpace(part)
			if mfKeyRe.MatchString(k) && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		return out
	}

	if len(segs) >= 2 {
		switch strings.ToLower(segs[0]) {
		case "folder":
			if keys := extractKeys(segs[1]); len(keys) > 0 {
				return "folder", keys, true
			}
		case "file", "file_premium", "download", "view", "listen", "watch":
			if keys := extractKeys(segs[1]); len(keys) > 0 {
				return "file", keys, true
			}
		}
	}

	// 短連結：https://www.mediafire.com/?<quickkey> 或 /download.php?<quickkey>
	if len(segs) == 0 || strings.EqualFold(segs[0], "download.php") {
		rawQ := strings.TrimSpace(u.RawQuery)
		if rawQ != "" {
			if strings.Contains(rawQ, "=") {
				q := u.Query()
				for _, param := range []string{"quickkey", "quick_key", "folder_key", "dkey"} {
					if keys := extractKeys(q.Get(param)); len(keys) > 0 {
						if param == "folder_key" {
							return "folder", keys, true
						}
						return "auto", keys, true
					}
				}
			} else if keys := extractKeys(rawQ); len(keys) > 0 {
				return "auto", keys, true
			}
		}
	}

	return "", nil, false
}

// ExtractMediaFireURLs 從任意純文字（例如 Telegram 訊息正文）中提取並去重所有 MediaFire 分享連結。
func ExtractMediaFireURLs(text string) []string {
	matches := mfURLInTextRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	seen := make(map[string]bool)
	for _, m := range matches {
		clean := strings.TrimRight(m, ".,;:!?。，；：！？）】」』>")
		if !IsMediaFireURL(clean) || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}

// ResolveMediaFire 解析單條 MediaFire 分享連結（支援單檔與資料夾遞迴展開）。
func ResolveMediaFire(ctx context.Context, rawURL string, opt MediaFireOptions) (*MediaFireResolveResult, error) {
	return ResolveMediaFireMany(ctx, []string{rawURL}, opt)
}

// ResolveMediaFireMany 批次解析一條或多條 MediaFire 連結（可混合單檔與資料夾），合併並去重項目。
func ResolveMediaFireMany(ctx context.Context, rawURLs []string, opt MediaFireOptions) (*MediaFireResolveResult, error) {
	out := &MediaFireResolveResult{}
	seenKeys := make(map[string]bool)
	var kinds []string
	var firstTitle string

	addItem := func(it MediaFireFile) {
		if it.QuickKey != "" {
			if seenKeys[it.QuickKey] {
				return
			}
			seenKeys[it.QuickKey] = true
		}
		if it.FileName == "" {
			it.FileName = it.QuickKey
		}
		out.Items = append(out.Items, it)
		if it.Size > 0 {
			out.TotalSize += it.Size
		}
	}

	for _, raw := range rawURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		kind, keys, ok := ParseMediaFireURL(raw)
		if !ok {
			return nil, fmt.Errorf("external: 無效的 MediaFire 連結 %q", raw)
		}

		for _, key := range keys {
			switch kind {
			case "direct":
				// 已是瀏覽器手動取得的 download*.mediafire.com 真實直鏈，直接視為單檔項目
				fn := sanitizeDirectName(path.Base(raw))
				if u, perr := url.Parse(raw); perr == nil {
					if unesc, uerr := url.PathUnescape(path.Base(u.Path)); uerr == nil {
						if clean := sanitizeDirectName(unesc); clean != "" {
							fn = clean
						}
					}
				}
				if fn == "" {
					fn = "mediafire_download"
				}
				kinds = append(kinds, "file")
				if firstTitle == "" {
					firstTitle = trimExt(fn)
				}
				addItem(MediaFireFile{
					QuickKey: fn,
					FileName: fn,
					PageURL:  raw,
				})
			case "folder":
				title, files, err := resolveMediaFireFolder(ctx, key, opt)
				if err != nil {
					return nil, err
				}
				kinds = append(kinds, "folder")
				if firstTitle == "" && title != "" {
					firstTitle = title
				}
				for _, f := range files {
					addItem(f)
				}
			case "file":
				f, err := resolveMediaFireSingleFile(ctx, key, raw, opt)
				if err != nil {
					return nil, err
				}
				kinds = append(kinds, "file")
				if firstTitle == "" {
					firstTitle = trimExt(f.FileName)
				}
				addItem(f)
			case "auto":
				// 短連結先嘗試單檔 API，若查無檔案再自動退回資料夾 API
				if f, err := resolveMediaFireSingleFile(ctx, key, raw, opt); err == nil {
					kinds = append(kinds, "file")
					if firstTitle == "" {
						firstTitle = trimExt(f.FileName)
					}
					addItem(f)
					continue
				}
				title, files, ferr := resolveMediaFireFolder(ctx, key, opt)
				if ferr != nil {
					return nil, fmt.Errorf("external: 無法解析 MediaFire 短連結 %q（既非有效檔案也非公開資料夾）: %w", raw, ferr)
				}
				kinds = append(kinds, "folder")
				if firstTitle == "" && title != "" {
					firstTitle = title
				}
				for _, f := range files {
					addItem(f)
				}
			}
		}
	}

	if len(out.Items) == 0 {
		return nil, errors.New("external: MediaFire 連結中沒有可下載的檔案")
	}

	out.Kind = collapseKinds(kinds)
	out.Title = firstTitle
	if out.Title == "" {
		out.Title = fmt.Sprintf("mediafire-%d", len(out.Items))
	}
	out.SuggestedFolder = sanitizeDirectName(out.Title)
	if out.SuggestedFolder == "" {
		out.SuggestedFolder = "mediafire"
	}
	return out, nil
}

func collapseKinds(kinds []string) string {
	hasFile, hasFolder := false, false
	for _, k := range kinds {
		if k == "folder" {
			hasFolder = true
		} else {
			hasFile = true
		}
	}
	switch {
	case hasFile && hasFolder:
		return "mixed"
	case hasFolder:
		return "folder"
	default:
		return "file"
	}
}

func trimExt(name string) string {
	if stem := archive.TrimArchiveStem(name); stem != "" {
		return stem
	}
	ext := path.Ext(name)
	if ext == "" || ext == name {
		return name
	}
	return strings.TrimSuffix(name, ext)
}

func mediaFireGet(ctx context.Context, client *http.Client, targetURL string) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", mediaFireBrowserUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-TW,zh;q=0.9,en-US;q=0.8,en;q=0.7")
	req.Header.Set("Referer", defaultMediaFireBaseURL+"/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp, err
	}
	return body, resp, nil
}

func resolveMediaFireSingleFile(ctx context.Context, quickKey, rawURL string, opt MediaFireOptions) (MediaFireFile, error) {
	client, err := opt.client(20 * time.Second)
	if err != nil {
		return MediaFireFile{}, err
	}
	base := opt.baseURL()
	canonicalPage := fmt.Sprintf("%s/file/%s", base, url.PathEscape(quickKey))

	// 1. 優先透過 MediaFire 1.5 公開 JSON API 取得精準檔名與檔案大小
	apiURL := fmt.Sprintf("%s/api/1.5/file/get_info.php?quick_key=%s&response_format=json",
		base, url.QueryEscape(quickKey))
	if body, resp, err := mediaFireGet(ctx, client, apiURL); err == nil && resp.StatusCode == http.StatusOK {
		var wire struct {
			Response struct {
				Result   string `json:"result"`
				Message  string `json:"message"`
				FileInfo struct {
					QuickKey string `json:"quickkey"`
					FileName string `json:"filename"`
					Size     string `json:"size"`
					Hash     string `json:"hash"`
					MimeType string `json:"mimetype"`
					Links    struct {
						NormalDownload string `json:"normal_download"`
					} `json:"links"`
				} `json:"file_info"`
			} `json:"response"`
		}
		if json.Unmarshal(body, &wire) == nil && strings.EqualFold(wire.Response.Result, "Success") {
			fi := wire.Response.FileInfo
			sz, _ := strconv.ParseInt(strings.TrimSpace(fi.Size), 10, 64)
			name := sanitizeDirectName(fi.FileName)
			if name == "" {
				name = quickKey
			}
			page := canonicalPage
			if opt.APIBaseURL == "" && strings.HasPrefix(fi.Links.NormalDownload, "http") {
				page = fi.Links.NormalDownload
			}
			return MediaFireFile{
				QuickKey: quickKey,
				FileName: name,
				Size:     sz,
				PageURL:  page,
				Hash:     strings.TrimSpace(fi.Hash),
				MimeType: strings.TrimSpace(fi.MimeType),
			}, nil
		}
	}

	// 2. API 無法查詢時退回抓分享頁 HTML 驗證存在並擷取檔名
	pageToFetch := canonicalPage
	if opt.APIBaseURL == "" && strings.HasPrefix(rawURL, "http") {
		pageToFetch = rawURL
	}
	_, fileName, err := fetchAndParseMediaFirePage(ctx, client, pageToFetch, opt.AllowPrivate)
	if err != nil {
		// 3. 抓頁面失敗（多為人機驗證）且已啟用瀏覽器時，改以瀏覽器開啟分享頁取得檔名
		name, berr := resolveMediaFireNameViaBrowser(ctx, pageToFetch, opt)
		if berr != nil {
			return MediaFireFile{}, err
		}
		if name == "" {
			name = inferNameFromMediaFireURL(rawURL, quickKey)
		}
		return MediaFireFile{
			QuickKey: quickKey,
			FileName: name,
			PageURL:  canonicalPage,
		}, nil
	}
	if fileName == "" {
		fileName = inferNameFromMediaFireURL(rawURL, quickKey)
	}
	return MediaFireFile{
		QuickKey: quickKey,
		FileName: fileName,
		PageURL:  canonicalPage,
	}, nil
}

func inferNameFromMediaFireURL(rawURL, fallback string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fallback
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) >= 3 {
		// MediaFire 分享頁 URL 路徑慣用 '+' 代表空白（url.PathUnescape 不會轉譯 '+'），
		// 先還原為空白以與 MediaFire API 回傳檔名保持一致，避免同組分卷落盤檔名錯配。
		cand := strings.ReplaceAll(segs[2], "+", " ")
		if unesc, err := url.PathUnescape(cand); err == nil {
			cand = unesc
		}
		if clean := sanitizeDirectName(cand); clean != "" && clean != "file" {
			return clean
		}
	}
	return fallback
}

func resolveMediaFireFolder(ctx context.Context, folderKey string, opt MediaFireOptions) (string, []MediaFireFile, error) {
	client, err := opt.client(25 * time.Second)
	if err != nil {
		return "", nil, err
	}
	base := opt.baseURL()

	// 先查資料夾名稱
	folderName := folderKey
	infoURL := fmt.Sprintf("%s/api/1.5/folder/get_info.php?folder_key=%s&response_format=json",
		base, url.QueryEscape(folderKey))
	if body, resp, err := mediaFireGet(ctx, client, infoURL); err == nil && resp.StatusCode == http.StatusOK {
		var infoWire struct {
			Response struct {
				Result     string `json:"result"`
				FolderInfo struct {
					Name string `json:"name"`
				} `json:"folder_info"`
			} `json:"response"`
		}
		if json.Unmarshal(body, &infoWire) == nil && strings.EqualFold(infoWire.Response.Result, "Success") {
			if n := sanitizeDirectName(infoWire.Response.FolderInfo.Name); n != "" {
				folderName = n
			}
		}
	}

	var out []MediaFireFile
	visitedFolders := map[string]bool{folderKey: true}
	if err := walkMediaFireFolder(ctx, client, base, folderKey, "", 0, visitedFolders, &out, opt.APIBaseURL != ""); err != nil {
		return "", nil, err
	}
	return folderName, out, nil
}

func walkMediaFireFolder(
	ctx context.Context,
	client *http.Client,
	base, folderKey, subPrefix string,
	depth int,
	visited map[string]bool,
	out *[]MediaFireFile,
	overrideBase bool,
) error {
	if depth > mediaFireMaxFolderDepth {
		return nil
	}
	if len(*out) >= mediaFireMaxFolderFiles {
		return nil
	}

	// 1. 列出當前資料夾所有檔案（支援 chunk 分頁）
	for chunk := 1; chunk <= 20; chunk++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		apiURL := fmt.Sprintf("%s/api/1.5/folder/get_content.php?folder_key=%s&content_type=files&chunk=%d&chunk_size=1000&response_format=json",
			base, url.QueryEscape(folderKey), chunk)
		body, resp, err := mediaFireGet(ctx, client, apiURL)
		if err != nil {
			return fmt.Errorf("external: 查詢 MediaFire 資料夾失敗: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("external: MediaFire 資料夾 API 回應 HTTP %d", resp.StatusCode)
		}
		var wire struct {
			Response struct {
				Result        string `json:"result"`
				Message       string `json:"message"`
				FolderContent struct {
					MoreChunks string `json:"more_chunks"`
					Files      []struct {
						QuickKey string `json:"quickkey"`
						FileName string `json:"filename"`
						Size     string `json:"size"`
						Hash     string `json:"hash"`
						MimeType string `json:"mimetype"`
						Links    struct {
							NormalDownload string `json:"normal_download"`
						} `json:"links"`
					} `json:"files"`
				} `json:"folder_content"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			return fmt.Errorf("external: 解析 MediaFire 資料夾 JSON 失敗: %w", err)
		}
		if !strings.EqualFold(wire.Response.Result, "Success") {
			msg := strings.TrimSpace(wire.Response.Message)
			if msg == "" {
				msg = "資料夾不存在或非公開分享"
			}
			return fmt.Errorf("external: MediaFire 資料夾錯誤：%s", msg)
		}
		for _, f := range wire.Response.FolderContent.Files {
			if len(*out) >= mediaFireMaxFolderFiles {
				return nil
			}
			qk := strings.TrimSpace(f.QuickKey)
			if qk == "" {
				continue
			}
			sz, _ := strconv.ParseInt(strings.TrimSpace(f.Size), 10, 64)
			name := sanitizeDirectName(f.FileName)
			if name == "" {
				name = qk
			}
			pageURL := fmt.Sprintf("%s/file/%s", base, url.PathEscape(qk))
			if !overrideBase && strings.HasPrefix(f.Links.NormalDownload, "http") {
				pageURL = f.Links.NormalDownload
			}
			*out = append(*out, MediaFireFile{
				QuickKey: qk,
				FileName: name,
				Size:     sz,
				PageURL:  pageURL,
				SubPath:  subPrefix,
				Hash:     strings.TrimSpace(f.Hash),
				MimeType: strings.TrimSpace(f.MimeType),
			})
		}
		if !strings.EqualFold(strings.TrimSpace(wire.Response.FolderContent.MoreChunks), "yes") {
			break
		}
	}

	// 2. 遞迴列出子資料夾
	for chunk := 1; chunk <= 10; chunk++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		apiURL := fmt.Sprintf("%s/api/1.5/folder/get_content.php?folder_key=%s&content_type=folders&chunk=%d&chunk_size=1000&response_format=json",
			base, url.QueryEscape(folderKey), chunk)
		body, resp, err := mediaFireGet(ctx, client, apiURL)
		if err != nil || resp.StatusCode != http.StatusOK {
			break
		}
		var wire struct {
			Response struct {
				Result        string `json:"result"`
				FolderContent struct {
					MoreChunks string `json:"more_chunks"`
					Folders    []struct {
						FolderKey string `json:"folderkey"`
						Name      string `json:"name"`
					} `json:"folders"`
				} `json:"folder_content"`
			} `json:"response"`
		}
		if json.Unmarshal(body, &wire) != nil || !strings.EqualFold(wire.Response.Result, "Success") {
			break
		}
		for _, sub := range wire.Response.FolderContent.Folders {
			sk := strings.TrimSpace(sub.FolderKey)
			if sk == "" || visited[sk] {
				continue
			}
			visited[sk] = true
			seg := sanitizeDirectName(sub.Name)
			if seg == "" {
				seg = sk
			}
			nextPrefix := seg
			if subPrefix != "" {
				nextPrefix = subPrefix + "/" + seg
			}
			if err := walkMediaFireFolder(ctx, client, base, sk, nextPrefix, depth+1, visited, out, overrideBase); err != nil {
				return err
			}
		}
		if !strings.EqualFold(strings.TrimSpace(wire.Response.FolderContent.MoreChunks), "yes") {
			break
		}
	}
	return nil
}

// ResolveMediaFireDirectURL 在下載當下即時向 MediaFire 單檔頁提取最新鮮的直鏈（防止短期 Token 過期）。
// 同時支援新版 data-scrambled-url（Base64 解碼）與傳統 downloadButton href；若已為 download*.mediafire.com 直鏈則直接放行。
func ResolveMediaFireDirectURL(ctx context.Context, pageURL string, opt MediaFireOptions) (directURL string, fileName string, err error) {
	if !opt.AllowPrivate {
		if err := CheckSafePublicURL(pageURL); err != nil {
			return "", "", err
		}
	}
	if kind, _, ok := ParseMediaFireURL(pageURL); ok && kind == "direct" {
		fn := ""
		if u, perr := url.Parse(pageURL); perr == nil {
			if unesc, uerr := url.PathUnescape(path.Base(u.Path)); uerr == nil {
				fn = sanitizeDirectName(unesc)
			}
		}
		return pageURL, fn, nil
	}
	client, err := opt.client(25 * time.Second)
	if err != nil {
		return "", "", err
	}
	u, name, err := fetchAndParseMediaFirePage(ctx, client, pageURL, opt.AllowPrivate)
	if err != nil && strings.TrimSpace(opt.ProxyURL) != "" {
		return "", "", redactProxyError(err, opt.ProxyURL)
	}
	return u, name, err
}

func fetchAndParseMediaFirePage(ctx context.Context, client *http.Client, pageURL string, allowPrivate bool) (string, string, error) {
	body, resp, err := mediaFireGet(ctx, client, pageURL)
	if err != nil {
		return "", "", fmt.Errorf("external: 讀取 MediaFire 頁面失敗: %w", err)
	}
	if cfMit := strings.TrimSpace(resp.Header.Get("Cf-Mitigated")); strings.EqualFold(cfMit, "challenge") {
		return "", "", mediaFirePageFailure(true, "MediaFire 觸發 Cloudflare 人機驗證（cf-mitigated: challenge），請於「設定 → MediaFire」將下載引擎改為 Chrome，或配置出口代理並在新增任務時選擇「僅解析走代理」或「全程走代理」")
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return "", "", mediaFirePageFailure(false, "MediaFire 檔案不存在或已被分享者移除（HTTP 404）")
	case http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return "", "", mediaFirePageFailure(true, "MediaFire 暫時拒絕存取或觸發限流／人機驗證（HTTP %d）", resp.StatusCode)
	default:
		return "", "", mediaFirePageFailure(false, "MediaFire 頁面回應異常（HTTP %d）", resp.StatusCode)
	}

	pageHTML := string(body)
	directURL := extractMediaFireDirectURL(pageHTML)
	if directURL == "" {
		lower := strings.ToLower(pageHTML)
		if strings.Contains(lower, "cf-turnstile") ||
			strings.Contains(lower, "g-recaptcha") ||
			strings.Contains(lower, "h-captcha") ||
			strings.Contains(lower, "/cdn-cgi/challenge-platform") ||
			strings.Contains(lower, "just a moment...") {
			return "", "", mediaFirePageFailure(true, "MediaFire 觸發人機驗證（CAPTCHA／Cloudflare），無法自動提取直鏈")
		}
		if strings.Contains(lower, "dangerous file blocked") || strings.Contains(lower, "file has been removed") {
			return "", "", mediaFirePageFailure(false, "MediaFire 已封鎖或移除此檔案")
		}
		return "", "", mediaFirePageFailure(true, "無法在 MediaFire 頁面找到下載直鏈（頁面結構可能變更或連結已失效）")
	}

	if !allowPrivate {
		if err := CheckSafePublicURL(directURL); err != nil {
			return "", "", fmt.Errorf("external: MediaFire 直鏈未通過安全檢查: %w", err)
		}
	}
	fileName := extractMediaFireFileName(pageHTML)
	return directURL, fileName, nil
}

// extractMediaFireDirectURL 從 MediaFire 單檔頁 HTML 提取真實直鏈。
func extractMediaFireDirectURL(pageHTML string) string {
	// 1. 優先尋找 <a ... id="downloadButton" ...>
	if anchor := mfAnchorTagRe.FindString(pageHTML); anchor != "" {
		// 1a. 新版混淆屬性 data-scrambled-url（Base64 編碼直鏈）
		if m := mfScrambledRe.FindStringSubmatch(anchor); len(m) >= 3 {
			enc := m[1]
			if enc == "" {
				enc = m[2]
			}
			if decoded := decodeBase64URL(enc); decoded != "" {
				return decoded
			}
		}
		// 1b. 傳統 href 屬性
		if m := mfHrefRe.FindStringSubmatch(anchor); len(m) >= 3 {
			href := html.UnescapeString(strings.TrimSpace(firstNonEmpty(m[1], m[2])))
			if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
				return href
			}
		}
	}
	// 2. 退回搜尋頁內直接出現的 download*.mediafire.com 直鏈
	if direct := mfDirectCDNRe.FindString(pageHTML); direct != "" {
		return html.UnescapeString(direct)
	}
	return ""
}

func extractMediaFireFileName(pageHTML string) string {
	if m := mfDownloadBtnRe.FindStringSubmatch(pageHTML); len(m) == 2 {
		if clean := sanitizeDirectName(html.UnescapeString(m[1])); clean != "" {
			return clean
		}
	}
	if m := mfOGTitleRe.FindStringSubmatch(pageHTML); len(m) == 2 {
		if clean := sanitizeDirectName(html.UnescapeString(m[1])); clean != "" {
			return clean
		}
	}
	if m := mfTitleTagRe.FindStringSubmatch(pageHTML); len(m) == 2 {
		if clean := cleanMediaFireTitle(m[1]); clean != "" {
			return clean
		}
	}
	return ""
}

// cleanMediaFireTitle 把頁面標題（如「檔名 - MediaFire」）整理成可用的檔名；站名或空值回傳空字串。
func cleanMediaFireTitle(raw string) string {
	t := strings.TrimSpace(html.UnescapeString(raw))
	t = strings.TrimSuffix(t, " - MediaFire")
	clean := sanitizeDirectName(t)
	if clean == "" || strings.EqualFold(clean, "MediaFire") {
		return ""
	}
	return clean
}

func decodeBase64URL(encoded string) string {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return ""
	}
	for _, dec := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err := dec.DecodeString(encoded); err == nil {
			s := strings.TrimSpace(string(raw))
			if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
				return s
			}
		}
	}
	return ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// DownloadMediaFire 即時解析 MediaFire 單檔頁最新直鏈並下載，依 req.Engine 選擇作法：
//   - http（含空值）：解析直鏈後交 DownloadDirect 斷點續傳下載；
//   - chrome：以瀏覽器完成頁面，再依 ChromeMode 決定由瀏覽器或 HTTP 下載；
//   - auto：先走 http，遇人機驗證等瀏覽器可解決的失敗才改走 chrome。
//
// 未提供 Browser 時一律退回 http。當設定 ProxyURL 且 ProxyDownload=false（預設）時，僅解析頁面取得
// download*.mediafire.com 直鏈走代理，實際檔案本體強制切換為本機直連下載以節省代理流量；
// ProxyDownload=true 則解析與下載全程走代理。
func DownloadMediaFire(ctx context.Context, req MediaFireDownloadRequest) (*DirectResult, error) {
	switch NormalizeMediaFireEngine(req.Engine) {
	case MediaFireEngineChrome:
		if req.Browser != nil {
			return downloadMediaFireChrome(ctx, req)
		}
	case MediaFireEngineAuto:
		res, err := downloadMediaFireHTTP(ctx, req)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		if req.Browser == nil || !errors.Is(err, ErrMediaFireBrowserRecoverable) {
			return nil, err
		}
		reportMediaFireStage(req, "HTTP 無法取得直鏈，改以瀏覽器下載")
		res, berr := downloadMediaFireChrome(ctx, req)
		if berr != nil {
			return nil, fmt.Errorf("%v；改用瀏覽器亦失敗：%w", err, berr)
		}
		return res, nil
	}
	return downloadMediaFireHTTP(ctx, req)
}

// mediaFireDownloadClient 依代理設定建立檔案本體的下載客戶端；測試可以 DownloadClient 覆寫。
func mediaFireDownloadClient(req MediaFireDownloadRequest, proxyURL string) (*http.Client, error) {
	if req.DownloadClient != nil {
		return req.DownloadClient, nil
	}
	if proxyURL != "" && req.ProxyDownload {
		// 全程代理模式：檔案下載亦透過代理
		return NewSafeHTTPClientWithProxy(0, req.AllowPrivate, proxyURL, false, true)
	}
	if req.HTTPClient != nil && proxyURL == "" {
		// 測試未特別拆分時相容舊呼叫端
		return req.HTTPClient, nil
	}
	// 僅解析走代理或未設代理：下載檔案本體強制走本機直連（忽略環境代理，絕不消耗代理流量）
	return NewSafeHTTPClientWithProxy(0, req.AllowPrivate, "", proxyURL != "", false)
}

// downloadMediaFireHTTP 以純 HTTP 解析頁面取得直鏈並下載。
func downloadMediaFireHTTP(ctx context.Context, req MediaFireDownloadRequest) (*DirectResult, error) {
	proxyURL := strings.TrimSpace(req.ProxyURL)
	directURL, pageFileName, err := ResolveMediaFireDirectURL(ctx, req.PageURL, MediaFireOptions{
		HTTPClient:   req.HTTPClient,
		AllowPrivate: req.AllowPrivate,
		ProxyURL:     proxyURL,
	})
	if err != nil {
		return nil, err
	}

	dlClient, err := mediaFireDownloadClient(req, proxyURL)
	if err != nil {
		return nil, err
	}

	res, err := DownloadDirect(ctx, DirectRequest{
		URL:          directURL,
		PartPath:     req.PartPath,
		HTTPClient:   dlClient,
		AllowPrivate: req.AllowPrivate,
		RejectHTML:   true,
		Headers: map[string]string{
			"User-Agent": mediaFireBrowserUA,
			"Referer":    defaultMediaFireBaseURL + "/",
		},
		OnProgress: req.OnProgress,
	})
	if err != nil {
		msg := err.Error()
		if proxyURL != "" {
			msg = strings.ReplaceAll(msg, proxyURL, RedactProxyURL(proxyURL))
			if !req.ProxyDownload && (strings.Contains(msg, "HTTP 403") || strings.Contains(msg, "HTTP 410") || strings.Contains(msg, "HTML")) {
				msg += "（此 MediaFire 直鏈可能綁定解析來源 IP，建議重新建立任務並選擇『解析與下載全程走代理』）"
			}
		}
		return nil, errors.New(msg)
	}
	if (res.FileName == "" || res.FileName == "download") && pageFileName != "" {
		res.FileName = pageFileName
	}
	return res, nil
}
