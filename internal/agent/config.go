// Package agent 實作分散式子節點（Worker Agent）的執行期：
// 向中控註冊、週期心跳續租、領取最小權限工單、複用原生 tasks.Worker 完成下載／解壓／上傳與遠端維運。
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gakiyukr/omniarchive/internal/external"
	"github.com/gakiyukr/omniarchive/internal/tasks"
)

// Config 為子節點持久化設定（預設存於 /opt/tg-agent/agent.yaml，權限 0600）。
type Config struct {
	MasterURL         string `yaml:"master_url"`
	NodeID            string `yaml:"node_id"`
	NodeSecret        string `yaml:"node_secret"`
	Name              string `yaml:"name,omitempty"`
	DataDir           string `yaml:"data_dir"`
	FilesDir          string `yaml:"files_dir"`
	RclonePath        string `yaml:"rclone_path,omitempty"`
	SevenZipPath      string `yaml:"sevenzip_path,omitempty"`
	YtdlpPath         string `yaml:"ytdlp_path,omitempty"`
	ChromePath        string `yaml:"chrome_path,omitempty"`
	MaxConcurrent     int    `yaml:"max_concurrent"`
	HeartbeatSeconds  int    `yaml:"heartbeat_seconds,omitempty"`
	PollSeconds       int    `yaml:"poll_seconds,omitempty"`
	AllowInsecureHTTP bool   `yaml:"allow_insecure_http,omitempty"`
}

// Validate 校驗子節點配置並補齊預設值。
func (c *Config) Validate() error {
	c.MasterURL = strings.TrimRight(strings.TrimSpace(c.MasterURL), "/")
	if c.MasterURL == "" {
		return errors.New("agent: 缺少 master_url")
	}
	u, err := url.Parse(c.MasterURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("agent: 無效的 master_url: %q", c.MasterURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !c.AllowInsecureHTTP {
			return errors.New("agent: 預設強制使用 https:// 連線中控；若為內網通道（WireGuard/Tailscale），請明確加上 --allow-insecure-http")
		}
	default:
		return fmt.Errorf("agent: 不支援的中控協定 %q（僅允許 https/http）", u.Scheme)
	}
	if strings.TrimSpace(c.DataDir) == "" {
		c.DataDir = "./agent-data"
	}
	if strings.TrimSpace(c.FilesDir) == "" {
		c.FilesDir = filepath.Join(c.DataDir, "files")
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 2
	}
	if c.HeartbeatSeconds <= 0 {
		c.HeartbeatSeconds = 5
	}
	if c.PollSeconds <= 0 {
		c.PollSeconds = 3
	}
	return nil
}

// LoadConfig 讀取子節點 YAML 設定檔。
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agent: 讀取設定檔失敗: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("agent: 解析設定檔失敗: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.NodeID) == "" || strings.TrimSpace(cfg.NodeSecret) == "" {
		return nil, errors.New("agent: 設定檔缺少 node_id 或 node_secret，請先執行 omniarchive agent enroll")
	}
	return &cfg, nil
}

// SaveConfig 以 0600 權限原子寫入子節點設定檔（含長期 node_secret）。
func SaveConfig(path string, cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("agent: 建立設定目錄失敗: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("agent: 寫入暫存設定檔失敗: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("agent: 替換設定檔失敗: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// DetectTools 探測子節點本機可用工具路徑與能力標籤清單。
func DetectTools(ctx context.Context, cfg *Config) (caps []string, rcloneBin, sevenZipBin, ytdlpBin, chromeBin string) {
	caps = []string{"http"}

	rcloneBin = resolveBinary(cfg.RclonePath, "rclone")
	if rcloneBin != "" {
		caps = append(caps, "rclone")
	}

	sevenZipBin = resolveBinary(cfg.SevenZipPath, "7z", "7zz", "7za")
	if sevenZipBin != "" {
		caps = append(caps, "7z")
	}

	ytdlpBin = resolveBinary(cfg.YtdlpPath, "yt-dlp", "youtube-dl")
	if ytdlpBin != "" {
		caps = append(caps, "ytdlp")
	}

	// 探測 Chrome：優先順序為設定路徑 → 本機託管安裝 (<dataDir>/chrome) → 系統 PATH
	chromeStatus := external.InspectChromeEnvironment(ctx, cfg.DataDir, cfg.ChromePath, external.ChromeInstallState{})
	if chromeStatus.EffectivePath != "" {
		chromeBin = chromeStatus.EffectivePath
		caps = append(caps, "chrome")
	}

	return caps, rcloneBin, sevenZipBin, ytdlpBin, chromeBin
}

// DiskFreeBytes 回傳指定目錄所在檔案系統的可用位元組數（若目錄尚未建立則先確保存在）。
func DiskFreeBytes(dir string) int64 {
	_ = os.MkdirAll(dir, 0o755)
	free, err := tasks.FreeSpace(dir)
	if err != nil || free < 0 {
		return 0
	}
	return free
}

func resolveBinary(configured string, fallbacks ...string) string {
	if p := strings.TrimSpace(configured); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
		if lp, err := exec.LookPath(p); err == nil {
			return lp
		}
	}
	for _, name := range fallbacks {
		if lp, err := exec.LookPath(name); err == nil {
			return lp
		}
	}
	return ""
}
