package external

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// ChromeVariantChrome 下載完整版 Google Chrome for Testing（相容所有無頭與下載特性，預設推薦）。
	ChromeVariantChrome = "chrome"
	// ChromeVariantHeadlessShell 下載輕量專用的 Chrome Headless Shell。
	ChromeVariantHeadlessShell = "chrome-headless-shell"

	defaultChromeForTestingMetadataURL = "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"
	chromeInstallMaxZipBytes           = 600 << 20 // 600 MiB 安全上限
	chromeInstallMaxExtractedBytes     = 1500 << 20
)

var allowedChromeDownloadHosts = map[string]bool{
	"googlechromelabs.github.io": true,
	"storage.googleapis.com":     true,
	"edgedl.me.gvt1.com":         true,
}

// ErrChromeInstallInProgress 表示目前已有另一個 Chrome 安裝作業進行中。
var ErrChromeInstallInProgress = errors.New("external: Chrome 安裝作業正在進行中，請稍候完成或先取消")

// NormalizeChromeVariant 正規化瀏覽器安裝版本（chrome / chrome-headless-shell）。
func NormalizeChromeVariant(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case ChromeVariantHeadlessShell, "headless-shell", "headless_shell":
		return ChromeVariantHeadlessShell
	default:
		return ChromeVariantChrome
	}
}

// ChromeForTestingPlatform 將 Go 的 GOOS/GOARCH 對應至 Chrome for Testing 官方平台識別碼。
func ChromeForTestingPlatform(goos, goarch string) (string, bool) {
	switch goos {
	case "linux":
		switch goarch {
		case "amd64":
			return "linux64", true
		case "arm64":
			return "linux-arm64", true
		}
	case "windows":
		switch goarch {
		case "amd64":
			return "win64", true
		case "386":
			return "win32", true
		}
	case "darwin":
		switch goarch {
		case "arm64":
			return "mac-arm64", true
		case "amd64":
			return "mac-x64", true
		}
	}
	return "", false
}

// ChromeManagedDir 回傳程式託管 Chrome 的安裝根目錄（<data_dir>/chrome）。
func ChromeManagedDir(dataDir string) string {
	return filepath.Join(strings.TrimSpace(dataDir), "chrome")
}

// ManagedChromeInfo 記錄由程式一鍵安裝在 <data_dir>/chrome 內的瀏覽器元資料。
type ManagedChromeInfo struct {
	Variant     string `json:"variant"`
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	ExecPath    string `json:"exec_path"`
	InstalledAt int64  `json:"installed_at"`
}

// ReadManagedChrome 讀取 <data_dir>/chrome/managed.json，並確認執行檔確實存在。
func ReadManagedChrome(dataDir string) (*ManagedChromeInfo, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, nil
	}
	metaPath := filepath.Join(ChromeManagedDir(dataDir), "managed.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var info ManagedChromeInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	if strings.TrimSpace(info.ExecPath) == "" {
		return nil, nil
	}
	if st, err := os.Stat(info.ExecPath); err != nil || st.IsDir() {
		return nil, nil
	}
	return &info, nil
}

// RemoveManagedChrome 移除程式託管於 <data_dir>/chrome 的全部安裝檔案。
func RemoveManagedChrome(dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("external: 缺少資料目錄路徑")
	}
	return os.RemoveAll(ChromeManagedDir(dataDir))
}

// ChromeInstallState 描述背景安裝作業的即時狀態與進度。
type ChromeInstallState struct {
	Status          string   `json:"status"` // idle | running | completed | failed | cancelled
	Phase           string   `json:"phase,omitempty"`
	Variant         string   `json:"variant,omitempty"`
	Version         string   `json:"version,omitempty"`
	DownloadedBytes int64    `json:"downloaded_bytes"`
	TotalBytes      int64    `json:"total_bytes"`
	Percent         int      `json:"percent"`
	InstalledPath   string   `json:"installed_path,omitempty"`
	BinaryVersion   string   `json:"binary_version,omitempty"`
	Message         string   `json:"message,omitempty"`
	Error           string   `json:"error,omitempty"`
	MissingLibs     []string `json:"missing_libs,omitempty"`
	DepHint         string   `json:"dep_hint,omitempty"`
	StartedAt       int64    `json:"started_at,omitempty"`
	FinishedAt      int64    `json:"finished_at,omitempty"`
}

