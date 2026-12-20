package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 沙盒子進程的請求/回應契約：父進程與子進程唯一的介面是 JSON，
// 任一端的欄位改名都會讓整條鏈路靜默失效，因此以測試釘住。
func TestSandboxRequestResponseRoundTrip(t *testing.T) {
	// 用不發網路的腳本：這裡驗證的是父子進程的 JSON 契約，不是外部 API。
	offlineScript := `registerParser({
		metadata: { name: "offline", version: "1.0.0", apiVersion: "1" },
		canHandle: function(url) { return url.indexOf("example.com") >= 0; },
		parse: function(url) {
			return { title: "demo", resources: [{ url: "https://cdn.example.com/a.jpg", filename: "a.jpg" }] };
		}
	});`
	req := SandboxRequest{
		Script:       offlineScript,
		TargetURL:    "https://example.com/post/1",
		ProxyURL:     "",
		Timeout:      2 * time.Second,
		AllowPrivate: false,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunSandbox(bytes.NewReader(payload), &out, nil); err != nil {
		t.Fatalf("沙盒執行失敗: %v", err)
	}
	var resp SandboxResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("沙盒回應無法解析: %v（原始：%s）", err, out.String())
	}
	if !resp.Handled {
		t.Fatalf("canHandle 應匹配目標連結，得 handled=%v err=%q", resp.Handled, resp.Error)
	}
	if resp.Result == nil {
		t.Fatalf("應回傳解析結果，得 %+v", resp)
	}
	if resp.Result.Plugin != "offline" {
		t.Errorf("結果應帶插件名 offline，得 %+v", resp.Result)
	}
	if len(resp.Result.Resources) != 1 || resp.Result.Resources[0].URL != "https://cdn.example.com/a.jpg" {
		t.Errorf("資源應完整往返，得 %+v", resp.Result.Resources)
	}
}

// 錯誤必須以 SandboxResponse.Error 回報，而不是讓子進程崩潰：
// 父進程才能區分「腳本寫錯」與「子進程被殺」。
func TestSandboxReportsScriptErrors(t *testing.T) {
	badScript := "this is not javascript"
	payload, _ := json.Marshal(SandboxRequest{Script: badScript, TargetURL: "https://example.com", Timeout: time.Second})
	var out bytes.Buffer
	if err := RunSandbox(bytes.NewReader(payload), &out, nil); err != nil {
		t.Fatalf("沙盒不應因腳本錯誤而失敗: %v", err)
	}
	var resp SandboxResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("沙盒回應無法解析: %v", err)
	}
	if resp.Error == "" {
		t.Fatalf("語法錯誤應以 Error 欄位回報，得 %+v", resp)
	}
	if !strings.Contains(resp.Error, "plugins:") {
		t.Errorf("錯誤訊息應帶 plugins: 前綴，得 %q", resp.Error)
	}
}

// 沙盒請求過大時應被拒絕（避免以異常大的輸入撐爆子進程讀取緩衝）。
func TestSandboxRejectsOversizedRequest(t *testing.T) {
	huge := strings.Repeat("a", maxSandboxRequestBytes+16)
	payload, _ := json.Marshal(SandboxRequest{Script: huge, TargetURL: "https://example.com"})
	var out bytes.Buffer
	// RunSandbox 以 LimitReader 讀取：超長請求會被截斷成無效 JSON，
	// 因此應回傳錯誤而不是嘗試解析。
	if err := RunSandbox(bytes.NewReader(payload), &out, nil); err == nil {
		t.Fatalf("超長請求應被拒絕，得回應 %s", out.String())
	}
}

// Linux 上 Engine.Execute 必須走子進程；非 Linux 回退進程內執行。
func TestSandboxSupportedMatchesPlatform(t *testing.T) {
	got := sandboxSupported()
	if got && SandboxMemoryLimitBytes <= 0 {
		t.Fatalf("支援沙盒時記憶體上限必須為正值，得 %d", SandboxMemoryLimitBytes)
	}
	// 上限應落在合理區間，避免設得過小導致正常插件也被殺
	if SandboxMemoryLimitBytes < 1<<20 {
		t.Fatalf("記憶體上限過小: %d", SandboxMemoryLimitBytes)
	}
}

// 外層逾時必須比腳本逾時長，讓腳本自身逾時先以 JSON 錯誤回報。
func TestSandboxExecTimeoutExceedsScriptTimeout(t *testing.T) {
	for _, d := range []time.Duration{time.Second, 15 * time.Second} {
		if got, want := sandboxExecTimeout(d), d+10*time.Second; got != want {
			t.Errorf("sandboxExecTimeout(%v) = %v，預期 %v", d, got, want)
		}
	}
	// 未指定時先套預設 15s，再加 10s 餘裕
	if got, want := sandboxExecTimeout(0), 25*time.Second; got != want {
		t.Errorf("sandboxExecTimeout(0) = %v，預期 %v", got, want)
	}
}

// 代理覆寫必須能穿過 context 傳到沙盒請求，否則子進程會走錯出口。
func TestProxyURLForReadsOverride(t *testing.T) {
	if got := proxyURLFor(context.Background()); got != "" {
		t.Errorf("無覆寫時應為空字串，得 %q", got)
	}
	ctx := WithProxyOverride(context.Background(), "  socks5://127.0.0.1:1080  ")
	if got := proxyURLFor(ctx); got != "socks5://127.0.0.1:1080" {
		t.Errorf("應回傳去空白的代理位址，得 %q", got)
	}
	// 明確要求直連（空字串）與「未設定」語意不同，但都回傳空字串
	if got := proxyURLFor(WithProxyOverride(context.Background(), "")); got != "" {
		t.Errorf("強制直連應為空字串，得 %q", got)
	}
}
