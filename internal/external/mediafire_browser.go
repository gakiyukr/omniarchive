package external

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// MediaFire 下載引擎與瀏覽器下載方式的設定值。
const (
	MediaFireEngineHTTP   = "http"
	MediaFireEngineChrome = "chrome"
	MediaFireEngineAuto   = "auto"

	MediaFireChromeModeBrowser = "browser"
	MediaFireChromeModeHybrid  = "hybrid"

	// mediaFireReadySelector 為 MediaFire 單檔頁出現即代表可下載的元素。
	mediaFireReadySelector = "#downloadButton"
)

var (
	// ErrMediaFireBrowserRecoverable 標示「改用瀏覽器可能成功」的頁面解析錯誤：人機驗證、限流、頁面找不到直鏈。
	// 僅供 errors.Is 判斷，實際訊息由 mediaFirePageError 提供。
	ErrMediaFireBrowserRecoverable = errors.New("external: MediaFire 頁面需以瀏覽器完成")
	// ErrMediaFireDirectRejected 標示瀏覽器取得的直鏈仍拒絕 HTTP 下載（401／403／406／429 或回傳 HTML 驗證頁）。
	ErrMediaFireDirectRejected = errors.New("external: MediaFire 直鏈拒絕 HTTP 下載")

	// mfDirectRejectRe 對應 DownloadDirect 對非 2xx 回應的錯誤格式。
	mfDirectRejectRe = regexp.MustCompile(`^external: HTTP (401|403|406|429)\b`)
)

// NormalizeMediaFireEngine 回傳正規化後的引擎名稱；空值或無法辨識的值回傳空字串，呼叫端視為 http。
func NormalizeMediaFireEngine(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case MediaFireEngineHTTP:
		return MediaFireEngineHTTP
	case MediaFireEngineChrome:
		return MediaFireEngineChrome
	case MediaFireEngineAuto:
		return MediaFireEngineAuto
	}
	return ""
}

// NormalizeMediaFireChromeMode 回傳正規化後的瀏覽器下載方式；空值或無法辨識的值回傳 browser。
func NormalizeMediaFireChromeMode(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), MediaFireChromeModeHybrid) {
		return MediaFireChromeModeHybrid
	}
	return MediaFireChromeModeBrowser
}

// 頁面就緒逾時的允許範圍（秒）與預設值；設定頁的驗證與各執行入口共用同一組數字。
const (
	MediaFireMinReadyTimeoutSec     = 10
	MediaFireMaxReadyTimeoutSec     = 600
	MediaFireDefaultReadyTimeoutSec = 90

	// MediaFireBrowserStartupGrace 為要求啟動瀏覽器的請求額外保留的時間：
	// Chrome 的啟動與等待全域名額都計入請求逾時，不能只算頁面就緒的時限。
	MediaFireBrowserStartupGrace = 45 * time.Second
)

// MediaFireBrowserSettings 為 MediaFire 以瀏覽器下載的執行期設定，
// 由設定頁的 mediafire.engine / chrome_mode / chrome_path / browser_timeout_sec /
// chrome_headless 彙整而來。
type MediaFireBrowserSettings struct {
	Engine       string        // 下載引擎：chrome / auto / http
	ChromeMode   string        // chrome 引擎的作法：browser / hybrid
	ExecPath     string        // Chrome 執行檔；空值自動偵測
	ReadyTimeout time.Duration // 頁面就緒的等待上限
	Headless     bool          // 以無頭模式啟動 Chrome；false 時自動拉起 Xvfb 走有頭模式
}

// ParseMediaFireBrowserSettings 正規化設定值：無法辨識的引擎與方式採用預設的 chrome / browser，
// 就緒逾時夾在允許範圍內，timeoutSec 未設定（<= 0）時為預設值。headless 僅接受字串 "true"。
func ParseMediaFireBrowserSettings(engine, chromeMode, execPath string, timeoutSec int, headless string) MediaFireBrowserSettings {
	ready := timeoutSec
	if ready <= 0 {
		ready = MediaFireDefaultReadyTimeoutSec
	}
	return MediaFireBrowserSettings{
		Engine:       firstNonEmpty(NormalizeMediaFireEngine(engine), MediaFireEngineChrome),
		ChromeMode:   NormalizeMediaFireChromeMode(chromeMode),
		ExecPath:     strings.TrimSpace(execPath),
		ReadyTimeout: time.Duration(min(max(ready, MediaFireMinReadyTimeoutSec), MediaFireMaxReadyTimeoutSec)) * time.Second,
		Headless:     strings.EqualFold(strings.TrimSpace(headless), "true"),
	}
}

// UsesBrowser 回報這組設定是否會用到瀏覽器。
func (s MediaFireBrowserSettings) UsesBrowser() bool {
	return s.Engine != MediaFireEngineHTTP
}

