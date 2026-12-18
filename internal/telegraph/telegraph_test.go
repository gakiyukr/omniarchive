package telegraph

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePath(t *testing.T) {
	cases := []struct {
		name, in, want string
		wantErr        bool
	}{
		{"https", "https://telegra.ph/some-page-11-16", "some-page-11-16", false},
		{"no scheme", "telegra.ph/some-page-11-16", "some-page-11-16", false},
		{"trailing slash", "https://telegra.ph/some-page-11-16/", "some-page-11-16", false},
		{"query", "https://telegra.ph/some-page-11-16?single", "some-page-11-16", false},
		{"www", "https://www.telegra.ph/some-page-11-16", "some-page-11-16", false},
		{"upper host", "https://Telegra.PH/abc", "abc", false}, // 主機比對不分大小寫
		{"empty path", "https://telegra.ph/", "", true},
		{"other host", "https://t.me/example_channel/1001", "", true},
		{"nested path", "https://telegra.ph/a/b", "", true},
		{"blank", "   ", "", true},
		{"garbage", "::::", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePath(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("預期錯誤，得 %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("不預期錯誤: %v", err)
			}
			if got != tc.want {
				t.Errorf("path = %q，want %q", got, tc.want)
			}
		})
	}
}

func TestExtractImagesNestedAndDedup(t *testing.T) {
	nodes := []Node{
		{Tag: "p", Children: []Node{{Tag: "strong", Children: []Node{{Tag: "img", Attrs: map[string]string{"src": "/file/a.jpg"}}}}}},
		{Tag: "figure", Children: []Node{
			{Tag: "img", Attrs: map[string]string{"src": "/file/b.png"}},
			{Tag: "figcaption", Children: []Node{{Tag: "em"}}},
		}},
		{Tag: "img", Attrs: map[string]string{"src": "https://telegra.ph/file/c.webp"}},
		{Tag: "img", Attrs: map[string]string{"src": "/file/a.jpg"}}, // 重複
		{Tag: "img", Attrs: map[string]string{"src": "data:image/png;base64,AAA"}},
		{Tag: "iframe", Attrs: map[string]string{"src": "https://www.youtube.com/embed/x"}},
		{Tag: "img"},
	}
	got := ExtractImages(nodes)
	if len(got) != 3 {
		t.Fatalf("圖片數量 = %d，want 3（%+v）", len(got), got)
	}
	want := []string{
		"https://telegra.ph/file/a.jpg",
		"https://telegra.ph/file/b.png",
		"https://telegra.ph/file/c.webp",
	}
	for i, w := range want {
		if got[i].URL != w {
			t.Errorf("第 %d 張 URL = %q，want %q", i, got[i].URL, w)
		}
	}
	if got[0].FileName != "a.jpg" || got[1].FileName != "b.png" {
		t.Errorf("檔名推導錯誤：%+v", got)
	}
}

// Telegraph 頁面內容由第三方撰寫；非官方站台的圖片 URL 必須被拒，
// 否則 Worker 會代攻擊者打內網（SSRF）或下載超大檔案。
func TestAbsoluteImageURLRejectsForeignHosts(t *testing.T) {
	allowed := map[string]string{
		"/file/a.jpg":                       "https://telegra.ph/file/a.jpg",
		"//telegra.ph/file/b.jpg":           "https://telegra.ph/file/b.jpg",
		"https://telegra.ph/file/c.webp":    "https://telegra.ph/file/c.webp",
		"http://telegraph.org/file/d.jpg":   "http://telegraph.org/file/d.jpg",
		"https://sub.telegra.ph/file/e.jpg": "https://sub.telegra.ph/file/e.jpg",
	}
	for in, want := range allowed {
		if got := absoluteImageURL(in); got != want {
			t.Errorf("absoluteImageURL(%q) = %q，want %q", in, got, want)
		}
	}
	blocked := []string{
		"https://127.0.0.1:8080/api/admin",
		"http://169.254.169.254/latest/meta-data/",
		"https://telegra.ph@127.0.0.1/file/x.jpg",
		"https://evil.example.com/a.jpg",
		"//evil.example.com/a.jpg",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:image/png;base64,AAA",
	}
	for _, in := range blocked {
		if got := absoluteImageURL(in); got != "" {
			t.Errorf("absoluteImageURL(%q) 應拒絕，得到 %q", in, got)
		}
		if AllowedImageHost(in) {
			t.Errorf("AllowedImageHost(%q) 應為 false", in)
		}
	}
}

func TestGetPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/getPage/demo-01-01" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("return_content") != "true" {
			t.Errorf("缺少 return_content=true")
		}
		w.Header().Set("Content-Type", "application/json")
		// 真實回應的 children 會混入純文字字串（段落文字），解析器必須容許
		_, _ = w.Write([]byte(`{"ok":true,"result":{"path":"demo-01-01","url":"https://telegra.ph/demo-01-01",
			"title":" Demo  Page ","author_name":"me","content":[
			{"tag":"p","children":["一段純文字"]},
			{"tag":"figure","children":[{"tag":"img","attrs":{"src":"/file/1.jpg"}},
				{"tag":"figcaption","children":["圖說"]}]},
			{"tag":"figure","children":[{"tag":"img","attrs":{"src":"/file/2.png"}}]}]}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), APIBase: srv.URL + "/getPage/"}
	page, err := c.GetPage(context.Background(), "demo-01-01")
	if err != nil {
		t.Fatalf("GetPage 失敗: %v", err)
	}
	if page.Title != "Demo  Page" {
		t.Errorf("標題未保留原樣（僅去頭尾空白）：%q", page.Title)
	}
	if len(page.Images) != 2 {
		t.Fatalf("圖片數 = %d，want 2", len(page.Images))
	}
	if page.Images[0].URL != "https://telegra.ph/file/1.jpg" {
		t.Errorf("URL 未正規化：%q", page.Images[0].URL)
	}
}

func TestGetPageErrors(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want string
	}{
		{"api error", 200, `{"ok":false,"error":"PAGE_NOT_FOUND"}`, "PAGE_NOT_FOUND"},
		{"http error", 500, `boom`, "HTTP 500"},
		{"bad json", 200, `not json`, "格式"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := &Client{HTTP: srv.Client(), APIBase: srv.URL + "/getPage/"}
			_, err := c.GetPage(context.Background(), "x")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("錯誤 = %v，want 含 %q", err, tc.want)
			}
		})
	}
}

func TestNodeUnmarshalMixedChildren(t *testing.T) {
	// 回歸：真實頁面的 children 混有字串（純文字）與節點物件，
	// 舊版以 []Node 直接反序列化會整頁解析失敗（PAGE 內容無法解析）。
	raw := `{"tag":"figure","children":[
		{"tag":"img","attrs":{"src":"/file/x.jpg"}},
		{"tag":"figcaption","children":["說明文字"]}]}`
	var n Node
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatalf("混合 children 應可解析: %v", err)
	}
	if len(n.Children) != 2 {
		t.Fatalf("children = %d，want 2", len(n.Children))
	}
	if n.Children[0].Tag != "img" || n.Children[0].Attrs["src"] != "/file/x.jpg" {
		t.Errorf("圖片節點解析錯誤：%+v", n.Children[0])
	}
	if n.Children[1].Tag != "figcaption" || n.Children[1].Children[0].Text != "說明文字" {
		t.Errorf("文字節點解析錯誤：%+v", n.Children[1])
	}
}

func TestSuggestFolder(t *testing.T) {
	cases := []struct {
		in   *Page
		want string
	}{
		{&Page{Title: "My Trip / 2026", Path: "my-trip-01-01"}, "My_Trip_2026"},
		{&Page{Title: "  ", Path: "my-trip-01-01"}, "my-trip-01-01"},
		{&Page{Title: "a b   c", Path: "x"}, "a_b_c"},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := SuggestFolder(tc.in); got != tc.want {
			t.Errorf("SuggestFolder(%+v) = %q，want %q", tc.in, got, tc.want)
		}
	}
}

func TestMimeType(t *testing.T) {
	cases := map[string]string{
		"a.JPG":  "image/jpeg",
		"b.png":  "image/png",
		"c.webp": "image/webp",
		"d.gif":  "image/gif",
		"e":      "image/jpeg",
	}
	for in, want := range cases {
		if got := MimeType(in); got != want {
			t.Errorf("MimeType(%q) = %q，want %q", in, got, want)
		}
	}
}
