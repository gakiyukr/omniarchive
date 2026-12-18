package external

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndExtractMediaFireURLs(t *testing.T) {
	cases := []struct {
		raw      string
		wantKind string
		wantKeys []string
		wantOK   bool
	}{
		{"https://www.mediafire.com/file/abc123def456ghi/archive.zip/file", "file", []string{"abc123def456ghi"}, true},
		{"https://mediafire.com/file_premium/xyz987uvw654rst/video.mp4/file", "file", []string{"xyz987uvw654rst"}, true},
		{"https://www.mediafire.com/download/abc123def456ghi", "file", []string{"abc123def456ghi"}, true},
		{"https://www.mediafire.com/folder/fld1234567890/my_pack", "folder", []string{"fld1234567890"}, true},
		{"https://www.mediafire.com/folder/fld1234567890,fld0987654321", "folder", []string{"fld1234567890", "fld0987654321"}, true},
		{"https://www.mediafire.com/?abc123def456ghi", "auto", []string{"abc123def456ghi"}, true},
		{"https://example.com/file/abc123def456ghi", "", nil, false},
		{"https://www.mediafire.com/about", "", nil, false},
	}
	for _, tc := range cases {
		kind, keys, ok := ParseMediaFireURL(tc.raw)
		if ok != tc.wantOK || kind != tc.wantKind || len(keys) != len(tc.wantKeys) {
			t.Errorf("ParseMediaFireURL(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.raw, kind, keys, ok, tc.wantKind, tc.wantKeys, tc.wantOK)
		}
	}

	text := "壓縮包下載：https://www.mediafire.com/file/abc123def456ghi/pack.7z/file。\n備用資料夾（https://mediafire.com/folder/fld1234567890/all）\n重複：https://www.mediafire.com/file/abc123def456ghi/pack.7z/file"
	extracted := ExtractMediaFireURLs(text)
	if len(extracted) != 2 {
		t.Fatalf("ExtractMediaFireURLs 應去重回傳 2 筆，得 %v", extracted)
	}
}

func TestMediaFireResolveFolderAndDownloadScrambled(t *testing.T) {
	payload := []byte("PK\x03\x04mediafire-real-archive-binary-content")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/1.5/folder/get_info.php":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"result":      "Success",
					"folder_info": map[string]any{"name": "2026 寫真合集"},
				},
			})
		case "/api/1.5/folder/get_content.php":
			fk := r.URL.Query().Get("folder_key")
			ct := r.URL.Query().Get("content_type")
			if fk == "fld1234567890" && ct == "files" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"response": map[string]any{
						"result": "Success",
						"folder_content": map[string]any{
							"more_chunks": "no",
							"files": []map[string]any{
								{"quickkey": "file00000000001", "filename": "part1.zip", "size": "41"},
							},
						},
					},
				})
				return
			}
			if fk == "fld1234567890" && ct == "folders" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"response": map[string]any{
						"result": "Success",
						"folder_content": map[string]any{
							"more_chunks": "no",
							"folders": []map[string]any{
								{"folderkey": "sub1234567890", "name": "Bonus"},
							},
						},
					},
				})
				return
			}
			if fk == "sub1234567890" && ct == "files" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"response": map[string]any{
						"result": "Success",
						"folder_content": map[string]any{
							"more_chunks": "no",
							"files": []map[string]any{
								{"quickkey": "file00000000002", "filename": "bonus.7z", "size": "41"},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{
					"result":         "Success",
					"folder_content": map[string]any{"more_chunks": "no"},
				},
			})
		case "/file/file00000000001":
			// 測試新版 data-scrambled-url（Base64 編碼真實直鏈）
			enc := base64.StdEncoding.EncodeToString([]byte(srv.URL + "/cdn/part1.zip"))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>part1.zip - MediaFire</title></head><body><a class="input popsok" id="downloadButton" data-scrambled-url="` + enc + `" href="#">Download</a></body></html>`))
		case "/file/captcha0000001":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body><div class="cf-turnstile"></div></body></html>`))
		case "/file/htmlbad0000001":
			enc := base64.StdEncoding.EncodeToString([]byte(srv.URL + "/cdn/fake-html"))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><a id="downloadButton" data-scrambled-url="` + enc + `">Download</a></body></html>`))
		case "/cdn/part1.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="part1.zip"`)
			_, _ = w.Write(payload)
		case "/cdn/fake-html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html>expired link</html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	opt := MediaFireOptions{
		HTTPClient:   srv.Client(),
		AllowPrivate: true,
		APIBaseURL:   srv.URL,
	}

	// 1. 遞迴展開資料夾（主資料夾 + 子資料夾 Bonus）
	res, err := ResolveMediaFire(ctx, "https://www.mediafire.com/folder/fld1234567890/pack", opt)
	if err != nil {
		t.Fatalf("ResolveMediaFire 資料夾失敗: %v", err)
	}
	if res.Kind != "folder" || res.SuggestedFolder != "2026 寫真合集" || len(res.Items) != 2 {
		t.Fatalf("資料夾展開結果不符: %+v", res)
	}
	if res.Items[1].SubPath != "Bonus" || res.Items[1].FileName != "bonus.7z" {
		t.Fatalf("子資料夾項目不符: %+v", res.Items[1])
	}

	// 2. Just-In-Time 解析 data-scrambled-url 並下載二進位
	partPath := filepath.Join(t.TempDir(), "part1.part")
	dlRes, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      res.Items[0].PageURL,
		PartPath:     partPath,
		HTTPClient:   srv.Client(),
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("DownloadMediaFire 失敗: %v", err)
	}
	if dlRes.FileName != "part1.zip" || dlRes.Bytes != int64(len(payload)) {
		t.Fatalf("DownloadMediaFire 結果不符: %+v", dlRes)
	}
	got, _ := os.ReadFile(partPath)
	if string(got) != string(payload) {
		t.Fatalf("下載檔案內容不符: got=%q want=%q", string(got), string(payload))
	}

	// 3. 遇到 CAPTCHA / Turnstile 驗證頁應回傳明確錯誤
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      srv.URL + "/file/captcha0000001",
		PartPath:     filepath.Join(t.TempDir(), "c.part"),
		HTTPClient:   srv.Client(),
		AllowPrivate: true,
	}); err == nil || !strings.Contains(err.Error(), "人機驗證") {
		t.Fatalf("遭遇驗證頁應明確報錯，得: %v", err)
	}

	// 4. 直鏈回傳 HTML 錯誤頁時應被 RejectHTML 阻擋
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      srv.URL + "/file/htmlbad0000001",
		PartPath:     filepath.Join(t.TempDir(), "h.part"),
		HTTPClient:   srv.Client(),
		AllowPrivate: true,
	}); err == nil || !strings.Contains(err.Error(), "HTML") {
		t.Fatalf("直鏈回傳 HTML 應拒絕寫入，得: %v", err)
	}
}