// BrowserOptions 衍生瀏覽器工作階段的啟動選項。
func (s MediaFireBrowserSettings) BrowserOptions(proxyURL, dataDir string) BrowserOptions {
	return BrowserOptions{
		ExecPath:     s.ExecPath,
		ProxyURL:     proxyURL,
		DataDir:      dataDir,
		ReadyTimeout: s.ReadyTimeout,
		Headless:     s.Headless,
	}
}

// NewBrowser 依設定建立惰性工作階段（首次使用才啟動 Chrome）；引擎為 http 時回傳 nil。
// 呼叫方應以 *LazyBrowserSession 保存結果，並只在非 nil 時轉成 BrowserSession：
// nil 指標一旦轉成介面就不再是 nil。
func (s MediaFireBrowserSettings) NewBrowser(proxyURL, dataDir string) *LazyBrowserSession {
	if !s.UsesBrowser() {
		return nil
	}
	return NewLazyBrowserSession(s.BrowserOptions(proxyURL, dataDir))
}

// ResolveTimeout 回傳 MediaFire 解析請求的總逾時：會用到瀏覽器時，
// 需容納 Chrome 啟動、等待全域名額與頁面就緒。
func (s MediaFireBrowserSettings) ResolveTimeout(httpTimeout time.Duration) time.Duration {
	if !s.UsesBrowser() {
		return httpTimeout
	}
	base := httpTimeout
	if s.ReadyTimeout > base {
		base = s.ReadyTimeout
	}
	return base + MediaFireBrowserStartupGrace
}

// mediaFirePageError 為 MediaFire 頁面解析錯誤；recoverable 供 errors.Is 判斷是否值得改用瀏覽器。
type mediaFirePageError struct {
	msg         string
	recoverable bool
}

func (e *mediaFirePageError) Error() string {
	return "external: " + e.msg
}

// Is 讓可恢復的錯誤被 errors.Is(err, ErrMediaFireBrowserRecoverable) 命中。
func (e *mediaFirePageError) Is(target error) bool {
	return target == ErrMediaFireBrowserRecoverable && e.recoverable
}

func mediaFirePageFailure(recoverable bool, format string, args ...any) error {
	return &mediaFirePageError{msg: fmt.Sprintf(format, args...), recoverable: recoverable}
}

// redactedError 以遮蔽代理帳密後的訊息呈現錯誤，同時保留原始錯誤供 errors.Is / errors.As 判斷。
type redactedError struct {
	err error
	msg string
}

func (e *redactedError) Error() string {
	return e.msg
}

func (e *redactedError) Unwrap() error {
	return e.err
}

// redactProxyError 把錯誤訊息中出現的代理 URL 換成遮蔽後的形式；訊息未改變時回傳原錯誤。
func redactProxyError(err error, proxyURL string) error {
	if err == nil || proxyURL == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), proxyURL, RedactProxyURL(proxyURL))
	if msg == err.Error() {
		return err
	}
	return &redactedError{err: err, msg: msg}
}

func reportMediaFireStage(req MediaFireDownloadRequest, stage string) {
	if req.OnStage != nil {
		req.OnStage(stage)
	}
}

// mediaFireChallengeReporter 把瀏覽器的自動點擊挑戰轉成任務事件，讓日誌看得出
// 任務在哪個檔案上被人機驗證攔下、自動點擊了幾次。
func mediaFireChallengeReporter(req MediaFireDownloadRequest) func(attempt int) {
	if req.OnStage == nil {
		return nil
	}
	return func(attempt int) {
		reportMediaFireStage(req, fmt.Sprintf("偵測到人機驗證，自動點擊核取方塊（第 %d 次）", attempt))
	}
}

// mediaFirePageScript 從單檔頁讀取下載按鈕的屬性與檔名來源；按鈕不存在時回傳 null。
// 取值規則與 HTML 版一致：直鏈優先取 Base64 混淆屬性，其次傳統 href。
const mediaFirePageScript = `(() => {
	const btn = document.querySelector('#downloadButton');
	if (!btn) return null;
	const label = document.querySelector('.dl-btn-label');
	const og = document.querySelector('meta[property="og:title"]');
	return {
		scrambled: btn.getAttribute('data-scrambled-url') || '',
		href: btn.getAttribute('href') || '',
		labelTitle: label ? (label.getAttribute('title') || '') : '',
		ogTitle: og ? (og.getAttribute('content') || '') : '',
		title: document.title || ''
	};
})()`

type mediaFirePageInfo struct {
	Scrambled  string `json:"scrambled"`
	Href       string `json:"href"`
	LabelTitle string `json:"labelTitle"`
	OGTitle    string `json:"ogTitle"`
	Title      string `json:"title"`

	// 以下兩欄來自分頁而非腳本結果：Cookie 僅能在分頁關閉前取得。
	Cookie    string `json:"-"`
	UserAgent string `json:"-"`
}

