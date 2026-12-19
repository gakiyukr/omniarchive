package external

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
)

// CDN 的拒絕條件：cookie 代表必須帶頁面 Cookie 與瀏覽器 UA，browser 代表只接受瀏覽器才會送的 Sec-Fetch 標頭。
const (
	mfCDNRequireCookie  = "cookie"
	mfCDNRequireBrowser = "browser"
)

// mfTestSite 模擬 MediaFire 站台：API 一律失敗以迫使流程走向頁面，CDN 可依條件拒絕請求。
type mfTestSite struct {
	srv     *httptest.Server
	payload []byte

	mu         sync.Mutex
	authMode   string
	cdnCookie  string
	cdnUA      string
	cdnAllowed bool
}

func newMFTestSite(t *testing.T) *mfTestSite {
	t.Helper()
	s := &mfTestSite{payload: []byte("mediafire-browser-test-payload-0123456789")}
	enc := func() string {
		return base64.StdEncoding.EncodeToString([]byte(s.srv.URL + "/cdn/report.bin"))
	}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/1.5/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"result":"Error","message":"unknown quickkey"}}`))
		case strings.HasSuffix(r.URL.Path, "/file/ok000000000001"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>report.zip - MediaFire</title></head><body>` +
				`<a class="popsok" id="downloadButton" data-scrambled-url="` + enc() + `" href="#"><span class="dl-btn-label" title="report.zip">Download</span></a></body></html>`))
		case strings.HasSuffix(r.URL.Path, "/file/cf000000000001"):
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/file/gone000000001"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/report.bin"):
			cookie, ua := r.Header.Get("Cookie"), r.Header.Get("User-Agent")
			allowed := true
			switch s.authMode {
			case mfCDNRequireCookie:
				allowed = strings.Contains(cookie, "mf_session=t0ken") && strings.Contains(ua, "FakeChrome")
			case mfCDNRequireBrowser:
				allowed = r.Header.Get("Sec-Fetch-Dest") != ""
			}
			s.mu.Lock()
			s.cdnCookie, s.cdnUA, s.cdnAllowed = cookie, ua, allowed
			s.mu.Unlock()
			if !allowed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="report.bin"`)
			_, _ = w.Write(s.payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// directClient 把所有連線導向測試站台，讓 download*.mediafire.com 的直鏈格式也能以本機站台驗證。
func (s *mfTestSite) directClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, s.srv.Listener.Addr().String())
		},
	}}
}

func (s *mfTestSite) setAuthMode(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authMode = mode
}

func (s *mfTestSite) cdnSaw() (cookie, ua string, allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cdnCookie, s.cdnUA, s.cdnAllowed
}

// fakeBrowserSession 以測試資料回答頁面查詢，並以真實 HTTP 取得檔案來模擬瀏覽器下載，
// 讓引擎分派與落地流程不需啟動 Chrome 即可驗證。
type fakeBrowserSession struct {
	info     mediaFirePageInfo
	cookie   string
	ua       string
	client   *http.Client
	clickURL string // 以點擊觸發時會建立的檔案下載位址
	pageErr  error  // WithPage 直接回報的錯誤（模擬人機驗證未通過）
	dlErr    error  // Download 直接回報的錯誤

	mu         sync.Mutex
	pages      []string
	selectors  []string
	challenges []int // OnChallenge 收到的嘗試編號
	dlURLs     []string
	clicks     int
	closed     bool
}

func newFakeBrowser(site *mfTestSite) *fakeBrowserSession {
	return &fakeBrowserSession{
		info: mediaFirePageInfo{
			Scrambled:  base64.StdEncoding.EncodeToString([]byte(site.srv.URL + "/cdn/report.bin")),
			LabelTitle: "report.zip",
			Title:      "report.zip - MediaFire",
		},
		cookie: "mf_session=t0ken; ukey=abc",
		ua:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) FakeChrome/999.0.0.0 Safari/537.36",
		client: site.srv.Client(),
	}
}

func (f *fakeBrowserSession) WithPage(ctx context.Context, pageURL string, opts WithPageOptions, fn func(p *BrowserPage) error) error {
	f.mu.Lock()
	f.pages, f.selectors = append(f.pages, pageURL), append(f.selectors, opts.ReadySelector)
	if opts.OnChallenge != nil {
		f.challenges = append(f.challenges, 1) // fake 不模擬挑戰頁；僅記錄回調存在
	}
	f.mu.Unlock()
	if f.pageErr != nil {
		return f.pageErr
	}
	p := &BrowserPage{
		userAgent: f.ua,
		eval: func(ctx context.Context, expression string) ([]byte, error) {
			switch {
			case expression == mediaFirePageScript:
				return json.Marshal(f.info)
			case strings.HasPrefix(expression, "!!document.querySelector("):
				return []byte("true"), nil
			case strings.Contains(expression, "document.title"):
				return []byte(`{"title":"report.zip - MediaFire","url":"fake"}`), nil
			}
			return nil, fmt.Errorf("未預期的頁面腳本: %s", expression)
		},
		cookies: func(ctx context.Context, urls []string) ([]*network.Cookie, error) {
			var list []*network.Cookie
			for _, part := range strings.Split(f.cookie, ";") {
				name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
				if ok {
					list = append(list, &network.Cookie{Name: name, Value: value})
				}
			}
			return list, nil
		},
		click: func(ctx context.Context, selector string) error {
			f.mu.Lock()
			f.clicks++
			f.mu.Unlock()
			return nil
		},
		download: func(ctx context.Context, req BrowserDownload) (BrowserDownloadResult, error) {
			target := req.URL
			if target == "" {
				if f.clickURL == "" {
					return BrowserDownloadResult{}, ErrBrowserDownloadNotStarted
				}
				f.mu.Lock()
				f.clicks++
				f.mu.Unlock()
				target = f.clickURL
			}
			f.mu.Lock()
			f.dlURLs = append(f.dlURLs, req.URL)
			f.mu.Unlock()
			if f.dlErr != nil {
				return BrowserDownloadResult{}, f.dlErr
			}
			return f.fetch(target, req)
		},
	}
	return fn(p)
}

// fetch 以瀏覽器的身分取得檔案並寫入下載目錄，模擬瀏覽器完成一次下載。
func (f *fakeBrowserSession) fetch(target string, req BrowserDownload) (BrowserDownloadResult, error) {
	httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	if err != nil {
		return BrowserDownloadResult{}, err
	}
	httpReq.Header.Set("Cookie", f.cookie)
	httpReq.Header.Set("User-Agent", f.ua)
	httpReq.Header.Set("Sec-Fetch-Dest", "document")
	resp, err := f.client.Do(httpReq)
	if err != nil {
		return BrowserDownloadResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return BrowserDownloadResult{}, fmt.Errorf("%w（HTTP %d）", ErrBrowserDownloadNotStarted, resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return BrowserDownloadResult{}, err
	}
	path := filepath.Join(req.DestDir, "report.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return BrowserDownloadResult{}, err
	}
	if req.OnProgress != nil {
		req.OnProgress(int64(len(data)), int64(len(data)))
	}
	return BrowserDownloadResult{Path: path, FileName: "report.bin", Bytes: int64(len(data))}, nil
}

func (f *fakeBrowserSession) Version() string { return "FakeChrome/999" }

func (f *fakeBrowserSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeBrowserSession) pageCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pages)
}

func (f *fakeBrowserSession) firstPage() (page, selector string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pages) == 0 {
		return "", ""
	}
	return f.pages[0], f.selectors[0]
}

func (f *fakeBrowserSession) downloadURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dlURLs...)
}

func (f *fakeBrowserSession) clickCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clicks
}

func mfPartPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

// engine http（含空值）在遇到人機驗證時不得碰瀏覽器，維持引入瀏覽器前的行為。
func TestMediaFireEngineHTTPNeverTouchesBrowser(t *testing.T) {
	site := newMFTestSite(t)
	for _, engine := range []string{"", "http", "HTTP", "unknown-engine"} {
		fb := newFakeBrowser(site)
		_, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
			PageURL:      site.srv.URL + "/file/cf000000000001",
			PartPath:     mfPartPath(t, "cf.part"),
			HTTPClient:   site.srv.Client(),
			AllowPrivate: true,
			Engine:       engine,
			Browser:      fb,
		})
		if err == nil || !strings.Contains(err.Error(), "cf-mitigated") {
			t.Fatalf("engine %q 應回報 HTTP 的 Cloudflare 錯誤，得: %v", engine, err)
		}
		if n := fb.pageCount(); n != 0 {
			t.Fatalf("engine %q 不應開啟瀏覽器頁面，得 %d 頁", engine, n)
		}
	}
}

// chrome + hybrid：以瀏覽器取得的 Cookie 與 UA 送出 HTTP 下載，檔案仍由 HTTP 取得。
func TestMediaFireChromeHybridSendsCookieAndUA(t *testing.T) {
	site := newMFTestSite(t)
	site.setAuthMode(mfCDNRequireCookie)
	fb := newFakeBrowser(site)
	var stages []string
	part := mfPartPath(t, "hybrid.part")

	res, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     part,
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeHybrid,
		Browser:      fb,
		OnStage:      func(stage string) { stages = append(stages, stage) },
	})
	if err != nil {
		t.Fatalf("hybrid 下載失敗: %v", err)
	}
	cookie, ua, allowed := site.cdnSaw()
	if !allowed || !strings.Contains(cookie, "mf_session=t0ken") || !strings.Contains(cookie, "ukey=abc") || ua != fb.ua {
		t.Fatalf("HTTP 下載應帶上頁面 Cookie 與 UA，得 cookie=%q ua=%q allowed=%v", cookie, ua, allowed)
	}
	got, _ := os.ReadFile(part)
	if string(got) != string(site.payload) {
		t.Fatalf("hybrid 下載內容不符: got=%q", got)
	}
	if res.FileName != "report.bin" || res.Bytes != int64(len(site.payload)) {
		t.Fatalf("hybrid 結果不符: %+v", res)
	}
	if urls := fb.downloadURLs(); len(urls) != 0 {
		t.Fatalf("hybrid 不應由瀏覽器下載檔案，得 %v", urls)
	}
	if len(stages) == 0 || !strings.Contains(stages[0], "取得直鏈") {
		t.Fatalf("應回報取得直鏈的階段，得 %v", stages)
	}
}

// chrome + browser：檔案由瀏覽器下載後搬到 .part，殘留的舊進度與暫存目錄都不得留下。
func TestMediaFireChromeBrowserLandsOnPartPath(t *testing.T) {
	site := newMFTestSite(t)
	fb := newFakeBrowser(site)
	part := mfPartPath(t, "browser.part")
	if err := os.WriteFile(part, []byte("stale partial content"), 0o600); err != nil {
		t.Fatal(err)
	}
	var progress []int64

	res, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     part,
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeBrowser,
		Browser:      fb,
		OnProgress:   func(done, total int64) { progress = append(progress, done) },
	})
	if err != nil {
		t.Fatalf("browser 下載失敗: %v", err)
	}
	got, _ := os.ReadFile(part)
	if string(got) != string(site.payload) {
		t.Fatalf("browser 下載內容不符（舊的 .part 未清除？）: got=%q", got)
	}
	// 檔名以實際下載得到的為主、頁面檔名為輔，與 HTTP 路徑的優先序一致
	if res.FileName != "report.bin" || res.Bytes != int64(len(site.payload)) {
		t.Fatalf("browser 結果不符: %+v", res)
	}
	if len(progress) == 0 || progress[len(progress)-1] != int64(len(site.payload)) {
		t.Fatalf("應回報下載進度，得 %v", progress)
	}
	if urls := fb.downloadURLs(); len(urls) != 1 || !strings.HasSuffix(urls[0], "/cdn/report.bin") {
		t.Fatalf("瀏覽器應以頁面直鏈下載一次，得 %v", urls)
	}
	entries, _ := os.ReadDir(filepath.Dir(part))
	if len(entries) != 1 || entries[0].Name() != "browser.part" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("下載完成後只應留下 .part，得 %v", names)
	}
}

// auto：只有「瀏覽器可解決」的失敗才改用瀏覽器；成功與檔案不存在都維持 HTTP 的結果。
func TestMediaFireAutoFallsBackOnlyWhenRecoverable(t *testing.T) {
	site := newMFTestSite(t)
	ctx := context.Background()

	// 1. 人機驗證 → 改用瀏覽器並成功
	fb := newFakeBrowser(site)
	var stages []string
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/cf000000000001",
		PartPath:     mfPartPath(t, "auto.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineAuto,
		ChromeMode:   MediaFireChromeModeBrowser,
		Browser:      fb,
		OnStage:      func(stage string) { stages = append(stages, stage) },
	}); err != nil {
		t.Fatalf("auto 回退瀏覽器後應成功，得: %v", err)
	}
	if fb.pageCount() != 1 || len(stages) == 0 || !strings.Contains(stages[0], "改以瀏覽器") {
		t.Fatalf("auto 應只開一次瀏覽器並回報階段，得 pages=%d stages=%v", fb.pageCount(), stages)
	}

	// 2. 一般頁面 → HTTP 直接成功，不碰瀏覽器
	fb = newFakeBrowser(site)
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     mfPartPath(t, "auto-ok.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineAuto,
		Browser:      fb,
	}); err != nil {
		t.Fatalf("auto 對一般頁面應以 HTTP 成功，得: %v", err)
	}
	if fb.pageCount() != 0 {
		t.Fatalf("HTTP 成功時不應開啟瀏覽器，得 %d 頁", fb.pageCount())
	}

	// 3. 檔案不存在 → 瀏覽器也無濟於事，回報 HTTP 的原始錯誤
	fb = newFakeBrowser(site)
	_, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/gone000000000001",
		PartPath:     mfPartPath(t, "auto-gone.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineAuto,
		Browser:      fb,
	})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("檔案不存在應回報 HTTP 404，得: %v", err)
	}
	if fb.pageCount() != 0 {
		t.Fatalf("不可恢復的錯誤不應開啟瀏覽器，得 %d 頁", fb.pageCount())
	}
	if errors.Is(err, ErrMediaFireBrowserRecoverable) {
		t.Fatalf("404 不應標示為可由瀏覽器恢復: %v", err)
	}
}

// auto 未提供瀏覽器時保留 HTTP 的原始錯誤，不因缺少接線而改變行為。
func TestMediaFireAutoWithoutBrowserKeepsHTTPError(t *testing.T) {
	site := newMFTestSite(t)
	_, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/cf000000000001",
		PartPath:     mfPartPath(t, "cf.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineAuto,
	})
	if err == nil || !strings.Contains(err.Error(), "cf-mitigated") {
		t.Fatalf("應回報 HTTP 的 Cloudflare 錯誤，得: %v", err)
	}
	// chrome 引擎未提供瀏覽器時同樣退回 HTTP
	if _, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     mfPartPath(t, "chrome-http.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
	}); err != nil {
		t.Fatalf("chrome 引擎未提供瀏覽器時應退回 HTTP 並成功，得: %v", err)
	}
}

// hybrid 的直鏈被拒時自動改由瀏覽器直接下載；其他失敗（如人機驗證未通過）不得誤判為被拒。
func TestMediaFireHybridRejectedFallsBackToBrowser(t *testing.T) {
	site := newMFTestSite(t)
	// CDN 只接受瀏覽器：模擬直鏈綁定 TLS 指紋，帶了 Cookie 與 UA 的 HTTP 用戶端仍被拒
	site.setAuthMode(mfCDNRequireBrowser)
	fb := newFakeBrowser(site)
	var stages []string
	part := mfPartPath(t, "rejected.part")

	res, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     part,
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeHybrid,
		Browser:      fb,
		OnStage:      func(stage string) { stages = append(stages, stage) },
	})
	if err != nil {
		t.Fatalf("hybrid 被拒後應回退瀏覽器下載，得: %v", err)
	}
	got, _ := os.ReadFile(part)
	if string(got) != string(site.payload) {
		t.Fatalf("回退後的下載內容不符: got=%q", got)
	}
	if res.FileName != "report.bin" || res.Bytes != int64(len(site.payload)) {
		t.Fatalf("回退後結果不符: %+v", res)
	}
	if len(fb.downloadURLs()) != 1 || fb.pageCount() != 2 {
		t.Fatalf("應先以瀏覽器取直鏈、再由瀏覽器下載一次，得 pages=%d downloads=%v", fb.pageCount(), fb.downloadURLs())
	}
	if len(stages) < 2 || !strings.Contains(stages[0], "取得直鏈") || !strings.Contains(stages[1], "改由瀏覽器直接下載") {
		t.Fatalf("取直鏈後應回報回退階段，得 %v", stages)
	}

	// 人機驗證未通過不是「直鏈被拒」，不得回退後再次開啟同一頁面
	blocked := newFakeBrowser(site)
	blocked.pageErr = fmt.Errorf("%w：等待 #downloadButton 出現超過 3s（標題 Just a moment...）", ErrBrowserPageNotReady)
	if _, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     mfPartPath(t, "blocked.part"),
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeHybrid,
		Browser:      blocked,
	}); !errors.Is(err, ErrBrowserPageNotReady) {
		t.Fatalf("應回報頁面未就緒，得: %v", err)
	}
	if blocked.pageCount() != 1 {
		t.Fatalf("頁面未就緒不應回退再試，得 %d 頁", blocked.pageCount())
	}
}

// 頁面上的按鈕沒有可用直鏈時，browser 作法改以點擊下載按鈕觸發。
func TestMediaFireBrowserClicksWhenNoDirectURL(t *testing.T) {
	site := newMFTestSite(t)
	fb := newFakeBrowser(site)
	fb.info.Scrambled, fb.info.Href = "", "javascript:void(0)"
	fb.clickURL = site.srv.URL + "/cdn/report.bin"
	part := mfPartPath(t, "click.part")

	if _, err := DownloadMediaFire(context.Background(), MediaFireDownloadRequest{
		PageURL:      site.srv.URL + "/file/ok000000000001",
		PartPath:     part,
		HTTPClient:   site.srv.Client(),
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeBrowser,
		Browser:      fb,
	}); err != nil {
		t.Fatalf("以點擊觸發的下載失敗: %v", err)
	}
	got, _ := os.ReadFile(part)
	if string(got) != string(site.payload) {
		t.Fatalf("下載內容不符: got=%q", got)
	}
	if urls, clicks := fb.downloadURLs(), fb.clickCount(); len(urls) != 1 || urls[0] != "" || clicks != 1 {
		t.Fatalf("應以點擊觸發一次而非以位址，得 urls=%v clicks=%d", urls, clicks)
	}
}

// 已是 download*.mediafire.com 直鏈時沒有頁面可解析，兩種作法都直接下載該位址。
func TestMediaFireChromeDirectLinkSkipsPage(t *testing.T) {
	site := newMFTestSite(t)
	const direct = "http://download2260.mediafire.com/abc123/xYz/report.bin"
	ctx := context.Background()

	// browser：開空白分頁直接下載
	fb := newFakeBrowser(site)
	fb.client = site.directClient()
	part := mfPartPath(t, "direct.part")
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL: direct, PartPath: part, AllowPrivate: true,
		Engine: MediaFireEngineChrome, ChromeMode: MediaFireChromeModeBrowser, Browser: fb,
	}); err != nil {
		t.Fatalf("直鏈的瀏覽器下載失敗: %v", err)
	}
	got, _ := os.ReadFile(part)
	if string(got) != string(site.payload) {
		t.Fatalf("直鏈下載內容不符: got=%q", got)
	}
	if page, selector := fb.firstPage(); page != "" || selector != "" {
		t.Fatalf("直鏈不應載入頁面或等待就緒元素，得 page=%q selector=%q", page, selector)
	}

	// hybrid：沒有頁面可取 Cookie，等同 HTTP 路徑
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL: direct, PartPath: mfPartPath(t, "direct-http.part"), AllowPrivate: true,
		HTTPClient: site.directClient(),
		Engine:     MediaFireEngineChrome, ChromeMode: MediaFireChromeModeHybrid, Browser: fb,
	}); err != nil {
		t.Fatalf("直鏈的 hybrid 下載失敗: %v", err)
	}
	if fb.pageCount() != 1 {
		t.Fatalf("hybrid 對直鏈不應開啟頁面，得 %d 頁", fb.pageCount())
	}
}

// 解析階段：API 與抓頁面都失敗時，啟用瀏覽器的引擎改以瀏覽器取得檔名。
func TestMediaFireResolveFallsBackToBrowserForName(t *testing.T) {
	site := newMFTestSite(t)
	ctx := context.Background()
	// 解析會先驗證 MediaFire 網域，再以 APIBaseURL 把請求導向測試站台
	raw := "https://www.mediafire.com/file/cf000000000001"
	base := MediaFireOptions{
		HTTPClient: site.srv.Client(), AllowPrivate: true, APIBaseURL: site.srv.URL,
	}

	withBrowser := base
	withBrowser.Engine, withBrowser.Browser = MediaFireEngineChrome, newFakeBrowser(site)
	res, err := ResolveMediaFire(ctx, raw, withBrowser)
	if err != nil {
		t.Fatalf("啟用瀏覽器時應取得檔名，得: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].FileName != "report.zip" || res.Items[0].QuickKey != "cf000000000001" {
		t.Fatalf("解析結果不符: %+v", res)
	}

	httpOnly := base
	httpOnly.Engine = MediaFireEngineHTTP
	_, err = ResolveMediaFire(ctx, raw, httpOnly)
	if err == nil || !strings.Contains(err.Error(), "cf-mitigated") {
		t.Fatalf("http 引擎應回報頁面錯誤，得: %v", err)
	}
}

// 代理遮蔽只改寫訊息，「可由瀏覽器恢復」的判斷必須保留下來，否則帶代理的 auto 永遠不會回退。
func TestMediaFireRecoverableSurvivesProxyRedaction(t *testing.T) {
	site := newMFTestSite(t)
	proxy := "http://proxy-user:proxy-pass@127.0.0.1:1"

	_, _, err := ResolveMediaFireDirectURL(context.Background(), site.srv.URL+"/file/cf000000000001", MediaFireOptions{
		HTTPClient: site.srv.Client(), AllowPrivate: true, ProxyURL: proxy,
	})
	if err == nil || strings.Contains(err.Error(), "proxy-pass") {
		t.Fatalf("錯誤訊息不得洩漏代理密碼，得: %v", err)
	}
	if !errors.Is(err, ErrMediaFireBrowserRecoverable) {
		t.Fatalf("遮蔽代理後仍應判定為可由瀏覽器恢復，得: %v", err)
	}
	if _, _, err := ResolveMediaFireDirectURL(context.Background(), site.srv.URL+"/file/gone000000000001", MediaFireOptions{
		HTTPClient: site.srv.Client(), AllowPrivate: true, ProxyURL: proxy,
	}); errors.Is(err, ErrMediaFireBrowserRecoverable) {
		t.Fatalf("404 不應判定為可由瀏覽器恢復，得: %v", err)
	}
}

func TestNormalizeMediaFireEngineAndMode(t *testing.T) {
	cases := []struct{ in, engine, mode string }{
		{"", "", MediaFireChromeModeBrowser},
		{" Chrome ", MediaFireEngineChrome, MediaFireChromeModeBrowser},
		{"AUTO", MediaFireEngineAuto, MediaFireChromeModeBrowser},
		{"http", MediaFireEngineHTTP, MediaFireChromeModeBrowser},
		{" Hybrid ", "", MediaFireChromeModeHybrid},
		{"bogus", "", MediaFireChromeModeBrowser},
	}
	for _, c := range cases {
		if got := NormalizeMediaFireEngine(c.in); got != c.engine {
			t.Errorf("NormalizeMediaFireEngine(%q) = %q，期望 %q", c.in, got, c.engine)
		}
		if got := NormalizeMediaFireChromeMode(c.in); got != c.mode {
			t.Errorf("NormalizeMediaFireChromeMode(%q) = %q，期望 %q", c.in, got, c.mode)
		}
	}
}

// 代理帳密只留在工作階段記憶體，命令列與錯誤訊息都只能出現主機與連接埠。
func TestParseChromeProxyKeepsCredentialsOffCommandLine(t *testing.T) {
	p, err := parseChromeProxy("http://proxy-user:p%40ss@10.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	if p.flag != "http://10.0.0.1:8080" {
		t.Fatalf("--proxy-server 不得包含帳密，得 %q", p.flag)
	}
	if p.username != "proxy-user" || p.password != "p@ss" || !p.needsAuth() {
		t.Fatalf("帳密解析不符: user=%q pass=%q", p.username, p.password)
	}

	p, err = parseChromeProxy("socks5h://10.0.0.2:1080")
	if err != nil || p.flag != "socks5://10.0.0.2:1080" || p.needsAuth() {
		t.Fatalf("無帳密的 SOCKS 代理應正規化為 socks5://，得 %+v err=%v", p, err)
	}
	if _, err := parseChromeProxy("socks5://u:secret@10.0.0.2:1080"); !errors.Is(err, ErrChromeProxyAuthUnsupported) {
		t.Fatalf("帶帳密的 SOCKS 代理應被拒絕，得: %v", err)
	}
	if _, err := parseChromeProxy("ftp://10.0.0.2:21"); err == nil {
		t.Fatal("不支援的代理協定應被拒絕")
	}
	if p, err := parseChromeProxy("  "); err != nil || p != nil {
		t.Fatalf("空代理應回傳 nil，得 %+v err=%v", p, err)
	}
}

// Chrome 啟動失敗時回報可行動的錯誤，且不得帶出代理帳密。
func TestProbeChromeFailureIsActionableAndRedacted(t *testing.T) {
	res := ProbeChrome(context.Background(), BrowserOptions{
		ExecPath: filepath.Join(t.TempDir(), "no-such-chrome"),
		ProxyURL: "http://proxy-user:proxy-secret@127.0.0.1:1",
		DataDir:  t.TempDir(),
	}, ChromeExitProbeURL)
	if res.OK {
		t.Fatal("不存在的執行檔不應探測成功")
	}
	if strings.Contains(res.Error, "proxy-secret") || strings.Contains(res.Error, "proxy-user") {
		t.Fatalf("探測錯誤不得洩漏代理帳密: %s", res.Error)
	}
	if !strings.Contains(res.Error, "找不到執行檔") || !strings.Contains(res.Error, "安裝 Google Chrome 或 Chromium") {
		t.Fatalf("探測錯誤應說明原因與安裝提示: %s", res.Error)
	}
	if res.Path == "" {
		t.Fatal("探測結果應回報嘗試的執行檔路徑")
	}
	// 驗證 Linux 上絕對路徑 fork/exec 回傳 os.ErrNotExist 時亦能歸類為找不到執行檔
	linuxErr := chromeStartError("/no/such/chrome", &os.PathError{Op: "fork/exec", Path: "/no/such/chrome", Err: os.ErrNotExist}, "")
	if !strings.Contains(linuxErr.Error(), "找不到執行檔") {
		t.Fatalf("os.ErrNotExist 應歸類為找不到執行檔，得: %s", linuxErr)
	}
}

// 驗證類 Unix 系統上會為 Chrome 子行程準備獨立可寫的 HOME 與 XDG 目錄，避免 Crashpad 啟動失敗。
func TestChromeSessionEnvForOS(t *testing.T) {
	dir := t.TempDir()
	env, err := chromeSessionEnvForOS("linux", dir)
	if err != nil {
		t.Fatalf("chromeSessionEnvForOS(linux) 失敗: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, key := range []string{"HOME=", "XDG_CONFIG_HOME=", "XDG_CACHE_HOME=", "XDG_RUNTIME_DIR="} {
		if !strings.Contains(joined, key) {
			t.Fatalf("缺少必要環境變數 %s，得: %v", key, env)
		}
	}
	for _, sub := range []string{"config", "cache", "runtime"} {
		if st, err := os.Stat(filepath.Join(dir, sub)); err != nil || !st.IsDir() {
			t.Fatalf("應預先建立 %s 目錄，err=%v", sub, err)
		}
	}
	winEnv, err := chromeSessionEnvForOS("windows", dir)
	if err != nil || len(winEnv) != 0 {
		t.Fatalf("Windows 不應覆寫 XDG 環境變數，得 env=%v err=%v", winEnv, err)
	}
}

// 惰性工作階段在第一次使用前不啟動瀏覽器；關閉後拒絕再使用。
func TestLazyBrowserSessionLifecycle(t *testing.T) {
	l := NewLazyBrowserSession(BrowserOptions{DataDir: t.TempDir()})
	if v := l.Version(); v != "" {
		t.Fatalf("尚未啟動時版本應為空，得 %q", v)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("關閉未啟動的工作階段應成功，得: %v", err)
	}
	if err := l.WithPage(context.Background(), "", WithPageOptions{}, func(*BrowserPage) error { return nil }); !errors.Is(err, ErrBrowserClosed) {
		t.Fatalf("關閉後應拒絕開啟分頁，得: %v", err)
	}
}

// 回歸：呼叫端常把「引擎啟用時才建立」的工作階段交給接收介面的參數，
// nil 指標轉成介面後不再是 nil；方法必須容忍 nil 接收者而不是 panic。
func TestLazyBrowserSessionTypedNilIsSafe(t *testing.T) {
	var typedNil *LazyBrowserSession
	var sess BrowserSession = typedNil
	if sess == nil {
		t.Skip("此 Go 版本對 nil 具體型別的介面判斷為 nil")
	}
	if err := sess.WithPage(context.Background(), "", WithPageOptions{}, func(*BrowserPage) error { return nil }); err == nil {
		t.Fatal("未建立的工作階段應回報錯誤")
	}
	if v := sess.Version(); v != "" {
		t.Fatalf("未建立的工作階段版本應為空，得 %q", v)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("關閉未建立的工作階段應成功，得: %v", err)
	}
}

// 設定型別是 Worker、設定頁、解析入口與 Bot 共用的唯一來源：預設值與範圍夾取只能在此定義。
func TestParseMediaFireBrowserSettings(t *testing.T) {
	def := ParseMediaFireBrowserSettings("", "", "", 0, "")
	if def.Engine != MediaFireEngineChrome || def.ChromeMode != MediaFireChromeModeBrowser ||
		def.ExecPath != "" || def.ReadyTimeout != 90*time.Second || !def.UsesBrowser() || def.Headless {
		t.Fatalf("預設設定不符: %+v", def)
	}

	got := ParseMediaFireBrowserSettings(" AUTO ", " Hybrid ", "  /usr/bin/chromium  ", 120, " true ")
	if got.Engine != MediaFireEngineAuto || got.ChromeMode != MediaFireChromeModeHybrid ||
		got.ExecPath != "/usr/bin/chromium" || got.ReadyTimeout != 120*time.Second || !got.Headless {
		t.Fatalf("設定應正規化: %+v", got)
	}
	// headless 僅接受字串 "true"；其他值一律有頭（有頭為預設，不明確關閉不視為啟用）
	for _, v := range []string{"", "false", "False", "0", "yes"} {
		if s := ParseMediaFireBrowserSettings("", "", "", 0, v); s.Headless {
			t.Errorf("headless=%q 應為有頭模式", v)
		}
	}

	for _, c := range []struct {
		timeoutSec int
		want       time.Duration
	}{{5, 10 * time.Second}, {99999, 600 * time.Second}, {-1, 90 * time.Second}, {0, 90 * time.Second}} {
		if got := ParseMediaFireBrowserSettings("", "", "", c.timeoutSec, "").ReadyTimeout; got != c.want {
			t.Errorf("逾時設定 %d 應得 %v，得 %v", c.timeoutSec, c.want, got)
		}
	}

	// 無法辨識的值視為預設，http 引擎不使用瀏覽器
	if bad := ParseMediaFireBrowserSettings("bogus", "nope", "", 0, ""); bad.Engine != MediaFireEngineChrome || bad.ChromeMode != MediaFireChromeModeBrowser {
		t.Fatalf("無法辨識的值應採用預設: %+v", bad)
	}
	httpOnly := ParseMediaFireBrowserSettings("HTTP", "", "", 0, "")
	if httpOnly.UsesBrowser() || httpOnly.NewBrowser("", t.TempDir()) != nil {
		t.Fatalf("http 引擎不應建立瀏覽器: %+v", httpOnly)
	}
	if got := httpOnly.ResolveTimeout(30 * time.Second); got != 30*time.Second {
		t.Fatalf("http 引擎不應延長逾時，得 %v", got)
	}
	if got := def.ResolveTimeout(30 * time.Second); got != def.ReadyTimeout+MediaFireBrowserStartupGrace {
		t.Fatalf("使用瀏覽器的引擎應容納 ReadyTimeout 與啟動保留時間，得 %v", got)
	}

	// chrome 引擎建立的工作階段維持未啟動
	sess := def.NewBrowser("", t.TempDir())
	if sess == nil || sess.Version() != "" {
		t.Fatalf("chrome 引擎應建立尚未啟動的工作階段，得 %+v", sess)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("關閉未啟動的工作階段應成功，得: %v", err)
	}
}
