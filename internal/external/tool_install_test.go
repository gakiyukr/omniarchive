package external

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildTestZip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("建立 zip 條目 %s 失敗: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("寫入 zip 條目 %s 失敗: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("關閉 zip 寫入器失敗: %v", err)
	}
	return buf.Bytes()
}

func waitToolInstallDone(t *testing.T, mgr *ToolInstallerManager, tool string) ToolInstallState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.Status(tool)
		if st.Status != "running" && st.Status != "idle" {
			return st
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 %s 安裝完成逾時，最後狀態: %+v", tool, mgr.Status(tool))
	return ToolInstallState{}
}

func TestToolInstallerRawAndZipAndRemove(t *testing.T) {
	rcloneZip := buildTestZip(t, map[string][]byte{
		"rclone-v1.69.0-linux-amd64/rclone": []byte("#!/bin/sh\necho rclone v1.69.0\n"),
	})
	aria2Raw := []byte("#!/bin/sh\necho aria2-next 3.1.5\n")
	ytdlpRaw := []byte("#!/bin/sh\necho 2026.01.01\n")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rel/rclone":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.69.0",
				"assets": []map[string]string{
					{"name": "rclone-v1.69.0-linux-amd64.zip", "browser_download_url": srv.URL + "/dl/rclone.zip"},
				},
			})
		case "/dl/rclone.zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(rcloneZip)
		case "/rel/aria2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v3.1.5",
				"assets": []map[string]string{
					{"name": "aria2-next-3.1.5-checksums.sha256", "browser_download_url": srv.URL + "/dl/checksums.sha256"},
					{"name": "aria2-next-3.1.5-linux-x86_64", "browser_download_url": srv.URL + "/dl/aria2-next"},
				},
			})
		case "/dl/aria2-next":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(aria2Raw)
		case "/rel/ytdlp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "2026.01.01",
				"assets": []map[string]string{
					{"name": "yt-dlp_linux", "browser_download_url": srv.URL + "/dl/yt-dlp_linux"},
				},
			})
		case "/dl/yt-dlp_linux":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(ytdlpRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	mgr := NewToolInstallerManager()

	cases := []struct {
		tool        string
		relPath     string
		wantBinName string
		wantVer     string
	}{
		{ToolRclone, "/rel/rclone", "rclone", "v1.69.0"},
		{ToolAria2, "/rel/aria2", "aria2-next", "v3.1.5"},
		{ToolYtdlp, "/rel/ytdlp", "yt-dlp", "2026.01.01"},
	}

	for _, tc := range cases {
		var configuredPath string
		_, err := mgr.Start(tc.tool, ToolInstallRequest{
			DataDir:       dataDir,
			ReleaseAPIURL: srv.URL + tc.relPath,
			AllowPrivate:  true,
			GOOS:          "linux",
			GOARCH:        "amd64",
			SkipExecCheck: true,
			OnConfigured: func(_ context.Context, execPath string, info ManagedToolInfo) error {
				configuredPath = execPath
				if info.Version != tc.wantVer {
					t.Errorf("%s info.Version = %q, want %q", tc.tool, info.Version, tc.wantVer)
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("啟動 %s 安裝失敗: %v", tc.tool, err)
		}
		st := waitToolInstallDone(t, mgr, tc.tool)
		if st.Status != "completed" {
			t.Fatalf("%s 安裝結果 = %+v，預期 completed", tc.tool, st)
		}
		if filepath.Base(configuredPath) != tc.wantBinName {
			t.Fatalf("%s configuredPath = %q，預期檔名 %q", tc.tool, configuredPath, tc.wantBinName)
		}
		info, err := ReadManagedTool(dataDir, tc.tool)
		if err != nil || info == nil {
			t.Fatalf("ReadManagedTool(%s) 失敗: info=%v err=%v", tc.tool, info, err)
		}
		if eff, ok := ResolveEffectiveToolPath(tc.tool, dataDir, ""); !ok || eff != info.ExecPath {
			t.Fatalf("ResolveEffectiveToolPath(%s, '') = (%q, %v)，預期 (%q, true)", tc.tool, eff, ok, info.ExecPath)
		}
		if err := RemoveManagedTool(dataDir, tc.tool); err != nil {
			t.Fatalf("RemoveManagedTool(%s) 失敗: %v", tc.tool, err)
		}
		if after, err := ReadManagedTool(dataDir, tc.tool); err != nil || after != nil {
			t.Fatalf("移除後 ReadManagedTool(%s) = (%v, %v)，預期 (nil, nil)", tc.tool, after, err)
		}
	}
}

func TestValidateToolURLHostWhitelist(t *testing.T) {
	allowed := []string{
		"https://api.github.com/repos/rclone/rclone/releases/latest",
		"https://github.com/ip7z/7zip/releases/download/26.00/7z2600-linux-x64.tar.xz",
		"https://objects.githubusercontent.com/some/asset",
		"https://release-assets.githubusercontent.com/some/asset",
		"https://downloads.rclone.org/rclone-current-linux-amd64.zip",
	}
	for _, u := range allowed {
		if err := validateToolURLHost(u); err != nil {
			t.Errorf("白名單網址 %q 應通過，卻失敗: %v", u, err)
		}
	}

	blocked := []string{
		"http://github.com/ip7z/7zip/releases",
		"https://evil.example.com/rclone.zip",
		"https://127.0.0.1/rclone.zip",
	}
	for _, u := range blocked {
		if err := validateToolURLHost(u); err == nil {
			t.Errorf("非白名單或非 HTTPS 網址 %q 應被拒絕", u)
		}
	}
}

func TestResolveEffectiveToolPathFallbackToManaged(t *testing.T) {
	dataDir := t.TempDir()
	managedDir := ToolManagedDir(dataDir, Tool7z)
	if err := os.MkdirAll(managedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(managedDir, "7zz")
	if err := os.WriteFile(binPath, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	metaRaw, _ := json.Marshal(ManagedToolInfo{
		Name:     Tool7z,
		Version:  "26.00",
		Platform: "linux/amd64",
		ExecPath: binPath,
	})
	if err := os.WriteFile(filepath.Join(managedDir, "managed.json"), metaRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 設定明確指向一個不存在的自訂絕對路徑時，應回報不可用而非靜默改走託管版
	if got, ok := ResolveEffectiveToolPath(Tool7z, dataDir, "/nonexistent/custom/7zz"); ok || !strings.Contains(got, "custom") {
		t.Fatalf("不存在的自訂絕對路徑應回報不可用，實際 (%q, %v)", got, ok)
	}

	// 設定為空時應自動命中託管版
	if got, ok := ResolveEffectiveToolPath(Tool7z, dataDir, ""); !ok || got != binPath {
		t.Fatalf("空設定應命中託管路徑 %q，實際 (%q, %v)", binPath, got, ok)
	}
}
