// Package external 封裝 Telegram 以外的下載來源：yt-dlp 音視頻、安全 HTTP 直鏈與 Aria2 JSON-RPC。
package external

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// blockedYtdlpFlags 禁止任何可執行外部程式、讀寫任意檔案或繞過代理／配置隔離的危險旗標。
var blockedYtdlpFlags = map[string]bool{
	"--exec":                  true,
	"--exec-before-download":  true,
	"--config-location":       true,
	"--config-locations":      true,
	"--load-info-json":        true,
	"--batch-file":            true,
	"-a":                      true,
	"--downloader":            true,
	"--external-downloader":   true,
	"--paths":                 true,
	"-P":                      true,
	"--cache-dir":             true,
	"--postprocessor-args":    true,
	"--ppa":                   true,
	"--netrc":                 true,
	"-n":                      true,
	"--netrc-cmd":             true,
	"--netrc-location":        true,
	"--plugin-dirs":           true,
	"--update":                true,
	"-U":                      true,
	"--update-to":             true,
	"--proxy":                 true,
	"--cookies":               true,
	"--cookies-from-browser":  true,
	"--output":                true,
	"-o":                      true,
	"--print-to-file":         true,
	"--download-archive":      true,
}

// ValidateYtdlpArgs 校驗使用者提供的額外 yt-dlp 旗標，拒絕所有危險選項。
func ValidateYtdlpArgs(args []string) error {
	for _, raw := range args {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		if strings.ContainsAny(a, "\r\n\x00") {
			return errors.New("external: yt-dlp 參數不可包含控制字元")
		}
		flagName, _, _ := strings.Cut(a, "=")
		if blockedYtdlpFlags[flagName] {
			return fmt.Errorf("external: 出於安全考量禁止使用 yt-dlp 參數 %q", flagName)
		}
	}
	return nil
}

// RedactProxyURL 隱藏代理 URL 中的帳號密碼，防止寫入日誌或任務錯誤。
func RedactProxyURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.UserPassword("***", "***")
	return u.String()
}

// YtdlpRequest 描述單次 yt-dlp 下載參數。
type YtdlpRequest struct {
	BinaryPath   string   // 預設 "yt-dlp"
	URL          string
	OutputDir    string
	Format       string   // 選填，例如 "best" / "bestvideo+bestaudio"
	ExtractAudio bool
	AudioFormat  string   // 例如 "mp3" / "m4a"
	ExtraArgs    []string
	Proxies      []string // 代理清單：失敗時依序輪換嘗試
	AllowPrivate bool     // 測試用：允許私有位址
	OnProgress   func(percent float64)
}

var ytdlpPercentRe = regexp.MustCompile(`\[download\]\s+(\d+(?:\.\d+)?)%`)

// RunYtdlp 執行 yt-dlp 下載並回傳產出於 OutputDir 的檔案清單；支援多代理輪換重試。
func RunYtdlp(ctx context.Context, req YtdlpRequest) ([]string, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, errors.New("external: yt-dlp URL 不可為空")
	}
	if !req.AllowPrivate {
		if err := CheckSafePublicURL(req.URL); err != nil {
			return nil, err
		}
	}
	if err := ValidateYtdlpArgs(req.ExtraArgs); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(req.OutputDir, 0o750); err != nil {
		return nil, fmt.Errorf("external: 建立 yt-dlp 輸出目錄失敗: %w", err)
	}
	bin := strings.TrimSpace(req.BinaryPath)
	if bin == "" {
		bin = "yt-dlp"
	}

	// 整理代理嘗試清單（空清單 = 直連一次）
	attempts := []string{""}
	seen := map[string]bool{}
	var cleanedProxies []string
	for _, p := range req.Proxies {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			cleanedProxies = append(cleanedProxies, p)
		}
	}
	if len(cleanedProxies) > 0 {
		attempts = cleanedProxies
	}

	// 記錄下載前目錄已有檔案，結束時取差集即本輪產物
	before := snapshotDirFiles(req.OutputDir)
	var lastErr error

	for _, proxy := range attempts {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		args := []string{
			"--no-playlist",
			"--newline",
			"--no-exec",
			"--restrict-filenames",
			"-o", filepath.Join(req.OutputDir, "%(title).180B [%(id)s].%(ext)s"),
		}
		if f := strings.TrimSpace(req.Format); f != "" {
			args = append(args, "-f", f)
		}
		if req.ExtractAudio {
			args = append(args, "--extract-audio")
			if af := strings.TrimSpace(req.AudioFormat); af != "" {
				args = append(args, "--audio-format", af)
			}
		}
		if proxy != "" {
			args = append(args, "--proxy", proxy)
		}
		args = append(args, req.ExtraArgs...)
		args = append(args, "--", req.URL)

		cmd := exec.CommandContext(ctx, bin, args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("external: 無法啟動 yt-dlp（%s）: %w", bin, err)
		}
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			if req.OnProgress != nil {
				if m := ytdlpPercentRe.FindStringSubmatch(line); len(m) == 2 {
					if pct, err := strconv.ParseFloat(m[1], 64); err == nil {
						req.OnProgress(pct)
					}
				}
			}
		}
		if err := cmd.Wait(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			msg := strings.TrimSpace(stderr.String())
			if proxy != "" {
				msg = strings.ReplaceAll(msg, proxy, RedactProxyURL(proxy))
			}
			if len(msg) > 400 {
				msg = msg[:400]
			}
			lastErr = fmt.Errorf("external: yt-dlp 失敗: %s", msg)
			continue
		}

		// 收集新產出的檔案（排除 .part / .ytdl 暫存）
		var produced []string
		entries, _ := os.ReadDir(req.OutputDir)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".ytdl") {
				continue
			}
			full := filepath.Join(req.OutputDir, name)
			if !before[full] {
				produced = append(produced, full)
			}
		}
		if len(produced) == 0 {
			lastErr = errors.New("external: yt-dlp 執行成功但未找到輸出檔案")
			continue
		}
		return produced, nil
	}
	return nil, lastErr
}

func snapshotDirFiles(dir string) map[string]bool {
	out := make(map[string]bool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			out[filepath.Join(dir, e.Name())] = true
		}
	}
	return out
}
