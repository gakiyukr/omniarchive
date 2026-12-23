package external

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// Chrome 工作階段的時限。就緒逾時可由 BrowserOptions 覆寫，其餘固定：
// 停滯的下載或無回應的瀏覽器必須在有限時間內釋放全域名額。
const (
	chromeDefaultReadyTimeout = 90 * time.Second
	chromeDownloadStartGrace  = 30 * time.Second
	chromeDownloadStallLimit  = 120 * time.Second
	chromeTabOpenTimeout      = 30 * time.Second
	chromeCloseGrace          = 10 * time.Second
	chromeReadyPollInterval   = 500 * time.Millisecond
	chromeStartupOutputLimit  = 4 << 10
)

var (
	// ErrChromeNotAvailable 表示系統上找不到或無法啟動 Chrome／Chromium。
	ErrChromeNotAvailable = errors.New("external: 無法啟動 Chrome／Chromium")
	// ErrBrowserClosed 表示工作階段已關閉，無法再開啟分頁。
	ErrBrowserClosed = errors.New("external: 瀏覽器工作階段已關閉")
	// ErrBrowserPageNotReady 表示頁面在時限內未出現就緒元素（例如人機驗證未通過）。
	ErrBrowserPageNotReady = errors.New("external: 瀏覽器頁面未在時限內就緒")
	// ErrBrowserDownloadNotStarted 表示觸發後瀏覽器始終沒有建立下載。
	ErrBrowserDownloadNotStarted = errors.New("external: 瀏覽器未開始下載")
	// ErrBrowserDownloadStalled 表示下載在時限內沒有任何進度。
	ErrBrowserDownloadStalled = errors.New("external: 瀏覽器下載停滯")
	// ErrBrowserDownloadCanceled 表示瀏覽器自行取消了下載。
	ErrBrowserDownloadCanceled = errors.New("external: 瀏覽器取消了下載")
	// ErrChromeProxyAuthUnsupported 表示代理組合不受 Chrome 支援。
	ErrChromeProxyAuthUnsupported = errors.New("external: Chrome 不支援帶帳號密碼的 SOCKS 代理，請改用 HTTP 代理或移除帳密")
)

// chromeSlot 限制同時運行的 Chrome 實例數：每個實例約佔 200–300 MB 記憶體，
// 超出的呼叫排隊等候，且排隊可被 context 取消。
var chromeSlot = make(chan struct{}, 1)

// BrowserOptions 控制一個 Chrome 工作階段的啟動參數。
type BrowserOptions struct {
	ExecPath     string        // 執行檔路徑或名稱；空值自動偵測系統上的 Chrome／Chromium
	ProxyURL     string        // 出口代理（http/https/socks5/socks5h，可含帳密）；帳密不進命令列
	DataDir      string        // 暫存使用者資料目錄的上層目錄；空值使用系統暫存目錄
	ReadyTimeout time.Duration // 頁面就緒（含通過人機驗證）的等待上限；空值 90 秒
	// Headless 為 false 時以有頭模式啟動（Cloudflare Turnstile 對無頭環境的
	// 風險評分較差）；Linux 上由本程序自動拉起 Xvfb 虛擬顯示。
	Headless bool
}

func (o BrowserOptions) readyTimeout() time.Duration {
	if o.ReadyTimeout > 0 {
		return o.ReadyTimeout
	}
	return chromeDefaultReadyTimeout
}

// WithPageOptions 描述開啟分頁時的就緒等待與挑戰處理。
type WithPageOptions struct {
	// ReadySelector 為代表頁面就緒的元素；空值僅等待載入完成。
	ReadySelector string
	// OnChallenge 在每次自動點擊人機驗證前回報（attempt 從 1 起）；可為 nil。
	OnChallenge func(attempt int)
}

// BrowserSession 為已啟動的瀏覽器工作階段。實作必須允許同時只有一個 WithPage 執行。
type BrowserSession interface {
	// WithPage 開啟新分頁載入 pageURL，等到就緒元素出現（空值僅等待載入完成）後呼叫 fn；
	// fn 回傳後關閉分頁。fn 內取得的 *BrowserPage 在 WithPage 返回後即不可使用。
	// 等待期間出現 Cloudflare 人機驗證時自動點擊核取方塊，並以 opts.OnChallenge 回報。
	WithPage(ctx context.Context, pageURL string, opts WithPageOptions, fn func(p *BrowserPage) error) error
	// Version 回報瀏覽器版本（例如 Chrome/131.0.6778.86）；未啟動時為空字串。
	Version() string
	// Close 關閉瀏覽器並釋放資源；可重複呼叫。
	Close() error
}

// BrowserDownload 描述如何讓瀏覽器建立一個下載。
type BrowserDownload struct {
	// URL 為以頁面導航觸發的檔案位址；空值時改以 ClickSelector 觸發。
	URL string
	// ClickSelector 為頁面上的下載元素；URL 為空，或 URL 觸發後未建立下載時點擊。
	ClickSelector string
	DestDir       string
	OnProgress    func(done, total int64)
}

// challengeClicker 在頁面出現 Cloudflare 人機驗證（Turnstile）時自動點擊核取方塊。
// 點擊走 CDP 的輸入管道（Input.dispatchMouseEvent），事件 isTrusted=true，
// 瀏覽器會自動把視口座標命中測試到 cross-origin 的挑戰 iframe 內，無需穿透其 shadow DOM。
type challengeClicker struct {
	attempts int
}

// challengeSelectors 列出 Cloudflare 挑戰頁的容器特徵；命中任一即代表需要點擊。
var challengeSelectors = []string{
	".cf-turnstile",                            // 內嵌式 Turnstile 小工具
	"#challenge-running",                       // 全頁挑戰（「正在驗證您是否是真人」）
	"#challenge-stage",                         // 挑戰仍未通過（可能已自動失敗待重試）
	"iframe[src*='challenges.cloudflare.com']", // 挑戰 iframe 直接出現
}

// challengeProbeScript 在頁面尋找挑戰特徵，回傳核取方塊的視口座標；
// 挑戰容器存在但取不到座標時回傳 present:true 與空的 rect。
// 座標以主框架視口為準（CDP 輸入事件的座標系），往後續 iframe 內核取方塊的
// 左側區域點擊；Turnstile 的核取方塊位於小工具的左端，右端為文字與狀態圖示。
const challengeProbeScript = `(() => {
	const selectors = %s;
	for (const sel of selectors) {
		const el = document.querySelector(sel);
		if (!el) continue;
		const r = el.getBoundingClientRect();
		if (r.width > 0 && r.height > 0) {
			return {present: true, x: r.x, y: r.y, w: r.width, h: r.height};
		}
	}
	return {present: false};
})()`

// challengeRect 為挑戰容器的視口座標（CSS 像素）。
type challengeRect struct {
	Present bool    `json:"present"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"w"`
	H       float64 `json:"h"`
}

