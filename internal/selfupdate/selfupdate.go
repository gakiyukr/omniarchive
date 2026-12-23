// Package selfupdate 實作透過 GitHub Releases 檢查並一鍵自我更新純 Go 靜態裸二進位。
// 遵循本倉庫發版規則：僅下載 omniarchive-linux-amd64 / omniarchive-linux-arm64，
// 並強制驗證 GitHub Releases 原生提供的 SHA-256 Digest。
package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const DefaultRepo = "gakiyukr/telegram-archive"

// CheckResult 描述線上最新版本偵測結果。
type CheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	AssetName       string `json:"asset_name"`
	DownloadURL     string `json:"download_url,omitempty"`
	SHA256          string `json:"sha256,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	ReleaseNotes    string `json:"release_notes,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	CanApply        bool   `json:"can_apply"`
	Reason          string `json:"reason,omitempty"`
}

// Updater 負責向 GitHub Releases 查詢並原子替換當前二進位。
type Updater struct {
	Repo           string
	CurrentVersion string
	APIBase        string // 空 = https://api.github.com（測試可覆寫）
	HTTP           *http.Client
	BinaryPath     string // 空 = os.Executable() 解析
	GOOS           string // 空 = runtime.GOOS
	GOARCH         string // 空 = runtime.GOARCH
}

func (u *Updater) repo() string {
	if strings.TrimSpace(u.Repo) != "" {
		return strings.TrimSpace(u.Repo)
	}
	return DefaultRepo
}

func (u *Updater) apiBase() string {
	if strings.TrimSpace(u.APIBase) != "" {
		return strings.TrimRight(u.APIBase, "/")
	}
	return "https://api.github.com"
}

