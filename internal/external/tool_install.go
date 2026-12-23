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
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 受管工具模組識別名稱（與 API / 前端路由一一對應）。
const (
	Tool7z     = "7z"
	ToolAria2  = "aria2"
	ToolYtdlp  = "ytdlp"
	ToolRclone = "rclone"
)

// AllManagedTools 為支援模組化一鍵安裝的全部依賴工具順序清單。
var AllManagedTools = []string{Tool7z, ToolAria2, ToolYtdlp, ToolRclone}

// ErrToolInstallInProgress 表示同一工具目前已有安裝作業進行中。
var ErrToolInstallInProgress = errors.New("external: 該工具安裝作業正在進行中，請稍候完成或先取消")

const (
	toolMaxDownloadBytes  = 250 << 20 // 250 MiB 安全上限
	toolMaxExtractedBytes = 400 << 20
)

var allowedToolDownloadHosts = map[string]bool{
	"api.github.com":                        true,
	"github.com":                            true,
	"objects.githubusercontent.com":         true,
	"release-assets.githubusercontent.com":  true,
	"downloads.rclone.org":                  true,
}

// ValidManagedTool 檢查工具識別名是否在受管清單中。
func ValidManagedTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case Tool7z, ToolAria2, ToolYtdlp, ToolRclone:
		return true
	default:
		return false
	}
}

// ToolManagedDir 回傳指定工具的程式託管根目錄（<data_dir>/tools/<name>）。
func ToolManagedDir(dataDir, tool string) string {
	return filepath.Join(strings.TrimSpace(dataDir), "tools", strings.ToLower(strings.TrimSpace(tool)))
}

// ManagedToolInfo 記錄已由程式一鍵安裝於 <data_dir>/tools/<name>/managed.json 的元資料。
type ManagedToolInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	ExecPath    string `json:"exec_path"`
	InstalledAt int64  `json:"installed_at"`
}