// probeChallenge 以就緒輪詢的同一個求值視窗探測挑戰；求值失敗（導航中）回傳未出現。
func probeChallenge(ctx context.Context, p *BrowserPage) challengeRect {
	var rect challengeRect
	sel, _ := json.Marshal(challengeSelectors)
	// 求值失敗屬預期（頁面正導向到挑戰頁），以零值視同未出現
	_ = p.EvalJSON(ctx, fmt.Sprintf(challengeProbeScript, sel), &rect)
	return rect
}

// clickChallenge 以帶人味的滑鼠軌跡點擊挑戰核取方塊：先以數個帶抖動的中繼點
// 移向目標（快速直線是自動化特徵），在核取方塊內帶偏置隨機的偏移處按下再放開。
// 點擊後不立即判斷成敗，交回就緒輪詢觀察挑戰是否消失。
func (c *challengeClicker) clickChallenge(ctx context.Context, tabCtx context.Context, p *BrowserPage, rect challengeRect) error {
	tgt := chromedp.FromContext(tabCtx).Target
	clickCtx, cancel := bindTabContextWithDeadline(ctx, tabCtx, time.Now().Add(15*time.Second))
	defer cancel()

	// 核取方塊位於容器左端；點在左側 1/5–2/5 寬、垂直中央的區域內，並以
	// 偏置隨機偏移模擬真人點擊（絕不會點在同一個像素上）。
	x := rect.X + rect.W*(0.10+0.20*randRatio()) + 2
	y := rect.Y + rect.H*(0.35+0.30*randRatio()) + 2

	// 從視口左上角附近出發，以 3–5 個中繼點趨近目標；每段間隔 20–70 毫秒
	startX, startY := 40.0+60.0*randRatio(), 30.0+40.0*randRatio()
	steps := 3 + randRatio()*2
	send := func(t input.DispatchMouseEventType, px, py float64, button input.MouseButton, count int64) error {
		_, err := cdp.Call(clickCtx, tgt, input.DispatchMouseEvent, input.DispatchMouseEventParams{
			Type:       t,
			X:          px,
			Y:          py,
			Button:     button,
			ClickCount: count,
		})
		return err
	}
	for i := 1.0; i <= steps; i++ {
		// 貝茲式趨近：每個中繼點落在起點與目標的插值附近，帶垂直抖動
		t2 := i / steps
		mx := startX + (x-startX)*t2 + (randRatio()-0.5)*14
		my := startY + (y-startY)*t2 + (randRatio()-0.5)*14
		if err := send(input.DispatchMouseEventTypeMouseMoved, mx, my, input.MouseButtonNone, 0); err != nil {
			return err
		}
		time.Sleep(time.Duration(20+randRatio()*50) * time.Millisecond)
	}
	// 最後一段精確落在目標上再按下；放開前的短暫停留模擬真人按住時長
	if err := send(input.DispatchMouseEventTypeMouseMoved, x, y, input.MouseButtonNone, 0); err != nil {
		return err
	}
	time.Sleep(time.Duration(60+randRatio()*120) * time.Millisecond)
	if err := send(input.DispatchMouseEventTypeMousePressed, x, y, input.MouseButtonLeft, 1); err != nil {
		return err
	}
	time.Sleep(time.Duration(40+randRatio()*80) * time.Millisecond)
	return send(input.DispatchMouseEventTypeMouseReleased, x, y, input.MouseButtonLeft, 1)
}

// randRatio 回傳 [0,1) 的偽隨機數，供點擊軌跡的偏移與等待時長取樣。
func randRatio() float64 {
	return rand.Float64()
}

// BrowserDownloadResult 為瀏覽器完成下載後的檔案資訊。
type BrowserDownloadResult struct {
	Path     string
	FileName string
	Bytes    int64
}

// LazyBrowserSession 延遲到第一次需要時才啟動 Chrome。同一個實例共用一個瀏覽器，
// 讓多檔任務不必逐檔重開；啟動失敗的原因會被記住，後續呼叫直接回報同一錯誤。
//
// 呼叫方常以「引擎啟用時才建立」的方式取得 *LazyBrowserSession，再把結果交給接收介面的參數；
// nil 指標一旦轉成介面就不再是 nil，因此方法必須容忍 nil 接收者。
type LazyBrowserSession struct {
	opts    BrowserOptions
	mu      sync.Mutex
	sess    BrowserSession
	started bool
	err     error
	closed  bool
}

// NewLazyBrowserSession 建立尚未啟動的瀏覽器工作階段；呼叫方結束時必須 Close。
func NewLazyBrowserSession(opt BrowserOptions) *LazyBrowserSession {
	return &LazyBrowserSession{opts: opt}
}

// WithPage 實作 BrowserSession。
func (l *LazyBrowserSession) WithPage(ctx context.Context, pageURL string, opts WithPageOptions, fn func(p *BrowserPage) error) error {
	if l == nil {
		return errors.New("external: 未建立瀏覽器工作階段（下載引擎未啟用瀏覽器）")
	}
	sess, err := l.session(ctx)
	if err != nil {
		return err
	}
	return sess.WithPage(ctx, pageURL, opts, fn)
}

// Version 實作 BrowserSession；尚未啟動時回傳空字串而不觸發啟動。
func (l *LazyBrowserSession) Version() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sess == nil {
		return ""
	}
	return l.sess.Version()
}

// Closed 回報工作階段是否已關閉（或從未建立）。
func (l *LazyBrowserSession) Closed() bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Close 實作 BrowserSession。
func (l *LazyBrowserSession) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.sess == nil {
		return nil
	}
	return l.sess.Close()
}

func (l *LazyBrowserSession) session(ctx context.Context) (BrowserSession, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, ErrBrowserClosed
	}
	if !l.started {
		sess, err := openChromeSession(ctx, l.opts, true)
		// 若為呼叫端提早取消（如等待名額時被中斷），不鎖死為永久失敗，下次仍可重試啟動
		if err != nil && errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil, err
		}
		l.started = true
		if err != nil {
			l.err = err
		} else if sess != nil {
			l.sess = sess
		}
	}
	return l.sess, l.err
}

// ChromeExitProbeURL 為探測瀏覽器網路出口的查詢頁面，與代理連通測試使用同一個端點。
const ChromeExitProbeURL = defaultIPSBGeoIPEndpoint

