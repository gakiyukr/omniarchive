package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "v0.2.0", -1},
		{"0.2.0", "v0.2.0", 0},
		{"v1.0.1", "v1.0.0", 1},
		{"v0.1.9", "v0.1.10", -1},
	}
	for _, tc := range cases {
		got, err := CompareSemver(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = (%d, %v), want %d", tc.a, tc.b, got, err, tc.want)
		}
	}
}

func TestUpdaterCheckAndApplyWithSHA256(t *testing.T) {
	newBin := []byte("#!/bin/sh\necho new-version-v0.2.0\n")
	sum := sha256.Sum256(newBin)
	goodDigest := "sha256:" + hex.EncodeToString(sum[:])

	var srv *httptest.Server
	serveDigest := goodDigest
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/repo/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v0.2.0",
				"html_url":     "https://github.com/example/repo/releases/tag/v0.2.0",
				"body":         "新增功能與修正",
				"published_at": "2026-12-18T00:00:00Z",
				"assets": []map[string]any{
					{
						"name":                 "omniarchive-linux-amd64",
						"browser_download_url": srv.URL + "/download/omniarchive-linux-amd64",
						"digest":               serveDigest,
						"size":                 len(newBin),
					},
				},
			})
		case "/download/omniarchive-linux-amd64":
			_, _ = w.Write(newBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "omniarchive")
	if err := os.WriteFile(binPath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	u := &Updater{
		Repo:           "example/repo",
		CurrentVersion: "v0.1.0",
		APIBase:        srv.URL,
		HTTP:           srv.Client(),
		BinaryPath:     binPath,
		GOOS:           "linux",
		GOARCH:         "amd64",
	}

	ctx := context.Background()
	// 1. 正常檢查
	check, err := u.Check(ctx)
	if err != nil {
		t.Fatalf("Check 失敗: %v", err)
	}
	if !check.UpdateAvailable || !check.CanApply || check.LatestVersion != "v0.2.0" {
		t.Fatalf("Check 結果不符: %+v", check)
	}

	// 2. 摘要不符應拒絕替換
	serveDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := u.Apply(ctx); err == nil {
		t.Fatal("SHA-256 不符時應拒絕套用更新")
	}
	afterBad, _ := os.ReadFile(binPath)
	if string(afterBad) != "old-binary" {
		t.Fatalf("校驗失敗後原二進位不應被修改: %q", string(afterBad))
	}

	// 3. 摘要相符應成功原子替換
	serveDigest = goodDigest
	applied, err := u.Apply(ctx)
	if err != nil {
		t.Fatalf("Apply 失敗: %v", err)
	}
	if applied.LatestVersion != "v0.2.0" {
		t.Fatalf("Apply 版本不符: %+v", applied)
	}
	afterGood, _ := os.ReadFile(binPath)
	if string(afterGood) != string(newBin) {
		t.Fatalf("套用後二進位內容不符: got=%q", string(afterGood))
	}
}