// ChromeStatusView 彙整目前伺服器的 Chrome 可用狀態、託管安裝與進行中的安裝進度。
type ChromeStatusView struct {
	Platform       string             `json:"platform"`
	Supported      bool               `json:"supported"`
	ConfiguredPath string             `json:"configured_path"`
	EffectivePath  string             `json:"effective_path"`
	Available      bool               `json:"available"`
	ManagedPath    string             `json:"managed_path,omitempty"`
	ManagedVersion string             `json:"managed_version,omitempty"`
	ManagedVariant string             `json:"managed_variant,omitempty"`
	MissingLibs    []string           `json:"missing_libs,omitempty"`
	DepHint        string             `json:"dep_hint,omitempty"`
	Install        ChromeInstallState `json:"install"`
}

// InspectChromeEnvironment 檢查本機 Chrome 設定路徑、託管版本與共享函式庫依賴狀態。
func InspectChromeEnvironment(ctx context.Context, dataDir, configuredPath string, installState ChromeInstallState) ChromeStatusView {
	plat, supported := ChromeForTestingPlatform(runtime.GOOS, runtime.GOARCH)
	if plat == "" {
		plat = runtime.GOOS + "/" + runtime.GOARCH
	}
	view := ChromeStatusView{
		Platform:       plat,
		Supported:      supported,
		ConfiguredPath: strings.TrimSpace(configuredPath),
		Install:        installState,
	}
	if managed, err := ReadManagedChrome(dataDir); err == nil && managed != nil {
		view.ManagedPath = managed.ExecPath
		view.ManagedVersion = managed.Version
		view.ManagedVariant = managed.Variant
	}

	eff, avail := resolveEffectiveChrome(configuredPath, view.ManagedPath)
	view.EffectivePath = eff
	view.Available = avail

	if avail && runtime.GOOS == "linux" {
		if missing := checkLinuxMissingLibs(ctx, eff); len(missing) > 0 {
			view.MissingLibs = missing
			view.DepHint = linuxChromeDepInstallHint()
		}
	}
	return view
}