// ChromeProbeResult 為設定頁「測試 Chrome」的結果。
type ChromeProbeResult struct {
	OK        bool            `json:"ok"`
	Path      string          `json:"path"`
	Version   string          `json:"version"`
	Exit      *ChromeExitInfo `json:"exit,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	ElapsedMS int64           `json:"elapsed_ms"`
}

// ChromeExitInfo 為瀏覽器實際的網路出口；用來確認代理（含帳密認證）對瀏覽器確實生效。
type ChromeExitInfo struct {
	IP              string `json:"ip"`
	ASNOrganization string `json:"asn_organization,omitempty"`
	Country         string `json:"country,omitempty"`
	CountryCode     string `json:"country_code,omitempty"`
}

// ProbeChrome 啯動 Chrome 取得版本後立即關閉，用來確認執行檔可用的位置與版本。
// probeURL 非空時再以瀏覽器載入該出口查詢頁：Chrome 能啟動不代表能連外，
// 代理設定錯誤或帳密認證失敗只會在真正發出請求時顯現。
// 探測期間不佔用全域名額，因此工作中的下載不會讓設定頁的測試排隊。
func ProbeChrome(ctx context.Context, opt BrowserOptions, probeURL string) ChromeProbeResult {
	start := time.Now()
	res := ChromeProbeResult{Path: DescribeChromePath(opt.ExecPath)}
	sess, err := openChromeSession(ctx, opt, false)
	if err != nil {
		res.Error = redactProxyError(err, opt.ProxyURL).Error()
		res.ElapsedMS = time.Since(start).Milliseconds()
		return res
	}
	defer sess.Close()
	res.Version = sess.Version()

	if url := strings.TrimSpace(probeURL); url != "" {
		exit, err := probeChromeExit(ctx, sess, url)
		if err != nil {
			res.Error = fmt.Sprintf("Chrome 已啟動（%s），但無法完成出口查詢：%v", res.Version,
				redactProxyError(err, opt.ProxyURL))
			res.ElapsedMS = time.Since(start).Milliseconds()
			return res
		}
		res.Exit = exit
	}
	res.OK = true
	res.ElapsedMS = time.Since(start).Milliseconds()
	return res
}

// probeChromeExit 讓瀏覽器載入出口查詢頁並讀取其 JSON 內容。
func probeChromeExit(ctx context.Context, sess *chromeSession, probeURL string) (*ChromeExitInfo, error) {
	var text string
	err := sess.WithPage(ctx, probeURL, WithPageOptions{}, func(p *BrowserPage) error {
		raw, err := p.eval(ctx, "(document.querySelector('pre') || document.body).innerText")
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &text)
	})
	if err != nil {
		return nil, err
	}
	var wire struct {
		IP              string `json:"ip"`
		ASNOrganization string `json:"asn_organization"`
		Organization    string `json:"organization"`
		ISP             string `json:"isp"`
		Country         string `json:"country"`
		CountryCode     string `json:"country_code"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &wire); err != nil {
		return nil, errors.New("出口查詢頁面回應無法解析")
	}
	if strings.TrimSpace(wire.IP) == "" {
		return nil, errors.New("出口查詢頁面缺少 IP 欄位")
	}
	asnOrg := strings.TrimSpace(wire.ASNOrganization)
	if asnOrg == "" {
		asnOrg = firstNonEmpty(strings.TrimSpace(wire.Organization), strings.TrimSpace(wire.ISP))
	}
	return &ChromeExitInfo{
		IP:              strings.TrimSpace(wire.IP),
		ASNOrganization: asnOrg,
		Country:         strings.TrimSpace(wire.Country),
		CountryCode:     strings.TrimSpace(wire.CountryCode),
	}, nil
}

// DescribeChromePath 回報實際會使用的瀏覽器執行檔；找不到時回傳 chromedp 預設會嘗試的名稱。
func DescribeChromePath(execPath string) string {
	if p := strings.TrimSpace(execPath); p != "" {
		if found, err := exec.LookPath(p); err == nil {
			return found
		}
		return p
	}
	for _, cand := range chromeCandidates {
		if found, err := exec.LookPath(cand); err == nil {
			return found
		}
	}
	return "google-chrome"
}

// lookupChromeExec 確認瀏覽器執行檔存在：指定路徑時只認該路徑，
// 空值時按候選清單逐一探找；皆不可用時回 exec.ErrNotFound 供上游轉成安裝提示。
func lookupChromeExec(execPath string) (string, error) {
	if p := strings.TrimSpace(execPath); p != "" {
		if found, err := exec.LookPath(p); err == nil {
			return found, nil
		}
		return "", exec.ErrNotFound
	}
	for _, cand := range chromeCandidates {
		if found, err := exec.LookPath(cand); err == nil {
			return found, nil
		}
	}
	return "", exec.ErrNotFound
}

// chromeCandidates 依序列出 Linux 上自動偵測的瀏覽器，順序與 chromedp 內建的一致
// （本程式僅建構與部署於 Linux）。
var chromeCandidates = []string{
	"headless_shell", "headless-shell", "chromium", "chromium-browser",
	"google-chrome", "google-chrome-stable", "google-chrome-beta",
	"/usr/bin/google-chrome", "/usr/local/bin/chrome", "/snap/bin/chromium", "chrome",
}

type chromeProxy struct {
	flag     string // 進入 --proxy-server 的位址，絕不包含帳密
	username string
	password string
}

