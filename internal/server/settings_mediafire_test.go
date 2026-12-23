package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/external"
)

// 回歸：MediaFire 瀏覽器下載的四個設定須能經 PUT 寫入並由 GET 回讀，未設定時顯示預設值。
func TestMediaFireSettingsRoundTrip(t *testing.T) {
	s := newSettingsTestServer(t)

	view := getSettings(t, s)
	if view.External.MediaFireEngine != "chrome" || view.External.MediaFireChromeMode != "browser" ||
		view.External.MediaFireChromePath != "" || view.External.MediaFireBrowserTimeout != 90 {
		t.Fatalf("未設定時應回報預設值，得 engine=%q mode=%q path=%q timeout=%d",
			view.External.MediaFireEngine, view.External.MediaFireChromeMode,
			view.External.MediaFireChromePath, view.External.MediaFireBrowserTimeout)
	}

	putSettings(t, s, map[string]any{
		keyMediaFireEngine:       " AUTO ",
		keyMediaFireChromeMode:   "Hybrid",
		keyMediaFireChromePath:   " /usr/bin/chromium ",
		keyMediaFireReadyTimeout: 120,
	})
	view = getSettings(t, s)
	if view.External.MediaFireEngine != "auto" || view.External.MediaFireChromeMode != "hybrid" ||
		view.External.MediaFireChromePath != "/usr/bin/chromium" || view.External.MediaFireBrowserTimeout != 120 {
		t.Fatalf("設定未回讀或未正規化，得 engine=%q mode=%q path=%q timeout=%d",
			view.External.MediaFireEngine, view.External.MediaFireChromeMode,
			view.External.MediaFireChromePath, view.External.MediaFireBrowserTimeout)
	}
}

// 白名單必須擋下不合法的引擎名稱與超出範圍的逾時，避免錯誤的設定進入 settings 表。
func TestValidateSettingEntryMediaFireSettings(t *testing.T) {
	bad := []struct{ key, raw string }{
		{keyMediaFireEngine, `"bogus"`},
		{keyMediaFireEngine, `123`},
		{keyMediaFireEngine, `""`},
		{keyMediaFireChromeMode, `"chrome"`},
		{keyMediaFireChromeMode, `""`},
		{keyMediaFireReadyTimeout, `9`},
		{keyMediaFireReadyTimeout, `601`},
		{keyMediaFireReadyTimeout, `"120"`},
		{keyMediaFireReadyTimeout, `90.5`},
	}
	for _, c := range bad {
		if _, err := validateSettingEntry(c.key, json.RawMessage(c.raw)); err == nil {
			t.Errorf("設定 %s=%s 應被拒絕", c.key, c.raw)
		}
	}
	good := []struct{ key, raw, want string }{
		{keyMediaFireEngine, `" Chrome "`, `"chrome"`},
		{keyMediaFireEngine, `"HTTP"`, `"http"`},
		{keyMediaFireChromeMode, `"HYbrid"`, `"hybrid"`},
		{keyMediaFireChromeMode, `"browser"`, `"browser"`},
		{keyMediaFireReadyTimeout, `10`, `10`},
		{keyMediaFireReadyTimeout, `600`, `600`},
		{keyMediaFireChromePath, `""`, `""`},
		{keyMediaFireChromePath, `"/usr/bin/chromium"`, `"/usr/bin/chromium"`},
	}
	for _, c := range good {
		got, err := validateSettingEntry(c.key, json.RawMessage(c.raw))
		if err != nil || got != c.want {
			t.Errorf("設定 %s=%s 應正規化為 %s，得 %q err=%v", c.key, c.raw, c.want, got, err)
		}
	}
}

// 解析入口的工作階段必須在請求結束、呼叫清理函式時才關閉：提早在組裝選項時關閉，
// 會讓解析一律得到「工作階段已關閉」。引擎為 http 時不建立工作階段，逾時也不延長。
func TestMediaFireResolveOptionsSessionLifecycle(t *testing.T) {
	s := newSettingsTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/mediafire/resolve", nil)

	opt, cleanup := s.mediaFireResolveOptions(req, "http://127.0.0.1:8080")
	if opt.Engine != external.MediaFireEngineChrome || opt.Browser == nil {
		t.Fatalf("預設引擎應為 chrome 並建立工作階段，得 engine=%q browser=%v", opt.Engine, opt.Browser)
	}
	sess, ok := opt.Browser.(*external.LazyBrowserSession)
	if !ok {
		t.Fatalf("解析入口應使用可延遲啟動的工作階段，得 %T", opt.Browser)
	}
	if sess.Closed() {
		t.Fatal("組裝選項時不得關閉工作階段")
	}
	cleanup()
	if !sess.Closed() {
		t.Fatal("清理函式必須關閉工作階段")
	}
	cleanup() // 重複呼叫不得 panic

	putSettings(t, s, map[string]any{keyMediaFireEngine: "http"})
	opt, cleanup = s.mediaFireResolveOptions(req, "http://127.0.0.1:8080")
	defer cleanup()
	if opt.Engine != external.MediaFireEngineHTTP || opt.Browser != nil {
		t.Fatalf("http 引擎不應建立工作階段，得 engine=%q browser=%v", opt.Engine, opt.Browser)
	}
	if got := s.mediaFireSettings(req.Context()).ResolveTimeout(30 * time.Second); got != 30*time.Second {
		t.Fatalf("http 引擎不應延長解析逾時，得 %v", got)
	}
}