func resolveEffectiveChrome(configuredPath, managedPath string) (string, bool) {
	if p := strings.TrimSpace(configuredPath); p != "" {
		if found, err := exec.LookPath(p); err == nil {
			return found, true
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
		return p, false
	}
	if managedPath != "" {
		if st, err := os.Stat(managedPath); err == nil && !st.IsDir() {
			return managedPath, true
		}
	}
	for _, cand := range chromeCandidates {
		if found, err := exec.LookPath(cand); err == nil {
			return found, true
		}
	}
	return "", false
}

// ChromeInstallRequest 為啟動一鍵安裝並配置 Chrome 的參數。
type ChromeInstallRequest struct {
	DataDir       string
	Variant       string // chrome（預設）| chrome-headless-shell
	ProxyURL      string // 選填：下載安裝包使用的外部代理
	AutoConfigure bool   // 安裝完成後是否自動寫入設定並啟用 Chrome 引擎
	MetadataURL   string // 測試用：覆寫官方版本清單 JSON URL
	AllowPrivate  bool   // 測試用：允許存取 httptest.Server
	Platform      string // 測試用：覆寫目標平台（預設依 runtime.GOOS/GOARCH）
	SkipExecCheck bool   // 測試用：略過執行 --version 與 ldd 驗證
	OnConfigured  func(ctx context.Context, execPath string, info ManagedChromeInfo) error
}

// ChromeInstaller 管理單一背景 Chrome 安裝作業（全系統互斥並發，支援狀態輪詢與取消）。
type ChromeInstaller struct {
	mu      sync.Mutex
	state   ChromeInstallState
	cancel  context.CancelFunc
	running bool
}

// NewChromeInstaller 建立背景 Chrome 安裝管理器。
func NewChromeInstaller() *ChromeInstaller {
	return &ChromeInstaller{
		state: ChromeInstallState{Status: "idle"},
	}
}

// Status 回傳當前安裝狀態的深拷貝快照。
func (ci *ChromeInstaller) Status() ChromeInstallState {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	cp := ci.state
	if len(ci.state.MissingLibs) > 0 {
		cp.MissingLibs = append([]string(nil), ci.state.MissingLibs...)
	}
	return cp
}

// IsRunning 回報目前是否正在安裝中。
func (ci *ChromeInstaller) IsRunning() bool {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.running
}

// Cancel 取消正在進行中的安裝作業。
func (ci *ChromeInstaller) Cancel() bool {
	ci.mu.Lock()
	cancel := ci.cancel
	running := ci.running
	ci.mu.Unlock()
	if !running || cancel == nil {
		return false
	}
	cancel()
	return true
}

// Start 啟動背景安裝任務；若已有任務進行中會回傳 ErrChromeInstallInProgress。
func (ci *ChromeInstaller) Start(req ChromeInstallRequest) (ChromeInstallState, error) {
	if strings.TrimSpace(req.DataDir) == "" {
		return ChromeInstallState{}, errors.New("external: 缺少資料目錄，無法安裝 Chrome")
	}
	if err := ValidateProxyURL(req.ProxyURL); err != nil {
		return ChromeInstallState{}, err
	}
	plat := strings.TrimSpace(req.Platform)
	if plat == "" {
		var ok bool
		plat, ok = ChromeForTestingPlatform(runtime.GOOS, runtime.GOARCH)
		if !ok {
			return ChromeInstallState{}, fmt.Errorf("external: 目前系統架構（%s/%s）暫不支援官方 Chrome for Testing 一鍵安裝，請手動安裝系統 Chromium 並填入路徑", runtime.GOOS, runtime.GOARCH)
		}
	}
	req.Platform = plat
	req.Variant = NormalizeChromeVariant(req.Variant)

	ci.mu.Lock()
	if ci.running {
		st := ci.state
		ci.mu.Unlock()
		return st, ErrChromeInstallInProgress
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	ci.running = true
	ci.cancel = cancel
	ci.state = ChromeInstallState{
		Status:    "running",
		Phase:     "metadata",
		Variant:   req.Variant,
		Message:   "正在向 Google 官方查詢最新 Chrome 穩定版…",
		StartedAt: time.Now().UnixMilli(),
	}
	snap := ci.state
	ci.mu.Unlock()

	go ci.run(ctx, cancel, req)
	return snap, nil
}

func (ci *ChromeInstaller) update(fn func(*ChromeInstallState)) {
	ci.mu.Lock()
	fn(&ci.state)
	ci.mu.Unlock()
}

func (ci *ChromeInstaller) run(ctx context.Context, cancel context.CancelFunc, req ChromeInstallRequest) {
	defer func() {
		cancel()
		ci.mu.Lock()
		ci.running = false
		ci.cancel = nil
		ci.mu.Unlock()
	}()

	finishErr := func(err error) {
		status := "failed"
		msg := "安裝失敗"
		errText := redactErr(err.Error(), req.ProxyURL)
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			status = "cancelled"
			msg = "已取消安裝"
			errText = "使用者已取消安裝作業"
		}
		ci.update(func(s *ChromeInstallState) {
			s.Status = status
			s.Message = msg
			s.Error = errText
			s.FinishedAt = time.Now().UnixMilli()
		})
	}

	// 1. 取得 Chrome for Testing 官方版本與下載位址
	ver, dlURL, err := resolveChromeDownload(ctx, req)
	if err != nil {
		finishErr(err)
		return
	}
	ci.update(func(s *ChromeInstallState) {
		s.Phase = "downloading"
		s.Version = ver
		s.Message = fmt.Sprintf("正在下載 %s %s（%s）…", req.Variant, ver, req.Platform)
	})

	// 2. 下載 ZIP 至託管目錄暫存檔
	managedRoot := ChromeManagedDir(req.DataDir)
	if err := os.MkdirAll(managedRoot, 0o750); err != nil {
		finishErr(fmt.Errorf("建立 Chrome 託管目錄失敗：%w", err))
		return
	}
	ts := time.Now().UnixNano()
	zipPath := filepath.Join(managedRoot, fmt.Sprintf(".download-%d.zip", ts))
	stagingDir := filepath.Join(managedRoot, fmt.Sprintf(".staging-%d", ts))
	defer func() {
		_ = os.Remove(zipPath)
		_ = os.RemoveAll(stagingDir)
	}()

	if err := downloadChromeArchive(ctx, dlURL, zipPath, req, func(done, total int64) {
		pct := 0
		if total > 0 {
			pct = int(done * 100 / total)
			if pct > 100 {
				pct = 100
			}
		}
		ci.update(func(s *ChromeInstallState) {
			s.DownloadedBytes = done
			s.TotalBytes = total
			s.Percent = pct
		})
	}); err != nil {
		finishErr(err)
		return
	}

	// 3. 解壓至暫存目錄並定位主執行檔
	ci.update(func(s *ChromeInstallState) {
		s.Phase = "extracting"
		s.Percent = 100
		s.Message = "正在解壓安裝包並設定執行權限…"
	})
	if err := extractChromeZip(ctx, zipPath, stagingDir); err != nil {
		finishErr(err)
		return
	}
	relExec, err := findExtractedChromeBinary(stagingDir, req.Variant)
	if err != nil {
		finishErr(err)
		return
	}

	// 4. 原子切換至 <data_dir>/chrome/current
	currentDir := filepath.Join(managedRoot, "current")
	backupDir := filepath.Join(managedRoot, fmt.Sprintf(".backup-%d", ts))
	hadOld := false
	if _, statErr := os.Stat(currentDir); statErr == nil {
		if err := os.Rename(currentDir, backupDir); err != nil {
			finishErr(fmt.Errorf("備份舊版 Chrome 目錄失敗：%w", err))
			return
		}
		hadOld = true
	}
	if err := os.Rename(stagingDir, currentDir); err != nil {
		if hadOld {
			_ = os.Rename(backupDir, currentDir)
		}
		finishErr(fmt.Errorf("切換新版 Chrome 目錄失敗：%w", err))
		return
	}
	if hadOld {
		_ = os.RemoveAll(backupDir)
	}

	finalExec := filepath.Join(currentDir, relExec)
	_ = os.Chmod(finalExec, 0o755)
	info := ManagedChromeInfo{
		Variant:     req.Variant,
		Version:     ver,
		Platform:    req.Platform,
		ExecPath:    finalExec,
		InstalledAt: time.Now().UnixMilli(),
	}
	if metaRaw, err := json.MarshalIndent(info, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(managedRoot, "managed.json"), metaRaw, 0o600)
	}

	// 5. 驗證執行檔與 Linux 共享函式庫依賴
	ci.update(func(s *ChromeInstallState) {
		s.Phase = "verifying"
		s.InstalledPath = finalExec
		s.Message = "正在檢查執行檔與系統依賴…"
	})
	var (
		binVer      string
		missingLibs []string
		depHint     string
	)
	if !req.SkipExecCheck {
		if runtime.GOOS == "linux" {
			missingLibs = checkLinuxMissingLibs(ctx, finalExec)
			if len(missingLibs) > 0 {
				depHint = linuxChromeDepInstallHint()
			}
		}
		if len(missingLibs) == 0 {
			vctx, vcancel := context.WithTimeout(ctx, 15*time.Second)
			out, verr := exec.CommandContext(vctx, finalExec, "--version").CombinedOutput()
			vcancel()
			if verr == nil {
				binVer = strings.TrimSpace(string(out))
			} else if runtime.GOOS == "linux" && strings.Contains(string(out), "error while loading shared libraries") {
				depHint = linuxChromeDepInstallHint()
			}
		}
	}

	// 6. 自動寫入設定（mediafire.chrome_path 與 mediafire.engine）
	if req.AutoConfigure && req.OnConfigured != nil {
		ci.update(func(s *ChromeInstallState) {
			s.Phase = "configuring"
			s.Message = "正在自動寫入 Chrome 路徑與下載引擎設定…"
		})
		if err := req.OnConfigured(ctx, finalExec, info); err != nil {
			finishErr(fmt.Errorf("Chrome 已安裝至 %s，但自動寫入設定失敗：%w", finalExec, err))
			return
		}
	}

	doneMsg := fmt.Sprintf("已完成安裝並自動配置 %s %s", req.Variant, ver)
	if len(missingLibs) > 0 {
		doneMsg = fmt.Sprintf("已安裝並配置 %s %s，但偵測到缺少 %d 個系統共享函式庫，請先依下方指令補齊後再測試", req.Variant, ver, len(missingLibs))
	} else if !req.AutoConfigure {
		doneMsg = fmt.Sprintf("已完成安裝 %s %s", req.Variant, ver)
	}
	ci.update(func(s *ChromeInstallState) {
		s.Status = "completed"
		s.Phase = "done"
		s.InstalledPath = finalExec
		s.BinaryVersion = binVer
		s.MissingLibs = missingLibs
		s.DepHint = depHint
		s.Message = doneMsg
		s.FinishedAt = time.Now().UnixMilli()
	})
}

