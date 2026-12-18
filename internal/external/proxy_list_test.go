package external

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeAndResolveProxyEntries(t *testing.T) {
	norm, err := NormalizeProxyEntries([]ProxyEntry{
		{Name: "日本節點", URL: "socks5://127.0.0.1:1080"},
		{ID: "de_home", Name: "德國住宅", URL: "http://user:pass@127.0.0.1:7890"},
	})
	if err != nil {
		t.Fatalf("NormalizeProxyEntries 應成功: %v", err)
	}
	if len(norm) != 2 || norm[0].ID == "" || norm[1].ID != "de_home" {
		t.Fatalf("正規化結果不符: %+v", norm)
	}

	// 非法案例：空名稱、重複 ID、無效位址
	if _, err := NormalizeProxyEntries([]ProxyEntry{{Name: "  ", URL: "http://127.0.0.1:7890"}}); err == nil {
		t.Error("空名稱應報錯")
	}
	if _, err := NormalizeProxyEntries([]ProxyEntry{
		{ID: "dup", Name: "A", URL: "http://127.0.0.1:7890"},
		{ID: "dup", Name: "B", URL: "http://127.0.0.1:7891"},
	}); err == nil {
		t.Error("重複 ID 應報錯")
	}
	if _, err := NormalizeProxyEntries([]ProxyEntry{{Name: "壞協定", URL: "ftp://127.0.0.1:21"}}); err == nil {
		t.Error("不支援的代理協定應報錯")
	}

	// ParseProxyListJSON：新清單優先，空陣列不回退舊鍵，僅空字串回退舊鍵
	legacyList := ParseProxyListJSON("", "http://127.0.0.1:7890")
	if len(legacyList) != 1 || legacyList[0].ID != "default" {
		t.Fatalf("未設新鍵時應向下相容舊鍵，得 %+v", legacyList)
	}
	clearedList := ParseProxyListJSON("[]", "http://127.0.0.1:7890")
	if len(clearedList) != 0 {
		t.Fatalf("明確清空新清單 [] 時不可回退舊鍵，得 %+v", clearedList)
	}

	// ResolveProxyEntry：空 ID 取首筆、指定 ID 精準比對、未知 ID 回 false
	if got, ok := ResolveProxyEntry(norm, ""); !ok || got.ID != norm[0].ID {
		t.Fatalf("空 ID 應取首筆，得 %+v (%v)", got, ok)
	}
	if got, ok := ResolveProxyEntry(norm, "de_home"); !ok || got.URL != "http://user:pass@127.0.0.1:7890" {
		t.Fatalf("指定 ID 應精準命中，得 %+v (%v)", got, ok)
	}
	if _, ok := ResolveProxyEntry(norm, "not_exist"); ok {
		t.Fatal("不存在的 ID 不可回退別台代理")
	}
}

func TestTestProxyViaIPSB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"203.0.113.42","asn":2516,"asn_organization":"KDDI CORPORATION","isp":"KDDI","country":"Japan","country_code":"JP","region":"Tokyo","city":"Tokyo"}`))
	}))
	defer srv.Close()

	res := TestProxyViaIPSB(context.Background(), "", srv.URL, true)
	if !res.OK {
		t.Fatalf("直連測試應成功，得錯誤：%s", res.Error)
	}
	if res.IP != "203.0.113.42" || res.ASN != 2516 || res.ASNOrganization != "KDDI CORPORATION" || res.CountryCode != "JP" || res.City != "Tokyo" {
		t.Fatalf("解析欄位不符：%+v", res)
	}

	// 無效代理應回傳 ok=false 且不得洩漏帳密
	bad := TestProxyViaIPSB(context.Background(), "http://alice:supersecret@127.0.0.1:1", srv.URL, true)
	if bad.OK {
		t.Fatal("無效埠號代理測試應失敗")
	}
	if strings.Contains(bad.Error, "supersecret") {
		t.Fatalf("錯誤訊息洩漏代理密碼：%s", bad.Error)
	}
}