func TestMediaFireProxySplitResolveAndDownload(t *testing.T) {
	payload := []byte("split-proxy-direct-binary-content")
	var (
		proxyHitsPage int
		proxyHitsCDN  int
		directHitsCDN int
	)

	// 模擬 MediaFire 原始站點（頁面 + CDN）
	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file/split000000001":
			enc := base64.StdEncoding.EncodeToString([]byte(origin.URL + "/cdn/sample.bin"))
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<a id="downloadButton" data-scrambled-url="` + enc + `">Download</a>`))
		case "/file/cf000000000001":
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("challenge"))
		case "/cdn/sample.bin":
			if r.Header.Get("X-Via-Proxy") == "" {
				directHitsCDN++
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	// 模擬 HTTP 正向代理伺服器
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.RequestURI
		if strings.Contains(target, "/file/") {
			proxyHitsPage++
		} else if strings.Contains(target, "/cdn/") {
			proxyHitsCDN++
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		req.Header = r.Header.Clone()
		req.Header.Set("X-Via-Proxy", "1")
		resp, err := origin.Client().Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
			}
			if rerr != nil {
				break
			}
		}
	}))
	defer proxySrv.Close()

	ctx := context.Background()

	// 模式 1：ProxyDownload=false → 僅解析走代理，下載切本機直連
	part1 := filepath.Join(t.TempDir(), "p1.part")
	res1, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:       origin.URL + "/file/split000000001",
		PartPath:      part1,
		ProxyURL:      proxySrv.URL,
		ProxyDownload: false,
		AllowPrivate:  true,
	})
	if err != nil {
		t.Fatalf("僅解析走代理模式失敗: %v", err)
	}
	if res1.Bytes != int64(len(payload)) || proxyHitsPage != 1 || proxyHitsCDN != 0 || directHitsCDN != 1 {
		t.Fatalf("流量分流不符預期: bytes=%d proxyPage=%d proxyCDN=%d directCDN=%d",
			res1.Bytes, proxyHitsPage, proxyHitsCDN, directHitsCDN)
	}

	// 模式 2：ProxyDownload=true → 解析與下載皆走代理
	part2 := filepath.Join(t.TempDir(), "p2.part")
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:       origin.URL + "/file/split000000001",
		PartPath:      part2,
		ProxyURL:      proxySrv.URL,
		ProxyDownload: true,
		AllowPrivate:  true,
	}); err != nil {
		t.Fatalf("全程代理模式失敗: %v", err)
	}
	if proxyHitsPage != 2 || proxyHitsCDN != 1 || directHitsCDN != 1 {
		t.Fatalf("全程代理模式計數不符: proxyPage=%d proxyCDN=%d directCDN=%d",
			proxyHitsPage, proxyHitsCDN, directHitsCDN)
	}

	// 模式 3：偵測 Cloudflare Cf-Mitigated: challenge 標頭
	if _, err := DownloadMediaFire(ctx, MediaFireDownloadRequest{
		PageURL:      origin.URL + "/file/cf000000000001",
		PartPath:     filepath.Join(t.TempDir(), "cf.part"),
		AllowPrivate: true,
	}); err == nil || !strings.Contains(err.Error(), "cf-mitigated") {
		t.Fatalf("應明確回報 Cloudflare 人機驗證，得: %v", err)
	}

	// 模式 4：直接貼 download*.mediafire.com 直鏈應辨識為 direct
	if kind, _, ok := ParseMediaFireURL("https://download2260.mediafire.com/abc123/xyz/pack.rar"); !ok || kind != "direct" {
		t.Fatalf("應辨識 download*.mediafire.com 直鏈為 direct，得 kind=%q ok=%v", kind, ok)
	}
}