func resolveChromeDownload(ctx context.Context, req ChromeInstallRequest) (version, downloadURL string, err error) {
	metaURL := strings.TrimSpace(req.MetadataURL)
	if metaURL == "" {
		metaURL = defaultChromeForTestingMetadataURL
	}
	if !req.AllowPrivate {
		if err := validateOfficialChromeURL(metaURL); err != nil {
			return "", "", err
		}
	}
	client, err := NewSafeHTTPClientWithProxy(30*time.Second, req.AllowPrivate, req.ProxyURL, req.ProxyURL == "", false)
	if err != nil {
		return "", "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return "", "", err
	}
	httpReq.Header.Set("User-Agent", mediaFireBrowserUA)
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", "", fmt.Errorf("查詢 Chrome for Testing 版本資訊失敗：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Chrome for Testing 版本端點回應 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", "", fmt.Errorf("讀取 Chrome 版本資訊失敗：%w", err)
	}

	var wire struct {
		Channels struct {
			Stable struct {
				Version   string `json:"version"`
				Downloads map[string][]struct {
					Platform string `json:"platform"`
					URL      string `json:"url"`
				} `json:"downloads"`
			} `json:"Stable"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", "", fmt.Errorf("解析 Chrome 版本 JSON 失敗：%w", err)
	}
	ver := strings.TrimSpace(wire.Channels.Stable.Version)
	entries := wire.Channels.Stable.Downloads[req.Variant]
	for _, it := range entries {
		if strings.EqualFold(strings.TrimSpace(it.Platform), req.Platform) && strings.TrimSpace(it.URL) != "" {
			u := strings.TrimSpace(it.URL)
			if !req.AllowPrivate {
				if err := validateOfficialChromeURL(u); err != nil {
					return "", "", err
				}
			}
			return ver, u, nil
		}
	}
	return "", "", fmt.Errorf("官方清單中找不到 %s 對應平台 %s 的安裝包", req.Variant, req.Platform)
}

func validateOfficialChromeURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("無效下載網址：%w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("僅允許 HTTPS 官方下載來源")
	}
	host := strings.ToLower(u.Hostname())
	if !allowedChromeDownloadHosts[host] {
		return fmt.Errorf("拒絕非官方 Chrome 下載網域：%s", host)
	}
	return CheckSafePublicURL(raw)
}

func downloadChromeArchive(
	ctx context.Context,
	dlURL, dstPath string,
	req ChromeInstallRequest,
	onProgress func(done, total int64),
) error {
	client, err := NewSafeHTTPClientWithProxy(0, req.AllowPrivate, req.ProxyURL, req.ProxyURL == "", false)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("User-Agent", mediaFireBrowserUA)
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("下載 Chrome 安裝包失敗：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下載 Chrome 安裝包回應 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > chromeInstallMaxZipBytes {
		return fmt.Errorf("安裝包大小（%d bytes）超過安全上限", resp.ContentLength)
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("建立安裝暫存檔失敗：%w", err)
	}
	defer f.Close()

	buf := make([]byte, 128<<10)
	var done int64
	lastEmit := time.Now()
	total := resp.ContentLength
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			done += int64(n)
			if done > chromeInstallMaxZipBytes {
				return errors.New("下載大小超過安全上限")
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return fmt.Errorf("寫入暫存檔失敗：%w", werr)
			}
			if onProgress != nil && time.Since(lastEmit) >= 250*time.Millisecond {
				lastEmit = time.Now()
				onProgress(done, total)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return fmt.Errorf("下載安裝包中斷：%w", rerr)
		}
	}
	if onProgress != nil {
		onProgress(done, total)
	}
	return f.Sync()
}

// extractChromeZip 使用純 Go 標準庫安全解壓官方安裝包，防 Zip Slip、超額膨脹與目錄逃逸符號連結。
func extractChromeZip(ctx context.Context, zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("開啟安裝包失敗：%w", err)
	}
	defer zr.Close()

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDest, 0o750); err != nil {
		return err
	}

	var totalWritten int64
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		cleanRel := filepath.Clean(f.Name)
		if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("安裝包包含非法路徑：%s", f.Name)
		}
		targetPath := filepath.Join(absDest, cleanRel)
		if targetPath != absDest && !strings.HasPrefix(targetPath, absDest+string(filepath.Separator)) {
			return fmt.Errorf("安裝包路徑逃逸目標目錄：%s", f.Name)
		}

		mode := f.Mode()
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}

		// 處理 ZIP 符號連結（macOS .app bundle 或 Linux 內部相對連結）
		if mode&os.ModeSymlink != 0 {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			linkBytes, rerr := io.ReadAll(io.LimitReader(rc, 4096))
			_ = rc.Close()
			if rerr != nil {
				return rerr
			}
			linkTarget := strings.TrimSpace(string(linkBytes))
			resolved := linkTarget
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Clean(filepath.Join(filepath.Dir(targetPath), linkTarget))
			}
			if !strings.HasPrefix(resolved, absDest+string(filepath.Separator)) && resolved != absDest {
				return fmt.Errorf("安裝包包含指向外部的符號連結：%s -> %s", f.Name, linkTarget)
			}
			_ = os.Remove(targetPath)
			if err := os.Symlink(linkTarget, targetPath); err != nil {
				return err
			}
			continue
		}

		rc, err := f.Open()
		if err != nil {
			return err
		}
		perm := mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			_ = rc.Close()
			return err
		}
		n, cerr := io.Copy(outFile, io.LimitReader(rc, chromeInstallMaxExtractedBytes-totalWritten+1))
		_ = rc.Close()
		werr := outFile.Close()
		if cerr != nil {
			return fmt.Errorf("解壓檔案 %s 失敗：%w", f.Name, cerr)
		}
		if werr != nil {
			return werr
		}
		totalWritten += n
		if totalWritten > chromeInstallMaxExtractedBytes {
			return errors.New("解壓後總大小超過安全上限")
		}
	}
	return nil
}

// findExtractedChromeBinary 在解壓目錄內尋找目標瀏覽器主執行檔並回傳相對路徑。
func findExtractedChromeBinary(stagingDir, variant string) (string, error) {
	names := []string{"chrome", "chrome.exe"}
	if variant == ChromeVariantHeadlessShell {
		names = []string{"chrome-headless-shell", "chrome-headless-shell.exe", "headless_shell"}
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}

	var matched string
	_ = filepath.WalkDir(stagingDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		base := d.Name()
		if want[base] {
			// macOS 完整 .app 優先挑 Contents/MacOS/ 下的執行檔
			rel, rerr := filepath.Rel(stagingDir, p)
			if rerr == nil {
				if matched == "" || len(rel) < len(matched) {
					matched = rel
				}
			}
		}
		return nil
	})
	if matched == "" {
		return "", fmt.Errorf("安裝包內找不到 %s 主執行檔", variant)
	}
	return matched, nil
}

// checkLinuxMissingLibs 於 Linux 透過 ldd 檢測瀏覽器執行檔缺少哪些共享函式庫。
func checkLinuxMissingLibs(ctx context.Context, binPath string) []string {
	if runtime.GOOS != "linux" || strings.TrimSpace(binPath) == "" {
		return nil
	}
	if _, err := exec.LookPath("ldd"); err != nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(lctx, "ldd", binPath).CombinedOutput()
	if err != nil && len(out) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var missing []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "=> not found") {
			continue
		}
		lib := strings.TrimSpace(strings.SplitN(line, "=>", 2)[0])
		if lib != "" && !seen[lib] {
			seen[lib] = true
			missing = append(missing, lib)
		}
	}
	return missing
}

func linuxChromeDepInstallHint() string {
	return "sudo apt-get update && sudo apt-get install -y libnss3 libnspr4 libatk1.0-0 libatk-bridge2.0-0 libcups2 libdrm2 libxkbcommon0 libxcomposite1 libxdamage1 libxfixes3 libxrandr2 libgbm1 libpango-1.0-0 libcairo2 libasound2t64 || sudo apt-get install -y libasound2"
}