func (u *Updater) httpClient() *http.Client {
	if u.HTTP != nil {
		return u.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (u *Updater) targetAssetName() string {
	goos := u.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := u.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return fmt.Sprintf("omniarchive-%s-%s", goos, goarch)
}

func (u *Updater) exePath() (string, error) {
	if strings.TrimSpace(u.BinaryPath) != "" {
		return u.BinaryPath, nil
	}
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

type ghRelease struct {
	TagName     string    `json:"tag_name"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	PublishedAt string    `json:"published_at"`
	Assets      []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
	Size               int64  `json:"size"`
}

// Check 查詢 GitHub 最新 Release 並評估目前環境是否可套用一鍵更新。
func (u *Updater) Check(ctx context.Context) (*CheckResult, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", u.apiBase(), u.repo())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "omniarchive-selfupdate")

	resp, err := u.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("selfupdate: 查詢 GitHub Release 失敗: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("selfupdate: GitHub API 回應 HTTP %d", resp.StatusCode)
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("selfupdate: 解析 Release 回應失敗: %w", err)
	}

	assetName := u.targetAssetName()
	res := &CheckResult{
		CurrentVersion: u.CurrentVersion,
		LatestVersion:  rel.TagName,
		AssetName:      assetName,
		ReleaseURL:     rel.HTMLURL,
		ReleaseNotes:   rel.Body,
		PublishedAt:    rel.PublishedAt,
	}

	for _, a := range rel.Assets {
		if a.Name == assetName {
			res.DownloadURL = a.BrowserDownloadURL
			if strings.HasPrefix(a.Digest, "sha256:") {
				res.SHA256 = strings.TrimPrefix(a.Digest, "sha256:")
			}
			break
		}
	}

	cmp, cmpErr := CompareSemver(u.CurrentVersion, rel.TagName)
	if cmpErr == nil && cmp < 0 {
		res.UpdateAvailable = true
	} else if cmpErr != nil && rel.TagName != "" && rel.TagName != u.CurrentVersion {
		// 開發版（如 0.1.0-dev）遇到正式版標籤時亦視為有新版可用
		res.UpdateAvailable = true
	}

	switch {
	case res.DownloadURL == "":
		res.CanApply = false
		res.Reason = fmt.Sprintf("此版本未包含適用於當前平台的產物 %s", assetName)
	case !res.UpdateAvailable:
		res.CanApply = false
		res.Reason = "目前已是最新版本"
	default:
		if exe, err := u.exePath(); err != nil {
			res.CanApply = false
			res.Reason = "無法定位執行檔路徑：" + err.Error()
		} else if !dirWritable(filepath.Dir(exe)) {
			res.CanApply = false
			res.Reason = fmt.Sprintf("服務帳號對執行檔目錄 %s 沒有寫入權限（請手動以 root 替換或授權）", filepath.Dir(exe))
		} else {
			res.CanApply = true
		}
	}
	return res, nil
}

// Apply 下載最新對應架構裸二進位、強制驗證 SHA-256 Digest，並原子替換當前執行檔。
func (u *Updater) Apply(ctx context.Context) (*CheckResult, error) {
	info, err := u.Check(ctx)
	if err != nil {
		return nil, err
	}
	if !info.UpdateAvailable {
		return info, errors.New("selfupdate: 目前已是最新版本，無需更新")
	}
	if !info.CanApply {
		return info, fmt.Errorf("selfupdate: 無法自動更新：%s", info.Reason)
	}
	if info.SHA256 == "" {
		return info, errors.New("selfupdate: GitHub Release 資產缺少 SHA-256 Digest，拒絕未校驗替換")
	}
	exe, err := u.exePath()
	if err != nil {
		return info, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.DownloadURL, nil)
	if err != nil {
		return info, err
	}
	req.Header.Set("User-Agent", "omniarchive-selfupdate")
	resp, err := u.httpClient().Do(req)
	if err != nil {
		return info, fmt.Errorf("selfupdate: 下載新版二進位失敗: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return info, fmt.Errorf("selfupdate: 下載失敗（HTTP %d）", resp.StatusCode)
	}

	dir := filepath.Dir(exe)
	tmpFile, err := os.CreateTemp(dir, ".omniarchive-update-*")
	if err != nil {
		return info, fmt.Errorf("selfupdate: 建立暫存檔失敗: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(resp.Body, 256<<20)); err != nil {
		_ = tmpFile.Close()
		return info, fmt.Errorf("selfupdate: 寫入暫存檔失敗: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return info, err
	}
	if err := tmpFile.Close(); err != nil {
		return info, err
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotSHA, info.SHA256) {
		return info, fmt.Errorf("selfupdate: SHA-256 校驗失敗（預期 %s，實際 %s）", info.SHA256, gotSHA)
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return info, fmt.Errorf("selfupdate: 設定執行權限失敗: %w", err)
	}

	// 一步原子替換：Linux 允許 rename 直接覆蓋正在執行的 inode，中間不存在
	// 「執行檔不存在」的窗口（舊做法先 rename 到 .old 再 rename 新檔，斷電即失去執行檔）。
	// 舊版以硬連結保留一份供回滾；檔案系統不支援硬連結時退回純覆蓋。
	oldPath := exe + ".old"
	_ = os.Remove(oldPath)
	if err := os.Link(exe, oldPath); err != nil {
		oldPath = ""
	}
	if err := os.Rename(tmpPath, exe); err != nil {
		if oldPath != "" {
			_ = os.Remove(exe)
			_ = os.Link(oldPath, exe)
		}
		return info, fmt.Errorf("selfupdate: 替換執行檔失敗: %w", err)
	}
	cleanupTmp = false
	return info, nil
}

// CompareSemver 比較兩個語意化版本（忽略開頭 'v'）：回傳 -1（a < b）、0（相等）、1（a > b）。
func CompareSemver(a, b string) (int, error) {
	pa, preA, err := parseSemver(a)
	if err != nil {
		return 0, err
	}
	pb, preB, err := parseSemver(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1, nil
		}
		if pa[i] > pb[i] {
			return 1, nil
		}
	}
	// 同主次修訂號：帶預發布後綴（如 -dev/-rc.1）小於正式版
	switch {
	case preA != "" && preB == "":
		return -1, nil
	case preA == "" && preB != "":
		return 1, nil
	case preA < preB:
		return -1, nil
	case preA > preB:
		return 1, nil
	default:
		return 0, nil
	}
}

func parseSemver(v string) ([3]int, string, error) {
	var out [3]int
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	if s == "" {
		return out, "", errors.New("空版本號")
	}
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, "", fmt.Errorf("非標準 semver: %q", v)
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, "", fmt.Errorf("無效版本數字: %q", v)
		}
		out[i] = n
	}
	return out, pre, nil
}

func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".omniarchive-perm-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}
