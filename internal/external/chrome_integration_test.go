package external

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// chromeIntegrationSite 提供貼近 MediaFire 的測試站台：頁面先顯示檢查畫面，
// 由指令稿在延遲後才插入下載按鈕，模擬人機驗證通過後才出現可下載元素；
// neverReady 為 true 時按鈕永遠不出現；challenge 為 true 時先插入 Cloudflare
// Turnstile 風格的挑戰容器，收到真實滑鼠點擊後才視為通過並插入下載按鈕。
func chromeIntegrationSite(t *testing.T, authMode string, neverReady, challenge bool) *httptest.Server {
	t.Helper()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 24<<10) // 384 KiB，足以產生進度事件
	insert := `document.body.innerHTML = '<a id="downloadButton" href="/cdn/report.bin"><span class="dl-btn-label" title="report.zip">Download</span></a>';`
	if neverReady {
		insert = `/* 人機驗證始終未通過 */`
	}
	if challenge {
		// 挑戰容器：真實滑鼠事件（isTrusted）按下核取方塊區域才通過；
		// 以 pointerdown 記錄座標，供斷言點擊落在核取方塊的預期區域內
		insert = `window.__clicks = [];
			const box = document.createElement('div');
			box.className = 'cf-turnstile';
			box.style.cssText = 'width:300px;height:65px;margin:40px';
			box.addEventListener('pointerdown', function (e) { window.__clicks.push([e.clientX, e.clientY, e.isTrusted]); });
			document.body.appendChild(box);
			document.addEventListener('pointerdown', function (e) {
				if (e.isTrusted && e.target === box) {
					box.remove();
					document.body.innerHTML = '<a id="downloadButton" href="/cdn/report.bin"><span class="dl-btn-label" title="report.zip">Download</span></a>';
				}
			});`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/geoip":
			// 出口查詢頁：以本機站台代替 ip.sb，內容為文件保留的範例位址
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ip":"203.0.113.7","asn_organization":"Example ASN","country":"Taiwan","country_code":"TW"}`))
		case strings.HasPrefix(r.URL.Path, "/api/1.5/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"result":"Error","message":"unknown quickkey"}}`))
		case strings.HasPrefix(r.URL.Path, "/file/"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Set-Cookie", "mf_session=integration; Path=/")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>report.zip - MediaFire</title></head><body>` +
				`<h1>Checking your browser</h1><script>setTimeout(function () { ` + insert + ` }, 500);</script></body></html>`))
		case r.URL.Path == "/cdn/report.bin":
			allowed := true
			switch authMode {
			case "cookie":
				allowed = strings.Contains(r.Header.Get("Cookie"), "mf_session=integration") &&
					strings.Contains(r.Header.Get("User-Agent"), "Chrome")
			case "browser":
				allowed = r.Header.Get("Sec-Fetch-Dest") != ""
			}
			if !allowed {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="report.bin"`)
			http.ServeContent(w, r, "report.bin", time.Time{}, bytes.NewReader(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestChromeIntegration 以本機真實的 Chrome 驗證瀏覽器流程：跨導航的就緒等待、下載事件的接收、
// 檔案落地與 hybrid 的 Cookie／UA 傳遞。需設定 OMNIARCHIVE_CHROME_TEST=1 並安裝 Chrome／Chromium，CI 預設跳過。
func TestChromeIntegration(t *testing.T) {
	if os.Getenv("OMNIARCHIVE_CHROME_TEST") == "" {
		t.Skip("設定 OMNIARCHIVE_CHROME_TEST=1 以執行（需本機安裝 Chrome／Chromium）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	probe := ProbeChrome(ctx, BrowserOptions{DataDir: t.TempDir(), ReadyTimeout: 20 * time.Second}, "")
	if !probe.OK {
		t.Fatalf("Chrome 探測失敗: %+v", probe)
	}
	if probe.Exit != nil {
		t.Fatalf("未指定出口查詢頁時不應有出口資訊，得 %+v", probe.Exit)
	}
	t.Logf("Chrome 探測成功: path=%s version=%s elapsed=%dms", probe.Path, probe.Version, probe.ElapsedMS)

	dataDir := t.TempDir()
	sess, err := openChromeSession(ctx, BrowserOptions{DataDir: dataDir, ReadyTimeout: 20 * time.Second}, true)
	if err != nil {
		t.Fatalf("啟動 Chrome 失敗: %v", err)
	}
	defer sess.Close()
	if !strings.Contains(sess.Version(), "Chrome") {
		t.Fatalf("版本應來自真實瀏覽器，得 %q", sess.Version())
	}

	download := func(name string, site *httptest.Server, mode string) (*DirectResult, []byte) {
		t.Helper()
		part := filepath.Join(t.TempDir(), name+".part")
		var stages []string
		var progressCalls atomic.Int64
		res, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
			PageURL:      site.URL + "/file/int0000000001",
			PartPath:     part,
			AllowPrivate: true,
			Engine:       MediaFireEngineChrome,
			ChromeMode:   mode,
			Browser:      sess,
			OnStage:      func(stage string) { stages = append(stages, stage) },
			OnProgress:   func(done, total int64) { progressCalls.Add(1) },
		})
		if err != nil {
			t.Fatalf("%s 下載失敗: %v", name, err)
		}
		got, err := os.ReadFile(part)
		if err != nil {
			t.Fatalf("%s 讀取 .part 失敗: %v", name, err)
		}
		if int64(len(got)) != res.Bytes || len(got) < 300<<10 {
			t.Fatalf("%s 下載內容不完整: bytes=%d result=%+v", name, len(got), res)
		}
		t.Logf("%s 完成: stages=%v progress=%d file=%q", name, stages, progressCalls.Load(), res.FileName)
		// 暫存目錄不得留下
		if entries, _ := os.ReadDir(filepath.Dir(part)); len(entries) != 1 {
			t.Fatalf("%s 完成後只應留下 .part，得 %d 個項目", name, len(entries))
		}
		return res, got
	}

	// 1. browser：頁面在指令稿執行後才出現按鈕，檔案由瀏覽器下載後落地
	open := chromeIntegrationSite(t, "", false, false)
	first, firstData := download("browser", open, MediaFireChromeModeBrowser)

	// 2. 同一工作階段再開一個分頁：分頁關閉後瀏覽器仍可繼續使用
	second, secondData := download("browser-again", open, MediaFireChromeModeBrowser)
	if !bytes.Equal(firstData, secondData) || first.FileName != second.FileName {
		t.Fatalf("同一工作階段的兩次下載應一致: %q vs %q", first.FileName, second.FileName)
	}

	// 2b. 探測的出口查詢：從頁面讀出出口資訊；查詢頁載入失敗時不得回報成功
	exitProbe := ProbeChrome(ctx, BrowserOptions{DataDir: t.TempDir(), ReadyTimeout: 20 * time.Second}, open.URL+"/geoip")
	if !exitProbe.OK || exitProbe.Exit == nil || exitProbe.Exit.IP != "203.0.113.7" ||
		exitProbe.Exit.ASNOrganization != "Example ASN" || exitProbe.Exit.CountryCode != "TW" {
		t.Fatalf("探測應回報瀏覽器的出口資訊，得: %+v", exitProbe)
	}
	badProbe := ProbeChrome(ctx, BrowserOptions{DataDir: t.TempDir(), ReadyTimeout: 20 * time.Second},
		"http://127.0.0.1:1/geoip")
	if badProbe.OK || badProbe.Version == "" || !strings.Contains(badProbe.Error, "無法完成出口查詢") {
		t.Fatalf("出口查詢失敗時應回報失敗並保留版本，得: %+v", badProbe)
	}

	// 3. hybrid：以頁面 Cookie 與 navigator.userAgent 送 HTTP 下載
	download("hybrid", chromeIntegrationSite(t, "cookie", false, false), MediaFireChromeModeHybrid)

	// 4. hybrid 被拒後回退 browser：CDN 只接受瀏覽器才會送出的 Sec-Fetch 標頭
	download("hybrid-fallback", chromeIntegrationSite(t, "browser", false, false), MediaFireChromeModeHybrid)

	// 4b. Cloudflare 挑戰：頁面先出現 Turnstile 風格容器，自動點擊後才插入下載按鈕
	challengeSite := chromeIntegrationSite(t, "browser", false, true)
	challengeStages := []string{}
	challengePart := filepath.Join(t.TempDir(), "challenge.part")
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      challengeSite.URL + "/file/chlng00000001",
		PartPath:     challengePart,
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeBrowser,
		Browser:      sess,
		OnStage:      func(stage string) { challengeStages = append(challengeStages, stage) },
	}); err != nil {
		t.Fatalf("挑戰自動點擊流程失敗: %v", err)
	}
	if raw, err := os.ReadFile(challengePart); err != nil || len(raw) < 300<<10 {
		t.Fatalf("挑戰流程應完成下載: read err=%v len=%d", err, len(raw))
	}
	// 就緒輪詢探測到 .cf-turnstile 容器 → 派發真實滑鼠事件 → 頁面插入下載按鈕。
	// 通過的證據就是下載本身：容器不點掉，下載按鈕永遠不會出現。
	var sawChallengeStage bool
	for _, s := range challengeStages {
		if strings.Contains(s, "自動點擊核取方塊") {
			sawChallengeStage = true
		}
	}
	if !sawChallengeStage {
		t.Fatalf("挑戰流程應回報自動點擊階段，得 stages=%v", challengeStages)
	}
	t.Logf("挑戰流程完成: stages=%v", challengeStages)

	// 5. 人機驗證始終未通過：回報未就緒並指出停在哪個畫面
	part := filepath.Join(t.TempDir(), "never.part")
	_, err = DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      chromeIntegrationSite(t, "", true, false).URL + "/file/never00000001",
		PartPath:     part,
		AllowPrivate: true,
		Engine:       MediaFireEngineChrome,
		ChromeMode:   MediaFireChromeModeBrowser,
		Browser:      sess,
	})
	if !errors.Is(err, ErrBrowserPageNotReady) {
		t.Fatalf("按鈕始終未出現應回報未就緒，得: %v", err)
	}
	if !strings.Contains(err.Error(), "report.zip") {
		t.Fatalf("未就緒的錯誤應指出停留的頁面標題，得: %v", err)
	}
	if _, statErr := os.Stat(part); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("未就緒時不得留下 .part，得 stat err=%v", statErr)
	}
	t.Logf("未就緒錯誤: %v", err)

	// 6. 關閉後釋放資源，且暫存的使用者資料目錄已清除
	if err := sess.Close(); err != nil {
		t.Fatalf("關閉工作階段失敗: %v", err)
	}
	if err := sess.WithPage(ctx, "", WithPageOptions{}, func(*BrowserPage) error { return nil }); !errors.Is(err, ErrBrowserClosed) {
		t.Fatalf("關閉後應拒絕開啟分頁，得: %v", err)
	}
	// select 取號不得受阻：名額已歸還
	select {
	case chromeSlot <- struct{}{}:
		<-chromeSlot
	default:
		t.Fatal("關閉工作階段後全域名額應已歸還")
	}
	if entries, _ := os.ReadDir(dataDir); len(entries) != 0 {
		t.Fatalf("關閉後暫存的使用者資料目錄應清除，得 %d 個項目", len(entries))
	}
}