func (i mediaFirePageInfo) directURL() string {
	if decoded := decodeBase64URL(i.Scrambled); decoded != "" {
		return decoded
	}
	if strings.HasPrefix(i.Href, "http://") || strings.HasPrefix(i.Href, "https://") {
		return strings.TrimSpace(i.Href)
	}
	return ""
}

// fileName 依按鈕標題、Open Graph 標題、頁面標題的順序取檔名。
func (i mediaFirePageInfo) fileName() string {
	for _, cand := range []string{i.LabelTitle, i.OGTitle, i.Title} {
		if name := cleanMediaFireTitle(cand); name != "" {
			return name
		}
	}
	return ""
}

// downloadMediaFireChrome 以瀏覽器完成 MediaFire 頁面並下載。
// hybrid 作法先取得直鏈交 HTTP 下載；直鏈拒絕 HTTP 用戶端時自動改由瀏覽器直接下載。
func downloadMediaFireChrome(ctx context.Context, req MediaFireDownloadRequest) (*DirectResult, error) {
	kind, _, _ := ParseMediaFireURL(req.PageURL)
	if NormalizeMediaFireChromeMode(req.ChromeMode) == MediaFireChromeModeHybrid {
		if kind == "direct" {
			// 已是直鏈，沒有頁面可解析，HTTP 路徑即為全程
			return downloadMediaFireHTTP(ctx, req)
		}
		res, err := downloadMediaFireHybrid(ctx, req, req.Browser)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !errors.Is(err, ErrMediaFireDirectRejected) {
			return nil, err
		}
		reportMediaFireStage(req, "直鏈拒絕 HTTP 下載，改由瀏覽器直接下載")
	}
	return downloadMediaFireBrowser(ctx, req, req.Browser)
}

// downloadMediaFireHybrid 以瀏覽器開啟頁面取得直鏈、Cookie 與 User-Agent，再交 HTTP 下載。
// MediaFire 的直鏈會驗證請求是否來自先前開啟頁面的同一個用戶端，缺少 Cookie 或 UA 即回 403。
func downloadMediaFireHybrid(ctx context.Context, req MediaFireDownloadRequest, sess BrowserSession) (*DirectResult, error) {
	if !req.AllowPrivate {
		if err := CheckSafePublicURL(req.PageURL); err != nil {
			return nil, err
		}
	}
	reportMediaFireStage(req, "以瀏覽器開啟頁面取得直鏈")
	var info mediaFirePageInfo
	err := sess.WithPage(ctx, req.PageURL, WithPageOptions{
		ReadySelector: mediaFireReadySelector,
		OnChallenge:   mediaFireChallengeReporter(req),
	}, func(p *BrowserPage) error {
		if err := p.EvalJSON(ctx, mediaFirePageScript, &info); err != nil {
			return err
		}
		if info.directURL() == "" {
			return errors.New("external: 頁面上的下載按鈕沒有可用的直鏈")
		}
		var cerr error
		if info.Cookie, cerr = p.CookieHeader(ctx, req.PageURL, info.directURL()); cerr != nil {
			return cerr
		}
		info.UserAgent = p.UserAgent()
		return nil
	})
	if err != nil {
		return nil, err
	}

	directURL := info.directURL()
	if !req.AllowPrivate {
		if err := CheckSafePublicURL(directURL); err != nil {
			return nil, fmt.Errorf("external: MediaFire 直鏈未通過安全檢查: %w", err)
		}
	}
	proxyURL := strings.TrimSpace(req.ProxyURL)
	dlClient, err := mediaFireDownloadClient(req, proxyURL)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"User-Agent": firstNonEmpty(info.UserAgent, mediaFireBrowserUA),
		"Referer":    defaultMediaFireBaseURL + "/",
		"Accept":     "*/*",
	}
	if info.Cookie != "" {
		headers["Cookie"] = info.Cookie
	}
	res, err := DownloadDirect(ctx, DirectRequest{
		URL:          directURL,
		PartPath:     req.PartPath,
		HTTPClient:   dlClient,
		AllowPrivate: req.AllowPrivate,
		RejectHTML:   true,
		Headers:      headers,
		OnProgress:   req.OnProgress,
	})
	if err != nil {
		err = redactProxyError(err, proxyURL)
		if isMediaFireDirectRejected(err) {
			return nil, fmt.Errorf("%w（%s）", ErrMediaFireDirectRejected,
				strings.TrimPrefix(err.Error(), "external: "))
		}
		return nil, err
	}
	if (res.FileName == "" || res.FileName == "download") && info.fileName() != "" {
		res.FileName = info.fileName()
	}
	return res, nil
}