// 「測試 Chrome」端點在 Chrome 無法啟動時回報可行動的訊息，且不得帶出代理帳密；
// 指定的代理不存在時回 404。以不存在的執行檔路徑觸發失敗，因此不需要安裝 Chrome。
func TestHandleSettingsBrowserTestFailures(t *testing.T) {
	s := newSettingsTestServer(t)
	putSettings(t, s, map[string]any{
		"external.proxies": []map[string]any{
			{"id": "p1", "name": "測試代理", "url": "http://proxy-user:proxy-secret@127.0.0.1:1"},
		},
	})
	missingChrome := filepath.Join(t.TempDir(), "no-such-chrome")

	call := func(body map[string]any) (int, external.ChromeProbeResult) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.handleSettingsBrowserTest(rec, httptest.NewRequest(http.MethodPost, "/api/settings/browser/test", strings.NewReader(string(raw))))
		if rec.Code != http.StatusOK {
			return rec.Code, external.ChromeProbeResult{}
		}
		var res external.ChromeProbeResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("回應格式錯誤: %v（%s）", err, rec.Body.String())
		}
		return rec.Code, res
	}

	if code, _ := call(map[string]any{"path": missingChrome, "proxy_id": "nope"}); code != http.StatusNotFound {
		t.Fatalf("指定的代理不存在時應回 404，得 %d", code)
	}
	code, res := call(map[string]any{"path": missingChrome, "proxy_id": "p1"})
	if code != http.StatusOK || res.OK {
		t.Fatalf("Chrome 無法啟動時應回 ok=false，得 code=%d res=%+v", code, res)
	}
	if !strings.Contains(res.Error, "找不到執行檔") || !strings.Contains(res.Error, missingChrome) {
		t.Fatalf("失敗訊息應指出找不到的執行檔，得: %s", res.Error)
	}
	if strings.Contains(res.Error, "proxy-secret") || strings.Contains(res.Error, "proxy-user") {
		t.Fatalf("失敗訊息不得帶出代理帳密: %s", res.Error)
	}
	if res.Path != missingChrome {
		t.Fatalf("應回報實際嘗試的執行檔，得 %q", res.Path)
	}

	// 未帶 path 時沿用已保存的 chrome_path
	putSettings(t, s, map[string]any{keyMediaFireChromePath: missingChrome})
	_, res = call(map[string]any{})
	if res.OK || res.Path != missingChrome {
		t.Fatalf("未帶 path 時應沿用已保存的路徑，得 %+v", res)
	}
}

func TestHandleSettingsBrowserStatusAndManagedCleanup(t *testing.T) {
	s := newSettingsTestServer(t)
	s.cfg.Storage.DataDir = t.TempDir()

	// 先模擬原引擎為 http，套用自動配置後應寫入路徑並切回 chrome 引擎
	putSettings(t, s, map[string]any{keyMediaFireEngine: "http"})
	managedBin := filepath.Join(external.ChromeManagedDir(s.cfg.Storage.DataDir), "current", "chrome")
	if err := os.MkdirAll(filepath.Dir(managedBin), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedBin, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	metaRaw, _ := json.Marshal(external.ManagedChromeInfo{
		Variant:  external.ChromeVariantChrome,
		Version:  "159.0.0.0",
		Platform: "linux64",
		ExecPath: managedBin,
	})
	if err := os.WriteFile(filepath.Join(external.ChromeManagedDir(s.cfg.Storage.DataDir), "managed.json"), metaRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.applyInstalledChromeSettings(context.Background(), managedBin, external.ManagedChromeInfo{
		Variant:  external.ChromeVariantChrome,
		Version:  "159.0.0.0",
		Platform: "linux64",
		ExecPath: managedBin,
	}); err != nil {
		t.Fatalf("applyInstalledChromeSettings 失敗：%v", err)
	}

	got := s.mediaFireSettings(context.Background())
	if got.ExecPath != managedBin || got.Engine != external.MediaFireEngineChrome {
		t.Fatalf("自動配置應更新 chrome_path 與 engine=chrome，得 %+v", got)
	}

	rec := httptest.NewRecorder()
	s.handleSettingsBrowserStatus(rec, httptest.NewRequest(http.MethodGet, "/api/settings/browser/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status 應回 200，得 %d", rec.Code)
	}
	var view external.ChromeStatusView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Available || view.ManagedPath != managedBin || view.ManagedVersion != "159.0.0.0" {
		t.Fatalf("狀態回應不符：%+v", view)
	}

	// 移除託管版應同時清空指向該目錄的 mediafire.chrome_path
	delRec := httptest.NewRecorder()
	s.handleSettingsBrowserManagedDelete(delRec, httptest.NewRequest(http.MethodDelete, "/api/settings/browser/managed", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete 應回 200，得 %d (%s)", delRec.Code, delRec.Body.String())
	}
	if gotAfter := s.mediaFireSettings(context.Background()); gotAfter.ExecPath != "" {
		t.Fatalf("移除託管版後應清空原本指向託管目錄的路徑，得 %q", gotAfter.ExecPath)
	}
}
