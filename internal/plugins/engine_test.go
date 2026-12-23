package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gakiyukr/omniarchive/internal/database"
)

func TestEngineValidateAndTimeout(t *testing.T) {
	eng := &Engine{Timeout: 250 * time.Millisecond}
	ctx := context.Background()

	// 1. 合法腳本驗證
	meta, err := eng.ValidateScript(ctx, ExampleFXTwitterScript)
	if err != nil {
		t.Fatalf("驗證內建 FxTwitter 範例腳本失敗: %v", err)
	}
	if meta.Name == "" || meta.APIVersion != SupportedAPIVersion {
		t.Fatalf("元資料不符: %+v", meta)
	}

	// 2. 不支援的 apiVersion 應被拒絕
	badVer := `registerParser({
		metadata: { name: "bad", version: "1.0", apiVersion: "99" },
		canHandle: function() { return false; },
		parse: function() { return {}; }
	});`
	if _, err := eng.ValidateScript(ctx, badVer); err == nil {
		t.Fatal("不支援的 apiVersion 應被拒絕")
	}

	// 3. 死迴圈腳本必須在逾時內被中斷，不可永久阻塞
	loopScript := `while(true) {}`
	start := time.Now()
	if _, err := eng.ValidateScript(ctx, loopScript); err == nil {
		t.Fatal("死迴圈腳本應因逾時中斷")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("逾時中斷過慢: %v", time.Since(start))
	}
}

func TestServiceCRUDAndResolveWithGHTTP(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title": "測試作品",
			"media": []map[string]any{
				{"url": "https://cdn.example.com/1.jpg", "name": "1.jpg"},
				{"url": "https://cdn.example.com/2.mp4", "name": "2.mp4"},
			},
		})
	}))
	defer apiSrv.Close()

	db, err := database.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	svc := NewService(db, nil)
	// 這組測試注入 httptest 的 HTTPClient，只能在進程內執行（子進程拿不到該 client）。
	svc.engine = &Engine{
		HTTPClient:     apiSrv.Client(),
		Timeout:        3 * time.Second,
		AllowPrivate:   true,
		disableSandbox: true,
	}

	script := `registerParser({
		metadata: { name: "demo-site", version: "1.0.0", apiVersion: "1", description: "測試站點" },
		canHandle: function(url) { return url.indexOf("demo.example.com") >= 0; },
		parse: function(url) {
			var resp = ghttp.getJSON("` + apiSrv.URL + `/api");
			var res = [];
			for (var i = 0; i < resp.media.length; i++) {
				res.push({ url: resp.media[i].url, filename: resp.media[i].name });
			}
			return { site: "demo", title: resp.title, resources: res };
		}
	});`

	ctx := context.Background()
	row, err := svc.Save(ctx, script, true)
	if err != nil {
		t.Fatalf("Save 插件失敗: %v", err)
	}
	if row.Name != "demo-site" || !row.Enabled {
		t.Fatalf("建立插件結果不符: %+v", row)
	}

	parsed, err := svc.ResolveURL(ctx, "https://demo.example.com/post/123")
	if err != nil {
		t.Fatalf("ResolveURL 失敗: %v", err)
	}
	if parsed.Plugin != "demo-site" || parsed.Title != "測試作品" || len(parsed.Resources) != 2 {
		t.Fatalf("解析結果不符: %+v", parsed)
	}

	// 停用後不應再命中
	if err := svc.Toggle(ctx, row.ID, false); err != nil {
		t.Fatalf("停用插件失敗: %v", err)
	}
	if _, err := svc.ResolveURL(ctx, "https://demo.example.com/post/123"); err == nil {
		t.Fatal("停用插件後不應再匹配")
	}
}

func TestEngineRejectsNullParseAndSSRF(t *testing.T) {
	eng := &Engine{Timeout: 2 * time.Second, disableSandbox: true}
	ctx := context.Background()

	nullScript := `registerParser({
		metadata: { name: "null-ret", version: "1.0", apiVersion: "1" },
		canHandle: function() { return true; },
		parse: function() { return null; }
	});`
	if _, handled, err := eng.Execute(ctx, nullScript, "https://example.com/a"); !handled || err == nil {
		t.Fatalf("parse 回傳 null 應回錯: handled=%v err=%v", handled, err)
	}

	ssrfScript := `registerParser({
		metadata: { name: "ssrf", version: "1.0", apiVersion: "1" },
		canHandle: function() { return true; },
		parse: function() { ghttp.get("http://127.0.0.1:1/"); return { resources: [] }; }
	});`
	if _, handled, err := eng.Execute(ctx, ssrfScript, "https://example.com/a"); !handled || err == nil {
		t.Fatalf("ghttp 存取 127.0.0.1 應被 SSRF 阻斷: handled=%v err=%v", handled, err)
	}
}
