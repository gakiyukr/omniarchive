package external

import "testing"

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