// parseChromeProxy 把代理 URL 拆成「進命令列的位址」與「經 CDP 回覆的帳密」。
func parseChromeProxy(raw string) (*chromeProxy, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if err := ValidateProxyURL(raw); err != nil {
		return nil, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("external: 代理位址格式錯誤: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "socks5h" {
		scheme = "socks5"
	}
	p := &chromeProxy{flag: scheme + "://" + u.Host}
	if u.User != nil {
		p.username = u.User.Username()
		p.password, _ = u.User.Password()
		if strings.HasPrefix(scheme, "socks") && (p.username != "" || p.password != "") {
			return nil, ErrChromeProxyAuthUnsupported
		}
	}
	return p, nil
}

func (p *chromeProxy) needsAuth() bool {
	return p != nil && (p.username != "" || p.password != "")
}

// chromeSession 為以本機 Chrome 程序實作的 BrowserSession。
type chromeSession struct {
	opts        BrowserOptions
	proxy       *chromeProxy
	dataDir     string
	display     *xvfbDisplay
	allocCtx    context.Context
	allocCancel context.CancelFunc
	rootCtx     context.Context
	cancel      context.CancelFunc
	version     string
	release     func()
	pageMu      sync.Mutex
	closed      atomic.Bool
	closeOnce   sync.Once
}

// openChromeSession 啟動 Chrome 並回報版本。takeSlot 為 true 時先取得全域名額，Close 時歸還。
func openChromeSession(ctx context.Context, opt BrowserOptions, takeSlot bool) (*chromeSession, error) {
	proxy, err := parseChromeProxy(opt.ProxyURL)
	if err != nil {
		return nil, err
	}
	if !opt.Headless {
		if _, err := lookupChromeExec(opt.ExecPath); err != nil {
			return nil, chromeStartError(opt.ExecPath, err, "")
		}
	}

	s := &chromeSession{opts: opt, proxy: proxy}
	if takeSlot {
		select {
		case chromeSlot <- struct{}{}:
			s.release = func() { <-chromeSlot }
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	releaseOnErr := func() {
		if s.release != nil {
			s.release()
			s.release = nil
		}
	}

	// 有頭模式的 Xvfb 延後至取得全域名額後才啟動，避免排隊中的呼叫提早開出多餘常駐 Xvfb
	var display *xvfbDisplay
	if !opt.Headless {
		display, err = startChromeDisplay(runtime.GOOS)
		if err != nil {
			releaseOnErr()
			return nil, err
		}
	}
	base := strings.TrimSpace(opt.DataDir)
	if base == "" {
		base = os.TempDir()
	}
	dataDir, err := os.MkdirTemp(base, "omniarchive-chrome-")
	if err != nil {
		display.stop()
		releaseOnErr()
		return nil, fmt.Errorf("external: 建立瀏覽器暫存目錄失敗: %w", err)
	}
	profileDir := filepath.Join(dataDir, "profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		display.stop()
		_ = os.RemoveAll(dataDir)
		releaseOnErr()
		return nil, fmt.Errorf("external: 建立瀏覽器設定檔目錄失敗: %w", err)
	}
	envVars, err := chromeSessionEnvForOS(runtime.GOOS, dataDir)
	if err != nil {
		display.stop()
		_ = os.RemoveAll(dataDir)
		releaseOnErr()
		return nil, fmt.Errorf("external: 初始化瀏覽器執行環境失敗: %w", err)
	}
	if display != nil {
		envVars = append(envVars, "DISPLAY="+display.name)
	}
	s.dataDir = dataDir
	s.display = display

	output := &cappedBuffer{limit: chromeStartupOutputLimit}
	allocOpts := append(slices.Clone(chromedp.DefaultExecAllocatorOptions[:]),
		// 以一般瀏覽器狀態載入頁面，不帶自動化旗標
		chromedp.Flag("enable-automation", false),
		chromedp.WindowSize(1280, 900),
		// 受限的核心環境（LXC／OpenVZ 未啟用使用者命名空間）無法使用沙箱
		chromedp.NoSandbox,
		chromedp.DisableGPU,
		chromedp.UserDataDir(profileDir),
		chromedp.CombinedOutput(output),
	)
	if !opt.Headless {
		// 有頭模式：由 startChromeDisplay 啟動 Xvfb 並經 chromedp.Env 傳入 DISPLAY。
		// 不使用 chromedp.VisibleWindow，因其內部 checkDisplay() 只查父行程 os.Getenv("DISPLAY")，
		// 會無視 chromedp.Env 注入的 DISPLAY 而誤報 ErrNoDisplay；改以等價旗標關閉無頭模式。
		allocOpts = append(allocOpts,
			chromedp.Flag("headless", false),
			chromedp.Flag("hide-scrollbars", false),
			chromedp.Flag("mute-audio", false),
			chromedp.Flag("start-maximized", true),
		)
	}
	if len(envVars) > 0 {
		allocOpts = append(allocOpts, chromedp.Env(envVars...))
	}
	if p := strings.TrimSpace(opt.ExecPath); p != "" {
		allocOpts = append(allocOpts, chromedp.ExecPath(p))
	}
	if proxy != nil {
		allocOpts = append(allocOpts, chromedp.ProxyServer(proxy.flag))
	}

	// 瀏覽器壽命由 Close 控制，不跟著單一下載的 context 取消
	s.allocCtx, s.allocCancel = chromedp.NewExecAllocator(context.WithoutCancel(ctx), allocOpts...)
	s.rootCtx, s.cancel = chromedp.NewContext(s.allocCtx)

	type started struct {
		version string
		err     error
	}
	ready := make(chan started, 1)
	go func() {
		var st started
		if ver, err := chromedp.CallBrowser(s.rootCtx, browser.GetVersion, cdp.Empty{}); err == nil {
			st.version = ver.Product
		} else {
			st.err = err
		}
		ready <- st
	}()
	select {
	case st := <-ready:
		if st.err != nil {
			_ = s.Close()
			return nil, chromeStartError(opt.ExecPath, st.err, output.String())
		}
		s.version = st.version
	case <-ctx.Done():
		_ = s.Close()
		// 等啟動程序收尾，避免它對已關閉的瀏覽器發出命令
		<-ready
		return nil, ctx.Err()
	}
	return s, nil
}

// chromeSessionEnvForOS 在類 Unix 系統上為 Chrome 子行程建立獨立可寫的 HOME／XDG 目錄。
// systemd 啟用 ProtectHome=yes 或服務帳號家目錄不可寫時，若未覆寫這些環境變數，
// Chrome 無法初始化 Crashpad 資料庫而以「chrome_crashpad_handler: --database is required」退出。
func chromeSessionEnvForOS(goos, dataDir string) ([]string, error) {
	if goos == "windows" {
		return nil, nil
	}
	configDir := filepath.Join(dataDir, "config")
	cacheDir := filepath.Join(dataDir, "cache")
	runtimeDir := filepath.Join(dataDir, "runtime")
	for _, dir := range []string{configDir, cacheDir, runtimeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return []string{
		"HOME=" + dataDir,
		"XDG_CONFIG_HOME=" + configDir,
		"XDG_CACHE_HOME=" + cacheDir,
		"XDG_RUNTIME_DIR=" + runtimeDir,
	}, nil
}

// ErrChromeNoDisplay 表示有頭模式無法建立顯示：系統缺少 Xvfb，且未設定 DISPLAY／WAYLAND_DISPLAY。
var ErrChromeNoDisplay = errors.New("external: 有頭瀏覽器無法取得顯示")

// xvfbDisplay 為本程序自行拉起的 Xvfb 虛擬顯示。Linux VPS 沒有實體顯示器，
// 有頭 Chrome 需要一個 X server 才能開窗；Cloudflare 的風險評估對有頭環境明顯寬鬆。
type xvfbDisplay struct {
	cmd    *exec.Cmd
	exited <-chan error // 背景 Wait 完成通知，避免重複呼叫 Wait
	lock   string       // 使用的 X lock 檔（/tmp/.X<N>-lock）
	sock   string       // 使用的 X11 Unix socket（/tmp/.X11-unix/X<N>），結束必須清除否則 48 次後耗盡
	name   string       // DISPLAY 值（:<N>）
}

// xvfbMu 序列化顯示號挑選與啟動，防止並發呼叫搶佔同一個 :N 互相誤刪 lock 檔。
var xvfbMu sync.Mutex

// xvfbDisplayRange 為願意嘗試的 X 顯示編號範圍；避開常見的 :0（實體顯示）與 :99
// （多數發行版的 xvfb 服務慣例），減少與既有 X server 相撞的機會。
var xvfbDisplayRange = [2]int{100, 147}

// startChromeDisplay 為有頭模式準備顯示：已可用的 DISPLAY／WAYLAND_DISPLAY 直接沿用；
// 否則在 Linux 上拉起一個 Xvfb。Windows 不支援有頭服務行程，直接回 ErrChromeNoDisplay。
func startChromeDisplay(goos string) (*xvfbDisplay, error) {
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return nil, nil // 沿用外部提供的顯示（Xvfb 服務或桌面環境）
	}
	if goos != "linux" {
		return nil, ErrChromeNoDisplay
	}
	xvfbPath, err := exec.LookPath("Xvfb")
	if err != nil {
		return nil, fmt.Errorf("%w：找不到 Xvfb，請安裝（Debian／Ubuntu：apt install xvfb），或改用無頭模式", ErrChromeNoDisplay)
	}
	xvfbMu.Lock()
	defer xvfbMu.Unlock()
	var lastErr string
	for n := xvfbDisplayRange[0]; n <= xvfbDisplayRange[1]; n++ {
		// Xvfb 固定在 /tmp 建立 lock 檔與 .X11-unix socket（不受 TMPDIR 影響）
		lock := filepath.Join("/tmp", fmt.Sprintf(".X%d-lock", n))
		sock := filepath.Join("/tmp", ".X11-unix", fmt.Sprintf("X%d", n))
		if _, err := os.Stat(lock); err == nil {
			continue
		}
		if _, err := os.Stat(sock); err == nil {
			continue
		}
		// -nolisten tcp：僅本機 socket，不對外監聽；-noreset：最後一個客戶端斷開後不重置
		var out cappedBuffer
		out.limit = 512
		cmd := exec.Command(xvfbPath, fmt.Sprintf(":%d", n),
			"-screen", "0", "1280x900x24", "-nolisten", "tcp", "-noreset")
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Start(); err != nil {
			lastErr = err.Error()
			continue
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		// 等 X socket 出現，確認這個編號確實可用而不是啟動後隨即退出
		ok := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case werr := <-exited:
				if msg := strings.TrimSpace(out.String()); msg != "" {
					lastErr = msg
				} else if werr != nil {
					lastErr = werr.Error()
				}
				deadline = time.Time{} // 立即跳出等待
			default:
				if _, err := os.Stat(sock); err == nil {
					ok = true
					deadline = time.Time{}
				} else {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}
		if !ok {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-exited:
			case <-time.After(time.Second):
			}
			_ = os.Remove(lock)
			_ = os.Remove(sock)
			continue
		}
		return &xvfbDisplay{cmd: cmd, exited: exited, lock: lock, sock: sock, name: fmt.Sprintf(":%d", n)}, nil
	}
	if lastErr != "" {
		return nil, fmt.Errorf("%w：Xvfb 啟動失敗（%s）", ErrChromeNoDisplay, lastErr)
	}
	return nil, fmt.Errorf("%w：Xvfb 啟動失敗，找不到可用的顯示編號", ErrChromeNoDisplay)
}

// stop 關閉 Xvfb 並清理 lock 與 .X11-unix socket 檔，避免 48 個顯示編號逐漸耗盡。
func (d *xvfbDisplay) stop() {
	if d == nil || d.cmd == nil || d.cmd.Process == nil {
		return
	}
	_ = d.cmd.Process.Signal(os.Interrupt)
	if d.exited != nil {
		select {
		case <-d.exited:
		case <-time.After(600 * time.Millisecond):
			_ = d.cmd.Process.Kill()
			select {
			case <-d.exited:
			case <-time.After(2 * time.Second):
			}
		}
	} else {
		_ = d.cmd.Process.Kill()
		_, _ = d.cmd.Process.Wait()
	}
	if d.lock != "" {
		_ = os.Remove(d.lock)
	}
	if d.sock != "" {
		_ = os.Remove(d.sock)
	}
}

// chromeStartError 把啟動失敗轉成帶安裝提示的錯誤；瀏覽器輸出保留尾段供診斷（例如缺少共享庫）。
func chromeStartError(execPath string, err error, output string) error {
	reason := err.Error()
	switch {
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		reason = "找不到執行檔 " + DescribeChromePath(execPath)
	case errors.Is(err, chromedp.ErrStartTimeout):
		reason = "瀏覽器已啟動但未在時限內回應"
	}
	detail := "（" + reason + "）"
	if tail := strings.TrimSpace(output); tail != "" {
		detail += "；瀏覽器輸出：" + tail
	}
	return fmt.Errorf("%w%s。請至「設定 → MediaFire」點「一鍵安裝並自動配置」，或手動安裝 Google Chrome 或 Chromium（Debian／Ubuntu：apt install chromium），亦可將下載引擎改為 http／auto",
		ErrChromeNotAvailable, detail)
}

// Version 實作 BrowserSession。
func (s *chromeSession) Version() string {
	if s == nil {
		return ""
	}
	return s.version
}

// Close 實作 BrowserSession。
func (s *chromeSession) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		// 先請瀏覽器優雅退出；若超過寬限時間仍未結束，由 AfterFunc 取消 allocator 強制終止程序。
		// 注意：chromedp.Cancel 內部已會呼叫根 context 的 cancel 並等待 c.allocated；
		// 瀏覽器從未啟動成功時 c.allocated 不會關閉而僅含 1 個權杖，不可再重複呼叫 s.cancel()，
		// 否則第二次讀取 c.allocated 會永久死鎖。
		cctx, cancel := context.WithTimeout(s.rootCtx, chromeCloseGrace)
		stopKill := context.AfterFunc(cctx, s.allocCancel)
		err := chromedp.Cancel(cctx)
		stopKill()
		cancel()
		if errors.Is(err, chromedp.ErrInvalidContext) {
			s.cancel()
		}
		s.allocCancel()
		removeAllRetry(s.dataDir)
		s.display.stop()
		if s.release != nil {
			s.release()
		}
	})
	return nil
}