// ReadManagedTool 讀取指定工具的 managed.json 並確認執行檔真實存在於磁碟。
func ReadManagedTool(dataDir, tool string) (*ManagedToolInfo, error) {
	if strings.TrimSpace(dataDir) == "" || !ValidManagedTool(tool) {
		return nil, nil
	}
	metaPath := filepath.Join(ToolManagedDir(dataDir, tool), "managed.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var info ManagedToolInfo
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

// RemoveManagedTool 移除程式託管於 <data_dir>/tools/<name> 的全部檔案。
func RemoveManagedTool(dataDir, tool string) error {
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("external: 缺少資料目錄路徑")
	}
	if !ValidManagedTool(tool) {
		return fmt.Errorf("external: 不支援的工具模組：%s", tool)
	}
	return os.RemoveAll(ToolManagedDir(dataDir, tool))
}

// ToolInstallState 描述單一工具背景安裝作業的即時狀態與進度。
type ToolInstallState struct {
	Status          string `json:"status"` // idle | running | completed | failed | cancelled
	Phase           string `json:"phase,omitempty"`
	Version         string `json:"version,omitempty"`
	DownloadedBytes int64  `json:"downloaded_bytes"`
	TotalBytes      int64  `json:"total_bytes"`
	Percent         int    `json:"percent"`
	InstalledPath   string `json:"installed_path,omitempty"`
	BinaryVersion   string `json:"binary_version,omitempty"`
	Message         string `json:"message,omitempty"`
	Error           string `json:"error,omitempty"`
	StartedAt       int64  `json:"started_at,omitempty"`
	FinishedAt      int64  `json:"finished_at,omitempty"`
}

// ToolStatusView 彙整單一依賴工具的可用狀態、託管資訊、安裝進度與（Aria2 專用）守護進程狀態。
type ToolStatusView struct {
	Name           string           `json:"name"`
	Label          string           `json:"label"`
	Platform       string           `json:"platform"`
	Supported      bool             `json:"supported"`
	ConfiguredPath string           `json:"configured_path"`
	EffectivePath  string           `json:"effective_path"`
	Available      bool             `json:"available"`
	ManagedPath    string           `json:"managed_path,omitempty"`
	ManagedVersion string           `json:"managed_version,omitempty"`
	DaemonRunning  bool             `json:"daemon_running,omitempty"`
	DaemonPID      int              `json:"daemon_pid,omitempty"`
	DaemonRPCURL   string           `json:"daemon_rpc_url,omitempty"`
	DaemonError    string           `json:"daemon_error,omitempty"`
	Install        ToolInstallState `json:"install"`
}

// ToolInstallRequest 為啟動單一工具背景安裝的參數。
type ToolInstallRequest struct {
	DataDir        string
	ProxyURL       string
	ReleaseAPIURL  string // 測試用：覆寫 GitHub Releases API 網址
	AllowPrivate   bool   // 測試用：允許連向本地測試伺服器
	GOOS           string // 測試用：覆寫目標作業系統
	GOARCH         string // 測試用：覆寫目標 CPU 架構
	SkipExecCheck  bool   // 測試用：略過 --version 驗證
	OnConfigured   func(ctx context.Context, execPath string, info ManagedToolInfo) error
}

type toolSpec struct {
	label          string
	repo           string // GitHub owner/repo
	lookCandidates []string
	versionArgs    []string
	// matchAsset 判斷 Release 資產檔名是否符合指定 linux 架構（amd64 / arm64）。
	matchAsset func(assetName, goarch string) bool
	// extractKind：raw（單檔直接落地）| zip（Go 內建解壓）| tarxz（呼叫 tar -xJf）
	extractKind string
	// binaryCandidates：解壓後依序優先取用的執行檔基名（空表示 raw 單檔）
	binaryCandidates []string
	destBinaryName   string
}

var toolSpecs = map[string]toolSpec{
	Tool7z: {
		label:          "7-Zip (7zz)",
		repo:           "ip7z/7zip",
		lookCandidates: []string{"7zzs", "7zz", "7z"},
		versionArgs:    []string{"i"},
		matchAsset: func(name, goarch string) bool {
			low := strings.ToLower(name)
			if !strings.HasSuffix(low, ".tar.xz") {
				return false
			}
			switch goarch {
			case "amd64":
				return strings.Contains(low, "linux-x64")
			case "arm64":
				return strings.Contains(low, "linux-arm64")
			default:
				return false
			}
		},
		extractKind:      "tarxz",
		binaryCandidates: []string{"7zzs", "7zz"},
		destBinaryName:   "7zz",
	},
	ToolAria2: {
		label:          "Aria2 Next (aria2-next)",
		repo:           "AnInsomniacy/aria2-next",
		lookCandidates: []string{"aria2-next", "aria2c"},
		versionArgs:    []string{"--version"},
		matchAsset: func(name, goarch string) bool {
			low := strings.ToLower(name)
			if !strings.HasPrefix(low, "aria2-next-") || strings.Contains(low, "checksum") || strings.HasSuffix(low, ".sha256") || strings.HasSuffix(low, ".exe") {
				return false
			}
			switch goarch {
			case "amd64":
				return strings.HasSuffix(low, "-linux-x86_64") || strings.HasSuffix(low, "-linux-amd64")
			case "arm64":
				return strings.HasSuffix(low, "-linux-aarch64") || strings.HasSuffix(low, "-linux-arm64")
			default:
				return false
			}
		},
		extractKind:    "raw",
		destBinaryName: "aria2-next",
	},
	ToolYtdlp: {
		label:          "yt-dlp",
		repo:           "yt-dlp/yt-dlp",
		lookCandidates: []string{"yt-dlp"},
		versionArgs:    []string{"--version"},
		matchAsset: func(name, goarch string) bool {
			switch goarch {
			case "amd64":
				return name == "yt-dlp_linux"
			case "arm64":
				return name == "yt-dlp_linux_aarch64"
			default:
				return false
			}
		},
		extractKind:    "raw",
		destBinaryName: "yt-dlp",
	},
	ToolRclone: {
		label:          "rclone",
		repo:           "rclone/rclone",
		lookCandidates: []string{"rclone"},
		versionArgs:    []string{"version"},
		matchAsset: func(name, goarch string) bool {
			low := strings.ToLower(name)
			if !strings.HasSuffix(low, ".zip") {
				return false
			}
			switch goarch {
			case "amd64":
				return strings.Contains(low, "linux-amd64")
			case "arm64":
				return strings.Contains(low, "linux-arm64")
			default:
				return false
			}
		},
		extractKind:      "zip",
		binaryCandidates: []string{"rclone"},
		destBinaryName:   "rclone",
	},
}

// ToolPlatformSupported 檢查目標平台是否支援一鍵安裝（Linux amd64 / arm64）。
func ToolPlatformSupported(goos, goarch string) (string, bool) {
	plat := goos + "/" + goarch
	if goos == "linux" && (goarch == "amd64" || goarch == "arm64") {
		return plat, true
	}
	return plat, false
}

// InspectToolEnvironment 檢查指定工具的設定路徑、託管版本與實際可用狀態。
func InspectToolEnvironment(tool, dataDir, configuredPath string, installState ToolInstallState) ToolStatusView {
	tool = strings.ToLower(strings.TrimSpace(tool))
	spec, ok := toolSpecs[tool]
	plat, supported := ToolPlatformSupported(runtime.GOOS, runtime.GOARCH)
	view := ToolStatusView{
		Name:           tool,
		Label:          spec.label,
		Platform:       plat,
		Supported:      supported && ok,
		ConfiguredPath: strings.TrimSpace(configuredPath),
		Install:        installState,
	}
	if !ok {
		return view
	}
	if managed, err := ReadManagedTool(dataDir, tool); err == nil && managed != nil {
		view.ManagedPath = managed.ExecPath
		view.ManagedVersion = managed.Version
	}
	eff, avail := ResolveEffectiveToolPath(tool, dataDir, configuredPath)
	view.EffectivePath = eff
	view.Available = avail
	return view
}

// ResolveEffectiveToolPath 依優先序決定工具執行檔：
// 1. 明確設定的路徑（configuredPath，若非單純預設命令名或該命令存在於 PATH）；
// 2. 程式託管路徑（<data_dir>/tools/<tool>/...）；
// 3. 系統 PATH 候選清單（如 7zzs / 7zz / 7z）。
func ResolveEffectiveToolPath(tool, dataDir, configuredPath string) (string, bool) {
	tool = strings.ToLower(strings.TrimSpace(tool))
	spec, ok := toolSpecs[tool]
	if !ok {
		return "", false
	}
	cfg := strings.TrimSpace(configuredPath)
	if cfg != "" {
		if found, err := exec.LookPath(cfg); err == nil {
			return found, true
		}
		if st, err := os.Stat(cfg); err == nil && !st.IsDir() {
			return cfg, true
		}
		// 若設定值只是內建預設命令名（例如 "7zz" / "rclone" / "yt-dlp"）且 PATH 沒有，繼續往下找託管版本
		isDefaultBare := !strings.ContainsAny(cfg, `/\`) && containsFold(spec.lookCandidates, cfg)
		if !isDefaultBare {
			return cfg, false
		}
	}
	if managed, err := ReadManagedTool(dataDir, tool); err == nil && managed != nil {
		return managed.ExecPath, true
	}
	for _, cand := range spec.lookCandidates {
		if found, err := exec.LookPath(cand); err == nil {
			return found, true
		}
	}
	return "", false
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

// ToolInstallerManager 管理全部受管工具的背景安裝任務（各工具獨立互斥）。
type ToolInstallerManager struct {
	mu      sync.Mutex
	states  map[string]ToolInstallState
	cancels map[string]context.CancelFunc
	running map[string]bool
}

// NewToolInstallerManager 建立工具模組安裝管理器。
func NewToolInstallerManager() *ToolInstallerManager {
	m := &ToolInstallerManager{
		states:  make(map[string]ToolInstallState, len(AllManagedTools)),
		cancels: make(map[string]context.CancelFunc, len(AllManagedTools)),
		running: make(map[string]bool, len(AllManagedTools)),
	}
	for _, name := range AllManagedTools {
		m.states[name] = ToolInstallState{Status: "idle"}
	}
	return m
}

// Status 回傳指定工具的當前安裝狀態快照。
func (m *ToolInstallerManager) Status(tool string) ToolInstallState {
	tool = strings.ToLower(strings.TrimSpace(tool))
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.states[tool]; ok {
		return st
	}
	return ToolInstallState{Status: "idle"}
}

// IsRunning 回報指定工具是否正在安裝中。
func (m *ToolInstallerManager) IsRunning(tool string) bool {
	tool = strings.ToLower(strings.TrimSpace(tool))
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running[tool]
}

// Cancel 取消指定工具進行中的安裝作業。
func (m *ToolInstallerManager) Cancel(tool string) bool {
	tool = strings.ToLower(strings.TrimSpace(tool))
	m.mu.Lock()
	cancel := m.cancels[tool]
	running := m.running[tool]
	m.mu.Unlock()
	if !running || cancel == nil {
		return false
	}
	cancel()
	return true
}

func (m *ToolInstallerManager) updateState(tool string, fn func(*ToolInstallState)) {
	m.mu.Lock()
	st := m.states[tool]
	fn(&st)
	m.states[tool] = st
	m.mu.Unlock()
}

// Start 啟動指定工具的背景一鍵安裝作業。
func (m *ToolInstallerManager) Start(tool string, req ToolInstallRequest) (ToolInstallState, error) {
	tool = strings.ToLower(strings.TrimSpace(tool))
	spec, ok := toolSpecs[tool]
	if !ok {
		return ToolInstallState{}, fmt.Errorf("external: 不支援的工具模組：%s", tool)
	}
	if strings.TrimSpace(req.DataDir) == "" {
		return ToolInstallState{}, errors.New("external: 缺少資料目錄，無法安裝工具模組")
	}
	if err := ValidateProxyURL(req.ProxyURL); err != nil {
		return ToolInstallState{}, err
	}
	goos := strings.TrimSpace(req.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(req.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	plat, supported := ToolPlatformSupported(goos, goarch)
	if !supported {
		return ToolInstallState{}, fmt.Errorf("external: 目前系統架構（%s）暫不支援一鍵安裝 %s，請手動安裝並填入路徑", plat, spec.label)
	}
	req.GOOS = goos
	req.GOARCH = goarch

	m.mu.Lock()
	if m.running[tool] {
		st := m.states[tool]
		m.mu.Unlock()
		return st, ErrToolInstallInProgress
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	m.running[tool] = true
	m.cancels[tool] = cancel
	st := ToolInstallState{
		Status:    "running",
		Phase:     "query",
		Message:   fmt.Sprintf("正在查詢 %s 最新版本…", spec.label),
		StartedAt: time.Now().UnixMilli(),
	}
	m.states[tool] = st
	m.mu.Unlock()

	go m.run(ctx, cancel, tool, spec, plat, req)
	return st, nil
}

func (m *ToolInstallerManager) run(ctx context.Context, cancel context.CancelFunc, tool string, spec toolSpec, plat string, req ToolInstallRequest) {
	defer func() {
		cancel()
		m.mu.Lock()
		m.running[tool] = false
		m.cancels[tool] = nil
		m.mu.Unlock()
	}()

	fail := func(err error) {
		status := "failed"
		msg := err.Error()
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			status = "cancelled"
			msg = "已取消安裝"
		}
		m.updateState(tool, func(s *ToolInstallState) {
			s.Status = status
			s.Phase = status
			s.Error = msg
			s.Message = msg
			s.FinishedAt = time.Now().UnixMilli()
		})
	}

	// 1. 查詢 GitHub 最新 Release 資產
	version, dlURL, assetName, err := m.resolveLatestReleaseAsset(ctx, spec, req)
	if err != nil {
		fail(err)
		return
	}
	m.updateState(tool, func(s *ToolInstallState) {
		s.Version = version
		s.Phase = "download"
		s.Message = fmt.Sprintf("正在下載 %s %s…", spec.label, version)
	})

	// 2. 下載至工具暫存目錄
	managedRoot := ToolManagedDir(req.DataDir, tool)
	if err := os.MkdirAll(managedRoot, 0o750); err != nil {
		fail(fmt.Errorf("external: 建立工具目錄失敗: %w", err))
		return
	}
	stageDir, err := os.MkdirTemp(managedRoot, ".stage-*")
	if err != nil {
		fail(fmt.Errorf("external: 建立暫存目錄失敗: %w", err))
		return
	}
	defer os.RemoveAll(stageDir)

	dlFile := filepath.Join(stageDir, sanitizeToolFileName(assetName))
	if err := m.downloadAsset(ctx, dlURL, dlFile, req, tool); err != nil {
		fail(err)
		return
	}

	// 3. 解壓或直接驗證落地執行檔
	m.updateState(tool, func(s *ToolInstallState) {
		s.Phase = "extract"
		s.Percent = 100
		s.Message = fmt.Sprintf("正在解壓並安裝 %s…", spec.label)
	})

	extractedBin, err := extractToolBinary(ctx, spec, dlFile, stageDir)
	if err != nil {
		fail(err)
		return
	}

	finalBin := filepath.Join(managedRoot, spec.destBinaryName)
	tmpFinal := filepath.Join(managedRoot, "."+spec.destBinaryName+".new")
	if err := copyFileToExec(extractedBin, tmpFinal); err != nil {
		fail(fmt.Errorf("external: 寫入執行檔失敗: %w", err))
		return
	}
	if err := os.Rename(tmpFinal, finalBin); err != nil {
		_ = os.Remove(tmpFinal)
		fail(fmt.Errorf("external: 替換執行檔失敗: %w", err))
		return
	}

	// 4. 驗證執行檔可啟動並取得版本字串
	binVersion := version
	if !req.SkipExecCheck {
		m.updateState(tool, func(s *ToolInstallState) {
			s.Phase = "verify"
			s.Message = fmt.Sprintf("正在驗證 %s 執行檔…", spec.label)
		})
		vctx, vcancel := context.WithTimeout(ctx, 15*time.Second)
		out, verr := exec.CommandContext(vctx, finalBin, spec.versionArgs...).CombinedOutput()
		vcancel()
		if verr != nil {
			_ = os.Remove(finalBin)
			fail(fmt.Errorf("external: %s 執行檔驗證失敗：%v（%s）", spec.label, verr, strings.TrimSpace(string(out))))
			return
		}
		if line := firstNonEmptyLine(string(out)); line != "" {
			binVersion = line
		}
	}

	info := ManagedToolInfo{
		Name:        tool,
		Version:     version,
		Platform:    plat,
		ExecPath:    finalBin,
		InstalledAt: time.Now().UnixMilli(),
	}
	metaRaw, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(filepath.Join(managedRoot, "managed.json"), metaRaw, 0o600); err != nil {
		fail(fmt.Errorf("external: 寫入安裝元資料失敗: %w", err))
		return
	}

	// 5. 回寫系統設定（即時生效）
	if req.OnConfigured != nil {
		m.updateState(tool, func(s *ToolInstallState) {
			s.Phase = "configure"
			s.Message = "正在寫入設定…"
		})
		if err := req.OnConfigured(ctx, finalBin, info); err != nil {
			fail(fmt.Errorf("external: 安裝完成但套用設定失敗: %w", err))
			return
		}
	}

	m.updateState(tool, func(s *ToolInstallState) {
		s.Status = "completed"
		s.Phase = "completed"
		s.InstalledPath = finalBin
		s.BinaryVersion = binVersion
		s.Percent = 100
		s.Message = fmt.Sprintf("%s %s 安裝完成", spec.label, version)
		s.FinishedAt = time.Now().UnixMilli()
	})
}

func (m *ToolInstallerManager) resolveLatestReleaseAsset(ctx context.Context, spec toolSpec, req ToolInstallRequest) (version, downloadURL, assetName string, err error) {
	apiURL := strings.TrimSpace(req.ReleaseAPIURL)
	if apiURL == "" {
		apiURL = fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", spec.repo)
	}
	if !req.AllowPrivate {
		if err := validateToolURLHost(apiURL); err != nil {
			return "", "", "", err
		}
	}
	client, err := NewSafeHTTPClientWithProxy(30*time.Second, req.AllowPrivate, req.ProxyURL, false, true)
	if err != nil {
		return "", "", "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", "", "", err
	}
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("User-Agent", "omniarchive-tool-installer")
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", "", "", fmt.Errorf("external: 查詢 %s Release 失敗: %w", spec.label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", "", "", fmt.Errorf("external: 查詢 %s Release 回傳 HTTP %d: %s", spec.label, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return "", "", "", fmt.Errorf("external: 解析 %s Release JSON 失敗: %w", spec.label, err)
	}
	for _, a := range rel.Assets {
		if spec.matchAsset(a.Name, req.GOARCH) && strings.TrimSpace(a.BrowserDownloadURL) != "" {
			if !req.AllowPrivate {
				if err := validateToolURLHost(a.BrowserDownloadURL); err != nil {
					return "", "", "", err
				}
			}
			ver := strings.TrimSpace(rel.TagName)
			if ver == "" {
				ver = "latest"
			}
			return ver, a.BrowserDownloadURL, a.Name, nil
		}
	}
	return "", "", "", fmt.Errorf("external: 在 %s (%s) 找不到符合 linux/%s 的發行資產", spec.repo, rel.TagName, req.GOARCH)
}

func (m *ToolInstallerManager) downloadAsset(ctx context.Context, rawURL, dstPath string, req ToolInstallRequest, tool string) error {
	if !req.AllowPrivate {
		if err := validateToolURLHost(rawURL); err != nil {
			return err
		}
	}
	client, err := NewSafeHTTPClientWithProxy(0, req.AllowPrivate, req.ProxyURL, false, true)
	if err != nil {
		return err
	}
	client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("重導向次數過多")
		}
		if !req.AllowPrivate {
			return validateToolURLHost(r.URL.String())
		}
		return nil
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("User-Agent", "omniarchive-tool-installer")
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("external: 下載工具安裝包失敗: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("external: 下載工具安裝包回傳 HTTP %d", resp.StatusCode)
	}
	total := resp.ContentLength
	if total > toolMaxDownloadBytes {
		return fmt.Errorf("external: 安裝包大小 %d 超過上限", total)
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 128*1024)
	var done int64
	lastReport := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			done += int64(n)
			if done > toolMaxDownloadBytes {
				return errors.New("external: 安裝包下載超出安全上限")
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			if time.Since(lastReport) >= 250*time.Millisecond {
				lastReport = time.Now()
				pct := 0
				if total > 0 {
					pct = int(done * 100 / total)
					if pct > 99 {
						pct = 99
					}
				}
				m.updateState(tool, func(s *ToolInstallState) {
					s.DownloadedBytes = done
					s.TotalBytes = total
					s.Percent = pct
				})
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	m.updateState(tool, func(s *ToolInstallState) {
		s.DownloadedBytes = done
		if total > 0 {
			s.TotalBytes = total
		} else {
			s.TotalBytes = done
		}
		s.Percent = 100
	})
	return f.Sync()
}

func validateToolURLHost(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" {
		return fmt.Errorf("external: 拒絕非 HTTPS 下載來源 %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	if !allowedToolDownloadHosts[host] {
		return fmt.Errorf("external: 拒絕非官方白名單主機 %q", host)
	}
	return nil
}

func extractToolBinary(ctx context.Context, spec toolSpec, archivePath, stageDir string) (string, error) {
	switch spec.extractKind {
	case "raw":
		return archivePath, nil
	case "zip":
		outDir := filepath.Join(stageDir, "unpacked")
		if err := os.MkdirAll(outDir, 0o750); err != nil {
			return "", err
		}
		if err := unzipToolArchive(archivePath, outDir); err != nil {
			return "", err
		}
		return findExtractedBinary(outDir, spec.binaryCandidates)
	case "tarxz":
		outDir := filepath.Join(stageDir, "unpacked")
		if err := os.MkdirAll(outDir, 0o750); err != nil {
			return "", err
		}
		cmd := exec.CommandContext(ctx, "tar", "-xJf", archivePath, "-C", outDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("external: 解壓 tar.xz 失敗（請確認系統具備 tar 與 xz）：%v（%s）", err, strings.TrimSpace(string(out)))
		}
		return findExtractedBinary(outDir, spec.binaryCandidates)
	default:
		return "", fmt.Errorf("external: 不支援的封裝格式：%s", spec.extractKind)
	}
}

func unzipToolArchive(zipPath, dstDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("external: 開啟 ZIP 安裝包失敗: %w", err)
	}
	defer zr.Close()

	cleanRoot := filepath.Clean(dstDir)
	var total int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		rel := filepath.Clean(filepath.FromSlash(f.Name))
		if rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("external: 安裝包內含不安全路徑 %q", f.Name)
		}
		target := filepath.Join(cleanRoot, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = rc.Close()
			return err
		}
		n, cerr := io.Copy(out, io.LimitReader(rc, toolMaxExtractedBytes-total+1))
		_ = out.Close()
		_ = rc.Close()
		if cerr != nil {
			return cerr
		}
		total += n
		if total > toolMaxExtractedBytes {
			return errors.New("external: 安裝包解壓超出安全體積上限")
		}
	}
	return nil
}

func findExtractedBinary(dir string, candidates []string) (string, error) {
	found := make(map[string]string)
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		low := strings.ToLower(d.Name())
		if _, exists := found[low]; !exists {
			found[low] = p
		}
		return nil
	})
	for _, cand := range candidates {
		if p, ok := found[strings.ToLower(cand)]; ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("external: 安裝包中找不到預期的執行檔（%s）", strings.Join(candidates, " / "))
}

func copyFileToExec(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func sanitizeToolFileName(name string) string {
	base := path.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return "download.bin"
	}
	return strings.ReplaceAll(base, string(os.PathSeparator), "_")
}

func firstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			if len(t) > 120 {
				return t[:120]
			}
			return t
		}
	}
	return ""
}
