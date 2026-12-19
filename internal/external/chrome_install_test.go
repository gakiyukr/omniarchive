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
	"testing"
	"time"
)

func buildTestChromeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestChromeInstallerEndToEndAndManagedLifecycle(t *testing.T) {
	zipBytes := buildTestChromeZip(t, map[string]string{
		"chrome-linux64/chrome":        "#!/bin/sh\necho Chrome 159.0\n",
		"chrome-linux64/LICENSE.txt":   "ok",
		"chrome-linux64/locales/zh.pak": "pak",
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/meta.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"channels": map[string]any{
					"Stable": map[string]any{
						"version": "159.0.8154.112",
						"downloads": map[string]any{
							"chrome": []map[string]string{
								{"platform": "linux64", "url": srv.URL + "/chrome-linux64.zip"},
							},
						},
					},
				},
			})
		case "/chrome-linux64.zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	installer := NewChromeInstaller()
	var configuredPath string
	var configuredInfo ManagedChromeInfo

	if _, err := installer.Start(ChromeInstallRequest{
		DataDir:       dataDir,
		Variant:       ChromeVariantChrome,
		AutoConfigure: true,
		MetadataURL:   srv.URL + "/meta.json",
		AllowPrivate:  true,
		Platform:      "linux64",
		SkipExecCheck: true,
		OnConfigured: func(_ context.Context, execPath string, info ManagedChromeInfo) error {
			configuredPath = execPath
			configuredInfo = info
			return nil
		},
	}); err != nil {
		t.Fatalf("Start 應成功：%v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	var st ChromeInstallState
	for time.Now().Before(deadline) {
		st = installer.Status()
		if st.Status != "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if st.Status != "completed" {
		t.Fatalf("預期安裝狀態 completed，得 %+v", st)
	}
	if configuredPath == "" || st.InstalledPath != configuredPath {
		t.Fatalf("應回呼自動配置並寫入執行檔路徑，st=%+v configured=%q", st, configuredPath)
	}
	if configuredInfo.Version != "159.0.8154.112" || configuredInfo.Variant != ChromeVariantChrome {
		t.Fatalf("元資料不符：%+v", configuredInfo)
	}
	if _, err := os.Stat(configuredPath); err != nil {
		t.Fatalf("安裝後執行檔不存在：%v", err)
	}

	managed, err := ReadManagedChrome(dataDir)
	if err != nil || managed == nil || managed.ExecPath != configuredPath {
		t.Fatalf("ReadManagedChrome 應回傳已安裝資訊，得 %+v (%v)", managed, err)
	}

	env := InspectChromeEnvironment(context.Background(), dataDir, configuredPath, st)
	if !env.Available || env.ManagedVersion != "159.0.8154.112" {
		t.Fatalf("InspectChromeEnvironment 狀態不符：%+v", env)
	}

	// 移除託管版本後 ReadManagedChrome 應回 nil
	if err := RemoveManagedChrome(dataDir); err != nil {
		t.Fatalf("RemoveManagedChrome 失敗：%v", err)
	}
	if managedAfter, err := ReadManagedChrome(dataDir); err != nil || managedAfter != nil {
		t.Fatalf("移除後應無託管版本，得 %+v (%v)", managedAfter, err)
	}
}

func TestExtractChromeZipRejectsZipSlip(t *testing.T) {
	evilZip := buildTestChromeZip(t, map[string]string{
		"../../escape.txt": "pwn",
	})
	zipPath := filepath.Join(t.TempDir(), "evil.zip")
	if err := os.WriteFile(zipPath, evilZip, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractChromeZip(context.Background(), zipPath, filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("含 ../ 逃逸路徑的 ZIP 必須被拒絕")
	}
}

func TestValidateOfficialChromeURLAndPlatformMapping(t *testing.T) {
	if p, ok := ChromeForTestingPlatform("linux", "amd64"); !ok || p != "linux64" {
		t.Errorf("linux/amd64 應對映 linux64，得 %q/%v", p, ok)
	}
	if p, ok := ChromeForTestingPlatform("linux", "arm64"); !ok || p != "linux-arm64" {
		t.Errorf("linux/arm64 應對映 linux-arm64，得 %q/%v", p, ok)
	}
	if err := validateOfficialChromeURL("http://storage.googleapis.com/a.zip"); err == nil {
		t.Error("非 HTTPS 下載位址應被拒絕")
	}
	if err := validateOfficialChromeURL("https://evil.example.com/chrome.zip"); err == nil {
		t.Error("非官方白名單網域應被拒絕")
	}
}