// bindTabContext 從 tabCtx 衍生子 context 讓 chromedp 能定位目標分頁，
// 同時連動 callerCtx 的取消與截止時間，避免把單次逾時綁回瀏覽器根壽命。
func bindTabContext(callerCtx, tabCtx context.Context) (context.Context, context.CancelFunc) {
	var (
		out    context.Context
		cancel context.CancelFunc
	)
	if dl, ok := callerCtx.Deadline(); ok {
		out, cancel = context.WithDeadline(tabCtx, dl)
	} else {
		out, cancel = context.WithCancel(tabCtx)
	}
	stop := context.AfterFunc(callerCtx, cancel)
	return out, func() {
		stop()
		cancel()
	}
}

// bindTabContextWithDeadline 在 bindTabContext 基礎上再套用額外截止時間（取較早者）。
func bindTabContextWithDeadline(callerCtx, tabCtx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if dl, ok := callerCtx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	out, cancel := context.WithDeadline(tabCtx, deadline)
	stop := context.AfterFunc(callerCtx, cancel)
	return out, func() {
		stop()
		cancel()
	}
}

// WithPage 實作 BrowserSession（以 pageMu 串行化，避免併發分頁互相覆寫全域下載目錄）。
func (s *chromeSession) WithPage(ctx context.Context, pageURL string, opts WithPageOptions, fn func(p *BrowserPage) error) error {
	s.pageMu.Lock()
	defer s.pageMu.Unlock()
	if s.closed.Load() {
		return ErrBrowserClosed
	}
	tabCtx, closeTab := chromedp.NewContext(s.rootCtx)
	defer closeTab()

	// 分頁的首次 Do 會以傳入的 context 啟動 c.Target.run 訊息循環，
	// 絕不可傳入隨即取消的子 context（否則 cancelOpen 會立刻殺死整個分頁的 CDP 讀取協程）；
	// 必須傳 tabCtx 本身，並以獨立計時器與 AfterFunc 在逾時／取消時關閉分頁。
	openTimer := time.AfterFunc(chromeTabOpenTimeout, closeTab)
	stopCancel := context.AfterFunc(ctx, closeTab)
	err := chromedp.Do(tabCtx)
	openTimer.Stop()
	stopCancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("external: 瀏覽器無法開啟分頁: %w", err)
	}
	p := s.newPage(tabCtx)
	if s.proxy.needsAuth() {
		if err := s.answerProxyAuth(ctx, tabCtx); err != nil {
			return err
		}
	}

	deadline := time.Now().Add(s.opts.readyTimeout())
	var navErr error
	if pageURL != "" {
		navCtx, cancelNav := bindTabContextWithDeadline(ctx, tabCtx, deadline)
		navErr = chromedp.Do(navCtx, chromedp.Navigate(pageURL))
		cancelNav()
		if navErr != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if navErr != nil && opts.ReadySelector == "" {
			return fmt.Errorf("external: 瀏覽器無法載入頁面: %w", navErr)
		}
		// 人機驗證頁常以指令稿重新導向而中斷導航，有就緒元素可等時不在此回報導航錯誤
	}
	if opts.ReadySelector != "" {
		clicker := &challengeClicker{}
		if err := waitPageReady(ctx, tabCtx, p, opts.ReadySelector, opts.OnChallenge, clicker, deadline); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			descCtx, cancelDesc := context.WithTimeout(tabCtx, 5*time.Second)
			desc := describePage(descCtx, p)
			cancelDesc()
			return fmt.Errorf("%w：等待 %s 出現超過 %s（%s）%s", ErrBrowserPageNotReady, opts.ReadySelector,
				s.opts.readyTimeout(), desc, navNote(navErr))
		}
	}
	return fn(p)
}

