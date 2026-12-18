package external

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateYtdlpArgsAndRedactProxy(t *testing.T) {
	if err := ValidateYtdlpArgs([]string{"--no-playlist", "--sub-langs=zh-Hant"}); err != nil {
		t.Fatalf("合法 yt-dlp 參數不應報錯: %v", err)
	}
	for _, bad := range []string{
		"--exec", "--exec=rm -rf /", "--exe", "--config-location=/etc/passwd",
		"-o", "-o/tmp/pwn", "--ffmpeg-location=/bin/sh", "--alias=x",
		"--proxy=http://1.2.3.4", "http://127.0.0.1:8080/internal",
	} {
		if err := ValidateYtdlpArgs([]string{bad}); err == nil {
			t.Errorf("危險參數 %q 應被拒絕", bad)
		}
	}
	redacted := RedactProxyURL("socks5://user:superpass@proxy.example.com:1080")
	if strings.Contains(redacted, "superpass") || strings.Contains(redacted, "user:") {
		t.Fatalf("代理帳密未脫敏: %q", redacted)
	}
}

func TestCheckSafePublicURLBlocksSSRF(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:8080/secret",
		"http://localhost/admin",
		"http://0.0.0.1/unspecified",
		"http://100.64.0.1/cgnat",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"http://192.168.1.1/",
		"file:///etc/passwd",
		"ftp://example.com/a.zip",
	}
	for _, u := range blocked {
		if err := CheckSafePublicURL(u); err == nil {
			t.Errorf("應阻擋 SSRF / 非法協定 URL: %q", u)
		}
	}
	if err := CheckSafePublicURL("https://1.1.1.1/file.bin"); err != nil {
		t.Errorf("公開 IP URL 應允許: %v", err)
	}
}

func TestDownloadDirectResume(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="demo.bin"`)
		if rng := r.Header.Get("Range"); rng == "bytes=10-" {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[10:])
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	partPath := filepath.Join(t.TempDir(), "demo.part")
	// 預先寫入前 10 位元組以測試 Range 續傳
	if err := os.WriteFile(partPath, payload[:10], 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := DownloadDirect(context.Background(), DirectRequest{
		URL:          srv.URL + "/dl",
		PartPath:     partPath,
		HTTPClient:   srv.Client(),
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("DownloadDirect 續傳失敗: %v", err)
	}
	if res.FileName != "demo.bin" || res.Bytes != int64(len(payload)) {
		t.Fatalf("DownloadDirect 結果不符: %+v", res)
	}
	got, _ := os.ReadFile(partPath)
	if string(got) != string(payload) {
		t.Fatalf("續傳檔案內容不符: got=%q want=%q", string(got), string(payload))
	}
}

func TestAria2ClientRPC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req aria2RPCReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.Params) == 0 || req.Params[0] != "token:mysec" {
			http.Error(w, "missing token", 403)
			return
		}
		switch req.Method {
		case "aria2.getVersion":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"version": "1.37.0"}})
		case "aria2.addUri":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "gid-100"})
		case "aria2.tellStatus":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"gid":             "gid-100",
					"status":          "complete",
					"totalLength":     "512",
					"completedLength": "512",
					"files":           []map[string]any{{"path": "/tmp/out/movie.mkv"}},
				},
			})
		default:
			http.Error(w, "unknown method", 404)
		}
	}))
	defer srv.Close()

	c := &Aria2Client{RPCURL: srv.URL, Secret: "mysec", HTTP: srv.Client()}
	ctx := context.Background()

	ver, err := c.GetVersion(ctx)
	if err != nil || ver != "1.37.0" {
		t.Fatalf("GetVersion 失敗: ver=%q err=%v", ver, err)
	}
	files, err := c.AddAndWait(ctx, "https://example.com/movie.mkv", "/tmp/out", nil)
	if err != nil || len(files) != 1 || files[0] != "/tmp/out/movie.mkv" {
		t.Fatalf("AddAndWait 結果不符: files=%v err=%v", files, err)
	}
}
