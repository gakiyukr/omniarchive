// Package external 封裝 Telegram 以外的下載來源：yt-dlp 音視頻、安全 HTTP 直鏈與 Aria2 JSON-RPC。
package external

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// allowedYtdlpFlags 採嚴格白名單校驗使用者提供的額外 yt-dlp 參數，
// 徹底阻斷合併短旗標（如 -o/tmp/x）、長旗標前綴縮寫（--exe）、--ffmpeg-location、--alias 與位置參數 URL 繞過。
var allowedYtdlpFlags = map[string]bool{
	"--no-playlist":         true,
	"--yes-playlist":        true,
	"--write-subs":          true,
	"--write-auto-subs":     true,
	"--embed-subs":          true,
	"--embed-thumbnail":     true,
	"--embed-metadata":      true,
	"--sub-langs":           true,
	"--sub-format":          true,
	"--merge-output-format": true,
	"--remux-video":         true,
	"--recode-video":        true,
	"--format-sort":         true,
	"--limit-rate":          true,
	"--concurrent-fragments": true,
	"--retries":             true,
	"--fragment-retries":    true,
	"--audio-quality":       true,
	"--geo-bypass":          true,
	"--ignore-errors":       true,
	"--sponsorblock-remove": true,
	"--sponsorblock-mark":   true,
}

// ValidateYtdlpArgs 以嚴格白名單校驗使用者提供的額外 yt-dlp 旗標，
// 拒絕所有非白名單旗標、短旗標合併、長旗標縮寫及任意位置參數（防 RCE 與 SSRF）。
func ValidateYtdlpArgs(args []string) error {
	for _, raw := range args {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		if strings.ContainsAny(a, "\r\n\x00") {
			return errors.New("external: yt-dlp 參數不可包含控制字元")
		}
		if !strings.HasPrefix(a, "--") || a == "--" {
			return fmt.Errorf("external: 僅允許明確的長旗標白名單參數，拒絕 %q", a)
		}
		flagName, _, _ := strings.Cut(a, "=")
		if !allowedYtdlpFlags[flagName] {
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

	var lastErr error

	for _, proxy := range attempts {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 每次執行使用獨立暫存子目錄，避免與既有檔案或其他併發任務互相干擾
		workDir, err := os.MkdirTemp(req.OutputDir, ".ytdlp-*")
		if err != nil {
			return nil, fmt.Errorf("external: 建立 yt-dlp 暫存目錄失敗: %w", err)
		}
		args := []string{
			"--no-playlist",
			"--newline",
			"--no-exec",
			"--restrict-filenames",
			"-o", filepath.Join(workDir, "%(title).180B [%(id)s].%(ext)s"),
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
			_ = os.RemoveAll(workDir)
			return nil, err
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			_ = os.RemoveAll(workDir)
			return nil, fmt.Errorf("external: 無法啟動 yt-dlp（%s）: %w", bin, err)
		}
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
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
		// 即使單行超過緩衝上限也排空剩餘 stdout，避免子進程卡死在寫管
		_, _ = io.Copy(io.Discard, stdout)
		if err := cmd.Wait(); err != nil {
			_ = os.RemoveAll(workDir)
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

		// 將獨立暫存目錄內的產出檔案安全搬移至 OutputDir（排除 .part / .ytdl）
		var produced []string
		entries, _ := os.ReadDir(workDir)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".ytdl") {
				continue
			}
			src := filepath.Join(workDir, name)
			dst := uniqueTargetPath(req.OutputDir, name)
			if err := os.Rename(src, dst); err != nil {
				_ = os.RemoveAll(workDir)
				return nil, fmt.Errorf("external: 搬移 yt-dlp 產物失敗: %w", err)
			}
			produced = append(produced, dst)
		}
		_ = os.RemoveAll(workDir)
		if len(produced) == 0 {
			lastErr = errors.New("external: yt-dlp 執行成功但未找到輸出檔案")
			continue
		}
		return produced, nil
	}
	return nil, lastErr
}

func uniqueTargetPath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= 10000; i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, i, ext))
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, time.Now().UnixNano(), ext))
}