// newPage 以目前分頁建立 BrowserPage，並把各能力接到 CDP。
func (s *chromeSession) newPage(tabCtx context.Context) *BrowserPage {
	tgt := chromedp.FromContext(tabCtx).Target
	var p *BrowserPage
	p = &BrowserPage{
		eval: func(ctx context.Context, expression string) ([]byte, error) {
			callCtx, cancel := bindTabContext(ctx, tabCtx)
			defer cancel()
			return chromedp.Run(callCtx, chromedp.Evaluate[[]byte](expression))
		},
		cookies: func(ctx context.Context, urls []string) ([]*network.Cookie, error) {
			callCtx, cancel := bindTabContext(ctx, tabCtx)
			defer cancel()
			res, err := cdp.Call(callCtx, tgt, network.GetCookies, network.GetCookiesParams{URLs: urls})
			return res.Cookies, err
		},
		click: func(ctx context.Context, selector string) error {
			callCtx, cancel := bindTabContext(ctx, tabCtx)
			defer cancel()
			return chromedp.Do(callCtx, chromedp.Click(chromedp.CSS(selector)))
		},
		download: func(ctx context.Context, req BrowserDownload) (BrowserDownloadResult, error) {
			return s.download(ctx, tabCtx, p, req)
		},
	}
	uaCtx, cancelUA := context.WithTimeout(tabCtx, 5*time.Second)
	if ua, err := chromedp.Run(uaCtx, chromedp.Evaluate[string]("navigator.userAgent")); err == nil {
		p.userAgent = ua
	}
	cancelUA()
	return p
}

// answerProxyAuth 讓分頁對代理的認證挑戰自動回覆帳密。Chrome 的命令列不接受代理帳密，
// 因此只以 --proxy-server 傳位址，認證改由 Fetch.authRequired 事件回覆。
// 必須先以 Listen 同步註冊監聽再呼叫 Fetch.enable，避免首個 RequestPaused 遺失導致頁面掛起；
// 事件回呼在讀取協程上執行，故 CDP 回覆以獨立 goroutine 發出。
func (s *chromeSession) answerProxyAuth(ctx, tabCtx context.Context) error {
	tgt := chromedp.FromContext(tabCtx).Target
	user, pass := s.proxy.username, s.proxy.password
	var (
		authMu       sync.Mutex
		authAttempts = make(map[fetch.RequestID]int)
	)
	if err := chromedp.Listen(tabCtx, func(ev any) {
		switch e := ev.(type) {
		case *fetch.EventRequestPaused:
			reqID := e.RequestID
			go func() {
				_, _ = cdp.Call(tabCtx, tgt, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: reqID})
			}()
		case *fetch.EventAuthRequired:
			reqID := e.RequestID
			isProxy := e.AuthChallenge != nil && e.AuthChallenge.Source == fetch.AuthChallengeSourceProxy
			go func() {
				resp := &fetch.AuthChallengeResponse{Response: fetch.AuthChallengeResponseResponseDefault}
				// 只代答代理的挑戰；單一請求最多嘗試 2 次，超過即中止避免帳密錯誤導致無限重試風暴
				if isProxy {
					authMu.Lock()
					authAttempts[reqID]++
					tries := authAttempts[reqID]
					authMu.Unlock()
					if tries <= 2 {
						resp = &fetch.AuthChallengeResponse{
							Response: fetch.AuthChallengeResponseResponseProvideCredentials,
							Username: user,
							Password: pass,
						}
					} else {
						resp = &fetch.AuthChallengeResponse{Response: fetch.AuthChallengeResponseResponseCancelAuth}
					}
				}
				_, _ = cdp.Call(tabCtx, tgt, fetch.ContinueWithAuth, fetch.ContinueWithAuthParams{
					RequestID:             reqID,
					AuthChallengeResponse: resp,
				})
			}()
		}
	}); err != nil {
		return fmt.Errorf("external: 瀏覽器無法註冊代理認證監聽: %w", err)
	}
	enableCtx, cancelEnable := bindTabContextWithDeadline(ctx, tabCtx, time.Now().Add(chromeTabOpenTimeout))
	defer cancelEnable()
	if _, err := chromedp.Call(enableCtx, fetch.Enable, fetch.EnableParams{HandleAuthRequests: boolPtr(true)}); err != nil {
		return fmt.Errorf("external: 瀏覽器無法啟用代理認證: %w", err)
	}
	return nil
}

// downloadEvent 統一兩種下載事件，來源可能是瀏覽器層或分頁層的訂閱。
type downloadEvent struct {
	guid     string
	filePath string
	name     string
	received int64
	total    int64
	state    browser.DownloadProgressState
	begun    bool
}