// isMediaFireDirectRejected 判斷直鏈是否以「拒絕自動化用戶端」的姿態回應：
// HTTP 401／403／406／429，或以 HTML 驗證頁代替檔案本體。
func isMediaFireDirectRejected(err error) bool {
	msg := err.Error()
	return mfDirectRejectRe.MatchString(msg) || strings.Contains(msg, "回傳 HTML 頁面")
}

// downloadMediaFireBrowser 由瀏覽器直接下載檔案，完成後搬到 .part 路徑交給既有的落地流程。
// 瀏覽器下載不支援續傳，因此不沿用既有的 .part。
func downloadMediaFireBrowser(ctx context.Context, req MediaFireDownloadRequest, sess BrowserSession) (*DirectResult, error) {
	if !req.AllowPrivate {
		if err := CheckSafePublicURL(req.PageURL); err != nil {
			return nil, err
		}
	}
	reportMediaFireStage(req, "以瀏覽器直接下載")
	destDir := filepath.Join(filepath.Dir(req.PartPath), "."+filepath.Base(req.PartPath)+".d")
	if err := os.RemoveAll(destDir); err != nil {
		return nil, fmt.Errorf("external: 清理瀏覽器下載目錄失敗: %w", err)
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return nil, fmt.Errorf("external: 建立瀏覽器下載目錄失敗: %w", err)
	}
	defer os.RemoveAll(destDir)
	if err := os.Remove(req.PartPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("external: 清除舊的下載進度失敗: %w", err)
	}

	// 已是直鏈時沒有頁面可解析，開一個空白分頁直接觸發下載
	kind, _, _ := ParseMediaFireURL(req.PageURL)
	pageURL, readySelector := req.PageURL, mediaFireReadySelector
	if kind == "direct" {
		pageURL, readySelector = "", ""
	}
	var (
		info mediaFirePageInfo
		dl   BrowserDownloadResult
	)
	err := sess.WithPage(ctx, pageURL, WithPageOptions{
		ReadySelector: readySelector,
		OnChallenge:   mediaFireChallengeReporter(req),
	}, func(p *BrowserPage) error {
		direct := req.PageURL
		if kind != "direct" {
			if err := p.EvalJSON(ctx, mediaFirePageScript, &info); err != nil {
				return err
			}
			direct = info.directURL()
		}
		if !req.AllowPrivate && direct != "" {
			if err := CheckSafePublicURL(direct); err != nil {
				return fmt.Errorf("external: MediaFire 直鏈未通過安全檢查: %w", err)
			}
		}
		res, derr := p.Download(ctx, BrowserDownload{
			URL:           direct,
			ClickSelector: mediaFireReadySelector,
			DestDir:       destDir,
			OnProgress:    req.OnProgress,
		})
		if derr != nil {
			return derr
		}
		dl = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := moveFile(dl.Path, req.PartPath); err != nil {
		return nil, fmt.Errorf("external: 搬移瀏覽器下載的檔案失敗: %w", err)
	}
	res := &DirectResult{FileName: dl.FileName, Bytes: dl.Bytes}
	if (res.FileName == "" || res.FileName == "download") && info.fileName() != "" {
		res.FileName = info.fileName()
	}
	return res, nil
}

// resolveMediaFireNameViaBrowser 在 API 與抓頁面都失敗時，改以瀏覽器開啟分享頁取得檔名。
// 僅在引擎非 http 且已提供瀏覽器時進行；取不到檔名時回傳空字串而非錯誤。
func resolveMediaFireNameViaBrowser(ctx context.Context, pageURL string, opt MediaFireOptions) (string, error) {
	if opt.Browser == nil || NormalizeMediaFireEngine(opt.Engine) == "" {
		return "", errors.New("external: 未啟用瀏覽器解析")
	}
	if !opt.AllowPrivate {
		if err := CheckSafePublicURL(pageURL); err != nil {
			return "", err
		}
	}
	var info mediaFirePageInfo
	err := opt.Browser.WithPage(ctx, pageURL, WithPageOptions{
		ReadySelector: mediaFireReadySelector,
	}, func(p *BrowserPage) error {
		return p.EvalJSON(ctx, mediaFirePageScript, &info)
	})
	if err != nil {
		return "", err
	}
	return info.fileName(), nil
}

// moveFile 搬移檔案：同一檔案系統內以重新命名完成，跨越檔案系統時改以複製。
// 瀏覽器回報下載完成的瞬間仍可能持有檔案，因此重新命名失敗時短暫重試。
func moveFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	var renameErr error
	for range 15 {
		if renameErr = os.Rename(src, dst); renameErr == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	in, err := os.Open(src)
	if err != nil {
		return renameErr
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}