// download 讓目前分頁建立一個下載並等到完成。Browser.downloadProgress 可能以瀏覽器層事件送出，
// 也可能帶有分頁的 session ID，兩者的路由互斥，因此同時訂閱兩層以免漏接。
// ctx 掌控本次操作的取消與逾時；tabCtx 決定事件訂閱隨分頁結束。
func (s *chromeSession) download(ctx, tabCtx context.Context, p *BrowserPage, req BrowserDownload) (BrowserDownloadResult, error) {
	if strings.TrimSpace(req.DestDir) == "" {
		return BrowserDownloadResult{}, errors.New("external: 瀏覽器下載缺少目標目錄")
	}
	if req.URL == "" && req.ClickSelector == "" {
		return BrowserDownloadResult{}, errors.New("external: 瀏覽器下載缺少觸發方式")
	}

	// 訂閱必須同步註冊且早於觸發，事件才不會遺失
	events := make(chan downloadEvent, 256)
	listenCtx, stopListen := context.WithCancel(tabCtx)
	defer stopListen()
	pushEvent := func(ev any) {
		var de downloadEvent
		switch e := ev.(type) {
		case *browser.EventDownloadWillBegin:
			de = downloadEvent{guid: e.GUID, name: e.SuggestedFilename, begun: true}
		case *browser.EventDownloadProgress:
			de = downloadEvent{
				guid:     e.GUID,
				filePath: e.FilePath,
				received: int64(e.ReceivedBytes),
				total:    int64(e.TotalBytes),
				state:    e.State,
			}
		default:
			return
		}
		select {
		case events <- de:
		case <-listenCtx.Done():
		default:
			// 下載進度事件極密集時若通道暫滿，僅捨棄中間進度，絕不阻塞 CDP 讀取協程
			if de.begun || de.state == browser.DownloadProgressStateCompleted || de.state == browser.DownloadProgressStateCanceled {
				go func() {
					select {
					case events <- de:
					case <-listenCtx.Done():
					}
				}()
			}
		}
	}
	if err := chromedp.ListenBrowser(listenCtx, pushEvent); err != nil {
		return BrowserDownloadResult{}, fmt.Errorf("external: 無法監聽瀏覽器下載事件: %w", err)
	}
	if err := chromedp.Listen(listenCtx, pushEvent); err != nil {
		return BrowserDownloadResult{}, fmt.Errorf("external: 無法監聽分頁下載事件: %w", err)
	}

	behaviorCtx, cancelBehavior := bindTabContextWithDeadline(ctx, tabCtx, time.Now().Add(chromeTabOpenTimeout))
	_, err := chromedp.CallBrowser(behaviorCtx, browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior:      browser.SetDownloadBehaviorBehaviorAllow,
		DownloadPath:  req.DestDir,
		EventsEnabled: boolPtr(true),
	})
	cancelBehavior()
	if err != nil {
		return BrowserDownloadResult{}, fmt.Errorf("external: 瀏覽器無法設定下載行為: %w", err)
	}

	// 導航到附檔回應會建立下載而不離開頁面；頁面若隨之導航，求值可能因執行環境銷毀而回錯，
	// 屆時仍以是否出現下載事件判定成敗
	triggerByURL := func() error {
		tctx, tcancel := bindTabContextWithDeadline(ctx, tabCtx, time.Now().Add(chromeTabOpenTimeout))
		defer tcancel()
		_, err := chromedp.Run(tctx, chromedp.Evaluate[chromedp.Void]("location.assign("+jsString(req.URL)+")"))
		return err
	}
	triggerByClick := func() error {
		tctx, tcancel := context.WithTimeout(ctx, chromeTabOpenTimeout)
		defer tcancel()
		return p.click(tctx, req.ClickSelector)
	}
	trigger := triggerByURL
	if req.URL == "" {
		trigger = triggerByClick
	}
	triggerErr := trigger()

	var (
		guid     string
		name     string
		started  bool
		fallback bool
		last     = time.Now()
		ticker   = time.NewTicker(time.Second)
		grace    = time.NewTimer(chromeDownloadStartGrace)
	)
	defer ticker.Stop()
	defer grace.Stop()
	for {
		select {
		case <-ctx.Done():
			s.cancelDownload(tabCtx, guid)
			return BrowserDownloadResult{}, ctx.Err()

		case ev := <-events:
			// 只追蹤本次觸發的下載；頁面自行建立的其他下載予以忽略
			if guid != "" && ev.guid != guid {
				continue
			}
			switch {
			case ev.begun:
				guid, name = ev.guid, ev.name
			case ev.state == browser.DownloadProgressStateCanceled:
				s.cancelDownload(tabCtx, ev.guid)
				return BrowserDownloadResult{}, ErrBrowserDownloadCanceled
			case ev.state == browser.DownloadProgressStateCompleted:
				return s.finishDownload(ev, name, req)
			case ev.state == browser.DownloadProgressStateInProgress:
				if guid == "" {
					guid = ev.guid
				}
				started = true
				last = time.Now()
				if req.OnProgress != nil {
					req.OnProgress(ev.received, ev.total)
				}
			}

		case <-grace.C:
			if started {
				continue
			}
			// 以位址觸發卻沒有建立下載時，改以真實點擊頁面上的下載元素
			if req.URL != "" && req.ClickSelector != "" && !fallback {
				fallback = true
				if err := triggerByClick(); err == nil {
					grace.Reset(chromeDownloadStartGrace)
					continue
				} else {
					triggerErr = err
				}
			}
			descCtx, cancelDesc := context.WithTimeout(tabCtx, 5*time.Second)
			desc := describePage(descCtx, p)
			cancelDesc()
			return BrowserDownloadResult{}, fmt.Errorf("%w（%s）%s", ErrBrowserDownloadNotStarted,
				desc, causeNote(triggerErr))

		case <-ticker.C:
			if started && time.Since(last) > chromeDownloadStallLimit {
				s.cancelDownload(tabCtx, guid)
				return BrowserDownloadResult{}, fmt.Errorf("%w：%d 秒沒有進度", ErrBrowserDownloadStalled,
					int(chromeDownloadStallLimit/time.Second))
			}
		}
	}
}

func (s *chromeSession) finishDownload(ev downloadEvent, suggestedName string, req BrowserDownload) (BrowserDownloadResult, error) {
	path := ev.filePath
	if path == "" {
		path = findCompletedDownload(req.DestDir)
	}
	// 驗證下載檔案路徑確實落在預期 DestDir 之內，防止異常 CDP 路徑穿越
	if req.DestDir != "" && path != "" {
		absDir, derr := filepath.Abs(req.DestDir)
		absPath, perr := filepath.Abs(path)
		if derr == nil && perr == nil {
			rel, rerr := filepath.Rel(absDir, absPath)
			if rerr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
				return BrowserDownloadResult{}, errors.New("external: 瀏覽器回報的下載路徑超出允許目錄，已拒絕搬移")
			}
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		return BrowserDownloadResult{}, fmt.Errorf("external: 瀏覽器回報下載完成但找不到檔案: %w", err)
	}
	if req.OnProgress != nil {
		req.OnProgress(st.Size(), st.Size())
	}
	return BrowserDownloadResult{
		Path:     path,
		FileName: firstNonEmpty(sanitizeDirectName(suggestedName), sanitizeDirectName(filepath.Base(path))),
		Bytes:    st.Size(),
	}, nil
}

// cancelDownload 盡力中止進行中的下載；失敗不影響主流程。
func (s *chromeSession) cancelDownload(tabCtx context.Context, guid string) {
	if guid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(tabCtx), 2*time.Second)
	defer cancel()
	_, _ = chromedp.CallBrowser(ctx, browser.CancelDownload, browser.CancelDownloadParams{GUID: guid})
}

// findCompletedDownload 在下載目錄中找出已完成的檔案：Chrome 未回報路徑，或該平台不保證提供路徑時使用。
func findCompletedDownload(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestSize := "", int64(-1)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() || strings.HasSuffix(e.Name(), ".crdownload") {
			continue
		}
		if info.Size() > bestSize {
			best, bestSize = filepath.Join(dir, e.Name()), info.Size()
		}
	}
	return best
}

// BrowserPage 為工作階段中的一個分頁，僅能在 WithPage 的回呼內使用。
type BrowserPage struct {
	userAgent string
	eval      func(ctx context.Context, expression string) ([]byte, error)
	cookies   func(ctx context.Context, urls []string) ([]*network.Cookie, error)
	click     func(ctx context.Context, selector string) error
	download  func(ctx context.Context, req BrowserDownload) (BrowserDownloadResult, error)
}

// EvalJSON 在頁面執行運算式，並把 JSON 結果解碼到 out；運算式必須回傳可序列化的值。
func (p *BrowserPage) EvalJSON(ctx context.Context, expression string, out any) error {
	raw, err := p.eval(ctx, expression)
	if err != nil {
		return fmt.Errorf("external: 頁面腳本執行失敗: %w", err)
	}
	if len(raw) == 0 {
		return errors.New("external: 頁面腳本未回傳結果")
	}
	return json.Unmarshal(raw, out)
}

// CookieHeader 回傳適用於這些位址的 Cookie，組成 HTTP 請求標頭格式；同名 Cookie 只保留一筆。
func (p *BrowserPage) CookieHeader(ctx context.Context, urls ...string) (string, error) {
	list, err := p.cookies(ctx, urls)
	if err != nil {
		return "", fmt.Errorf("external: 讀取頁面 Cookie 失敗: %w", err)
	}
	seen := make(map[string]bool, len(list))
	var parts []string
	for _, c := range list {
		if c == nil || c.Name == "" || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; "), nil
}

// UserAgent 回傳頁面的 navigator.userAgent；取不到時為空字串。
func (p *BrowserPage) UserAgent() string {
	return p.userAgent
}

// Location 回報分頁目前的位址；頁面已關閉或仍在導航時回傳空字串。
func (p *BrowserPage) Location(ctx context.Context) string {
	var loc string
	if err := p.EvalJSON(ctx, "location.href", &loc); err != nil {
		return ""
	}
	return loc
}

// Click 以真實滑鼠事件點擊頁面上的元素。
func (p *BrowserPage) Click(ctx context.Context, selector string) error {
	if err := p.click(ctx, selector); err != nil {
		return fmt.Errorf("external: 點擊頁面元素 %s 失敗: %w", selector, err)
	}
	return nil
}

// Download 讓瀏覽器下載 req 指定的檔案到 DestDir，並在完成後回報檔案資訊。
func (p *BrowserPage) Download(ctx context.Context, req BrowserDownload) (BrowserDownloadResult, error) {
	return p.download(ctx, req)
}

// waitPageReady 輪詢到就緒元素出現，期間自動處理 Cloudflare 人機驗證：
// 偵測到挑戰容器時以 CDP 輸入事件點擊核取方塊（最多 challengeClickAttempts 次），
// 點擊後回到就緒輪詢觀察挑戰是否消失。輪詢由這端發起而不交給頁面內的指令稿，
// 因此能跨越人機驗證通過後的重新導向；導航期間的求值失敗屬預期而予以忽略。
func waitPageReady(ctx context.Context, tabCtx context.Context, p *BrowserPage, selector string,
	onChallenge func(attempt int), clicker *challengeClicker, deadline time.Time) error {
	expr := "!!document.querySelector(" + jsString(selector) + ")"
	// 已達點擊上限仍存在挑戰：不再點擊，靜待其自行通過或逾時（Turnstile 常在
	// 數次失敗後改為無需點擊的循環檢查）
	clickedOut := false
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return ErrBrowserPageNotReady
		}
		evalTimeout := min(rem, 5*time.Second)
		evalCtx, cancelEval := context.WithTimeout(ctx, evalTimeout)
		var ok bool
		err := p.EvalJSON(evalCtx, expr, &ok)
		cancelEval()
		probeCtx, cancelProbe := context.WithTimeout(ctx, min(rem, 5*time.Second))
		rect := probeChallenge(probeCtx, p)
		cancelProbe()
		if err == nil && ok {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := tabCtx.Err(); err != nil {
			return fmt.Errorf("external: 瀏覽器工作階段已中止: %w", err)
		}
		if rect.Present && !clickedOut {
			if clicker.attempts >= challengeClickAttempts {
				clickedOut = true
			} else {
				clicker.attempts++
				if onChallenge != nil {
					onChallenge(clicker.attempts)
				}
				// 點擊前先稍作停頓：挑戰剛出現時核取方塊可能尚未就緒
				waitCtx, cancelWait := context.WithTimeout(ctx, time.Duration(800+randRatio()*2200)*time.Millisecond)
				<-waitCtx.Done()
				cancelWait()
				clkCtx, cancelClk := context.WithTimeout(ctx, 20*time.Second)
				if cerr := clicker.clickChallenge(clkCtx, tabCtx, p, rect); cerr != nil {
					cancelClk()
					if ctx.Err() != nil {
						return ctx.Err()
					}
					// 點擊派發失敗不視為致命：挑戰可能自行通過或下次輪詢再試
				}
				cancelClk()
				continue
			}
		}
		if !time.Now().Before(deadline) {
			return ErrBrowserPageNotReady
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(chromeReadyPollInterval):
		}
	}
}

// challengeClickAttempts 為單次頁面就緒等待內的自動點擊上限；超過後靜待挑戰
// 自行完成（Turnstile 通過一次點擊通常即結案，連續失敗多為 IP 風控問題）。
const challengeClickAttempts = 3

// describePage 取得頁面標題與位址，供就緒逾時的錯誤訊息指出停在哪個畫面。
func describePage(ctx context.Context, p *BrowserPage) string {
	var info struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if err := p.EvalJSON(ctx, "({title: document.title, url: location.href})", &info); err != nil {
		return "無法讀取頁面狀態"
	}
	info.Title, info.URL = strings.TrimSpace(info.Title), strings.TrimSpace(info.URL)
	switch {
	case info.Title == "" && info.URL == "":
		return "空白頁面"
	case info.Title == "":
		return "位址 " + info.URL
	case info.URL == "":
		return "標題 " + info.Title
	}
	return "標題 " + info.Title + "，位址 " + info.URL
}

func navNote(err error) string {
	if err == nil {
		return ""
	}
	return "；導航回報：" + err.Error()
}

func causeNote(err error) string {
	if err == nil {
		return ""
	}
	return "：" + err.Error()
}

// jsString 把字串轉成可內嵌於 JavaScript 的字面值。
func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func boolPtr(v bool) *bool { return &v }

// cappedBuffer 為執行緒安全且只保留尾段資料的緩衝區，用來收集瀏覽器啟動輸出以便診斷。
type cappedBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = b.buf[len(b.buf)-b.limit:]
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// removeAllRetry 刪除目錄並重試：Chrome 的子程序可能在主程序退出後短暫持有檔案。
func removeAllRetry(dir string) {
	for range 10 {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}
