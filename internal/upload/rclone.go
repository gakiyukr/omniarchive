// Package upload 封裝 rclone CLI 的所有調用（架構 §4：唯一允許 exec rclone 的包）。
//
// 配置雙模式（架構 §7.5）：
//   - user_config（預設）：argv 不含 --config，rclone 自然讀取用戶既有配置；
//     命令白名單僅含只讀與傳輸命令，永不修改用戶配置；
//   - isolated：--config ""（記憶體配置）+ RCLONE_CONFIG_* 環境變數注入憑證。
//
// 安全約束：一律 exec.CommandContext 直走 argv（無 shell 拼接）；
// 環境變數最小化（PATH/HOME + 刻意注入的 RCLONE_*）；argv 中不含明文機密。
package upload

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ConfigMode 為 rclone 配置模式（架構 §7.5）。
const (
	ModeUserConfig = "user_config" // 預設：只讀用戶既有配置
	ModeIsolated   = "isolated"    // 可選：--config "" 記憶體模式 + 環境變數注入
)

// Config 為 rclone 調用配置。
type Config struct {
	// Path 為 rclone 二進位路徑。
	Path string
	// Mode 為配置模式（user_config 預設）。
	Mode string
	// RcloneConfigPath 為配置檔明確路徑（非空時 argv 傳 --config <path>；
	// 服務帳號無法讀用戶預設位置時使用）。與 ModeIsolated 互斥（isolated 優先）。
	RcloneConfigPath string
	// Transfers / BWLimit / Retries 對應 rclone 傳輸旗標。
	Transfers int
	BWLimit   string
	Retries   int
	// 以下為全自動適配（依任務檔案數量與大小）產出的通用傳輸旗標；零值時不輸出以維持向下相容。
	Checkers           int
	BufferSize         string
	MultiThreadStreams int
	DisableMultiThread bool
	MultiThreadCutoff  string
	LowLevelRetries    int
	NoTraverse         bool
	// ExtraEnv 為 isolated 模式注入的 RCLONE_CONFIG_* 環境變數（敏感值）。
	ExtraEnv []string
	// ConflictPolicy 控制遠端同名檔案的處理策略（overwrite|skip|rename；預設 overwrite）。
	ConflictPolicy string
}

// Client 為 rclone 調用客戶端（每次操作一個短生命週期子進程）。
type Client struct {
	cfg Config
}

// NewClient 建立客戶端；rclone 路徑不可用時立即報錯（部署依賴檢查前置）。
func NewClient(cfg Config) (*Client, error) {
	if cfg.Path == "" {
		return nil, errors.New("upload: rclone 路徑不可為空")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeUserConfig
	}
	if cfg.Mode != ModeUserConfig && cfg.Mode != ModeIsolated {
		return nil, fmt.Errorf("upload: 無效配置模式 %q（支援 user_config / isolated）", cfg.Mode)
	}
	if cfg.Transfers <= 0 {
		cfg.Transfers = 4
	}
	if cfg.Retries <= 0 {
		cfg.Retries = 3
	}
	return &Client{cfg: cfg}, nil
}

// ProgressFn 為上傳進度回調（bytesDone / bytesTotal / speedBps）。
type ProgressFn func(done, total int64, speedBps float64)

// baseArgs 依配置模式組裝前置旗標。
// user_config：預設不傳 --config（rclone 讀用戶預設位置）；但
// RcloneConfigPath 非空時傳 --config <path>（配置檔在非常規位置）。
// isolated：--config ""（記憶體模式）。
func (c *Client) baseArgs() []string {
	args := []string{}
	switch {
	case c.cfg.Mode == ModeIsolated:
		args = append(args, "--config", "")
	case c.cfg.RcloneConfigPath != "":
		args = append(args, "--config", c.cfg.RcloneConfigPath)
	}
	return args
}

// transportArgs 組裝傳輸旗標與 NDJSON stats 設定。
func (c *Client) transportArgs() []string {
	args := []string{
		"--transfers", fmt.Sprint(c.cfg.Transfers),
		"--retries", fmt.Sprint(c.cfg.Retries),
		// 結構化進度：NDJSON stats 事件（實測 v1.75/v1.76 欄位見 parseStatsLine）
		"--stats", "1s",
		"--stats-log-level", "NOTICE",
		"--use-json-log",
		"--error-on-no-transfer",
	}
	if c.cfg.BWLimit != "" {
		args = append(args, "--bwlimit", c.cfg.BWLimit)
	}
	if c.cfg.Checkers > 0 {
		args = append(args, "--checkers", fmt.Sprint(c.cfg.Checkers))
	}
	if strings.TrimSpace(c.cfg.BufferSize) != "" {
		args = append(args, "--buffer-size", strings.TrimSpace(c.cfg.BufferSize))
	}
	if c.cfg.DisableMultiThread {
		args = append(args, "--multi-thread-streams", "0")
	} else if c.cfg.MultiThreadStreams > 0 {
		args = append(args, "--multi-thread-streams", fmt.Sprint(c.cfg.MultiThreadStreams))
	}
	if strings.TrimSpace(c.cfg.MultiThreadCutoff) != "" && !c.cfg.DisableMultiThread {
		args = append(args, "--multi-thread-cutoff", strings.TrimSpace(c.cfg.MultiThreadCutoff))
	}
	if c.cfg.LowLevelRetries > 0 {
		args = append(args, "--low-level-retries", fmt.Sprint(c.cfg.LowLevelRetries))
	}
	if c.cfg.NoTraverse {
		args = append(args, "--no-traverse")
	}
	if strings.EqualFold(strings.TrimSpace(c.cfg.ConflictPolicy), "skip") {
		args = append(args, "--ignore-existing")
	}
	return args
}

// env 組裝最小化環境變數（PATH + HOME + 刻意注入的 RCLONE_*）。
//
// Windows 上 rclone 以 os.UserConfigDir 定位 rclone.conf（%APPDATA%），
// 若把環境清空到只剩 PATH/HOME，user_config 模式會讀不到使用者既有設定。
// 因此補上 Windows 解析路徑所需的變數（非 Windows 平台為空值，無副作用）。
func (c *Client) env() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
	}
	if runtime.GOOS == "windows" {
		for _, name := range []string{
			"APPDATA", "LOCALAPPDATA", "USERPROFILE", "SystemRoot", "ComSpec", "TEMP", "TMP",
		} {
			env = append(env, name+"="+os.Getenv(name))
		}
	}
	if c.cfg.Mode == ModeIsolated {
		// isolated：ExtraEnv 優先；未由 ExtraEnv 指定的 RCLONE_CONFIG_* 沿用
		// 進程環境（環境檔／systemd EnvironmentFile 注入），讓隔離模式可用。
		overrideKeys := make(map[string]bool, len(c.cfg.ExtraEnv))
		for _, kv := range c.cfg.ExtraEnv {
			if k, _, ok := strings.Cut(kv, "="); ok {
				overrideKeys[k] = true
			}
		}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "RCLONE_CONFIG_") {
				continue
			}
			if k, _, ok := strings.Cut(kv, "="); ok && !overrideKeys[k] {
				env = append(env, kv)
			}
		}
		env = append(env, c.cfg.ExtraEnv...)
	}
	return env
}

// ListRemotes 列出當前模式下可用的 Remote（任務建立時校驗目標存在性）。
// `rclone listremotes` 輸出每行一個 remote 名（含結尾冒號）。
func (c *Client) ListRemotes(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, c.cfg.Path, append(c.baseArgs(), "listremotes")...)
	cmd.Env = c.env()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("upload: listremotes 失敗: %w", err)
	}
	var remotes []string
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		remotes = append(remotes, strings.TrimSuffix(name, ":"))
	}
	return remotes, nil
}

// HasRemote 檢查指定 remote 是否存在。
func (c *Client) HasRemote(ctx context.Context, name string) (bool, error) {
	remotes, err := c.ListRemotes(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range remotes {
		if r == name {
			return true, nil
		}
	}
	return false, nil
}

// ConfigFilePath 回傳當前模式下實際使用的 rclone.conf 路徑。
// isolated 模式回傳空字串（不使用實體配置檔）；user_config 模式若已顯式指定
// RcloneConfigPath 則直接回傳，否則呼叫 `rclone config file` 解析預設路徑。
func (c *Client) ConfigFilePath(ctx context.Context) (string, error) {
	if c.cfg.Mode == ModeIsolated {
		return "", nil
	}
	if strings.TrimSpace(c.cfg.RcloneConfigPath) != "" {
		return c.cfg.RcloneConfigPath, nil
	}
	cmd := exec.CommandContext(ctx, c.cfg.Path, "config", "file")
	cmd.Env = c.env()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("upload: 取得 rclone 配置檔路徑失敗: %w", err)
	}
	// `rclone config file` 最後一個非空行即實際檔案路徑
	var resolved string
	for _, line := range strings.Split(string(out), "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			resolved = t
		}
	}
	if resolved == "" {
		return "", errors.New("upload: rclone config file 未回傳有效路徑")
	}
	return resolved, nil
}

// Obscure 呼叫 `rclone obscure -`（透過 stdin 傳遞明文，避免密碼出現在進程 argv）
// 將明文密碼轉換為 rclone.conf 要求的混淆字串。
func (c *Client) Obscure(ctx context.Context, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if strings.ContainsAny(plain, "\r\n\x00") {
		return "", errors.New("upload: 密碼不可包含換行或控制字元")
	}
	cmd := exec.CommandContext(ctx, c.cfg.Path, "obscure", "-")
	cmd.Env = c.env()
	cmd.Stdin = strings.NewReader(plain)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("upload: rclone obscure 失敗: %w", err)
	}
	obscured := strings.TrimSpace(string(out))
	if obscured == "" {
		return "", errors.New("upload: rclone obscure 回傳空結果")
	}
	return obscured, nil
}

// RemoteTestResult 為單個 Remote 連通性測試結果。
type RemoteTestResult struct {
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
	Entries   int    `json:"entries"`
	Error     string `json:"error,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

// TestRemote 以 `rclone lsf --max-depth 1` 驗證指定 Remote 的連通性與憑證有效性。
// 採用較短逾時與單次重試，避免配置錯誤時長時間阻塞 HTTP 請求。
func (c *Client) TestRemote(ctx context.Context, remoteName string) (*RemoteTestResult, error) {
	if err := ValidateRemoteName(remoteName); err != nil {
		return nil, err
	}
	start := time.Now()
	args := append([]string{}, c.baseArgs()...)
	args = append(args,
		"lsf",
		"--max-depth", "1",
		"--contimeout", "10s",
		"--timeout", "15s",
		"--retries", "1",
		"--low-level-retries", "1",
		"--",
		remoteName+":",
	)
	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &RemoteTestResult{
				OK:        false,
				LatencyMS: elapsed,
				Error:     "連線測試逾時或已取消",
			}, nil
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		// 僅保留精簡的前 3 行錯誤訊息，避免洗版
		lines := strings.Split(detail, "\n")
		if len(lines) > 3 {
			detail = strings.Join(lines[:3], " | ")
		}
		return &RemoteTestResult{
			OK:        false,
			LatencyMS: elapsed,
			Error:     detail,
		}, nil
	}
	count := 0
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return &RemoteTestResult{
		OK:        true,
		LatencyMS: elapsed,
		Entries:   count,
	}, nil
}

// Mkdir 以單一 rclone 進程預先建立遠端目標目錄（冪等；已存在則無動作）。
// 對 PikPak / Google Drive 等允許同層同名資料夾的 ID 型網盤，必須在併發啟動多個
// `rclone copyto` 子進程前先串行建好目標目錄，避免多個進程同時 mkdir 建出重複同名資料夾。
func (c *Client) Mkdir(ctx context.Context, remoteDir string) error {
	target := strings.TrimSpace(remoteDir)
	if target == "" {
		return nil
	}
	remote, relPath, err := SplitRemotePath(target)
	if err != nil {
		return err
	}
	cleanPath := strings.Trim(relPath, "/")
	if cleanPath == "" {
		return nil // 根目錄無需建立
	}
	args := append([]string{}, c.baseArgs()...)
	args = append(args,
		"mkdir",
		"--contimeout", "15s",
		"--timeout", "30s",
		"--retries", "2",
		"--",
		remote+":"+cleanPath,
	)
	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("upload: rclone mkdir %s 失敗: %s", remote+":"+cleanPath, detail)
		}
		return fmt.Errorf("upload: rclone mkdir %s 失敗: %w", remote+":"+cleanPath, err)
	}
	return nil
}

// RemoteEntry 為遠端目錄瀏覽器（`rclone lsjson`）的單一條目。
type RemoteEntry struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type,omitempty"`
	ModTime  string `json:"mod_time,omitempty"`
	IsDir    bool   `json:"is_dir"`
}

// ListDir 以 `rclone lsjson` 列出指定 Remote 與路徑下的目錄／檔案（供前端遠端目錄選擇器使用）。
func (c *Client) ListDir(ctx context.Context, remoteName, dirPath string, dirsOnly bool) ([]RemoteEntry, error) {
	if err := ValidateRemoteName(remoteName); err != nil {
		return nil, err
	}
	cleanPath := strings.Trim(filepath.ToSlash(strings.TrimSpace(dirPath)), "/")
	if strings.Contains(cleanPath, "..") {
		return nil, errors.New("upload: 遠端路徑不可包含 '..'")
	}
	target := remoteName + ":" + cleanPath
	args := append([]string{}, c.baseArgs()...)
	args = append(args, "lsjson", "--contimeout", "10s", "--timeout", "20s", "--retries", "1")
	if dirsOnly {
		args = append(args, "--dirs-only")
	}
	args = append(args, "--", target)

	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("upload: 列出遠端目錄失敗: %s", detail)
	}

	var raw []struct {
		Path     string `json:"Path"`
		Name     string `json:"Name"`
		Size     int64  `json:"Size"`
		MimeType string `json:"MimeType"`
		ModTime  string `json:"ModTime"`
		IsDir    bool   `json:"IsDir"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &raw); err != nil {
		return nil, fmt.Errorf("upload: 解析 lsjson 失敗: %w", err)
	}
	out := make([]RemoteEntry, 0, len(raw))
	for _, it := range raw {
		full := it.Name
		if cleanPath != "" {
			full = cleanPath + "/" + it.Name
		}
		out = append(out, RemoteEntry{
			Path:     full,
			Name:     it.Name,
			Size:     it.Size,
			MimeType: it.MimeType,
			ModTime:  it.ModTime,
			IsDir:    it.IsDir,
		})
	}
	return out, nil
}

// progressReader 追蹤流式上傳（rclone rcat）的實時已傳位元組與速率。
type progressReader struct {
	r        io.Reader
	total    int64
	done     int64
	started  time.Time
	lastEmit time.Time
	onProg   ProgressFn
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 {
		p.done += int64(n)
		now := time.Now()
		if p.onProg != nil && (now.Sub(p.lastEmit) >= 300*time.Millisecond || err == io.EOF) {
			p.lastEmit = now
			elapsed := now.Sub(p.started).Seconds()
			var speed float64
			if elapsed > 0 {
				speed = float64(p.done) / elapsed
			}
			p.onProg(p.done, p.total, speed)
		}
	}
	return n, err
}

// RCat 以 `rclone rcat` 將串流（reader）直接上傳至遠端目標，零本地磁碟落地。
func (c *Client) RCat(ctx context.Context, reader io.Reader, dst string, totalBytes int64, onProgress ProgressFn) (*UploadResult, error) {
	if reader == nil || dst == "" {
		return nil, errors.New("upload: 流式上傳來源與目標不可為空")
	}
	if _, _, err := SplitRemotePath(dst); err != nil {
		return nil, err
	}
	// rcat 是無條件覆寫的串流寫入，--ignore-existing 對它不起作用；
	// skip 策略必須在上傳前顯式判斷目標是否已存在。
	if strings.EqualFold(strings.TrimSpace(c.cfg.ConflictPolicy), "skip") {
		if exists, err := c.remotePathExists(ctx, dst); err == nil && exists {
			return &UploadResult{Skipped: true, TotalBytes: totalBytes}, nil
		}
	}
	args := append([]string{}, c.baseArgs()...)
	args = append(args, "rcat")
	if totalBytes > 0 {
		args = append(args, "--size", fmt.Sprint(totalBytes))
	}
	if c.cfg.BWLimit != "" {
		args = append(args, "--bwlimit", c.cfg.BWLimit)
	}
	args = append(args, "--", dst)

	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()
	pr := &progressReader{
		r:       reader,
		total:   totalBytes,
		started: time.Now(),
		onProg:  onProgress,
	}
	cmd.Stdin = pr
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		exit := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		}
		return nil, &ExitError{Exit: exit, Err: err, Detail: strings.TrimSpace(stderr.String())}
	}
	elapsed := time.Since(pr.started).Seconds()
	var speed float64
	if elapsed > 0 {
		speed = float64(pr.done) / elapsed
	}
	return &UploadResult{
		Bytes:      pr.done,
		TotalBytes: max(totalBytes, pr.done),
		Elapsed:    elapsed,
		SpeedBps:   speed,
	}, nil
}

// formatRcloneIncludePattern 智慧格式化 rclone --include 篩選條件：
// 已是 {{regex}} 原樣透傳；純正則語法自動包 {{...}}；一般 glob（如 *.mp4）直接原樣傳入避免語法錯。
func formatRcloneIncludePattern(p string) string {
	if strings.HasPrefix(p, "{{") && strings.HasSuffix(p, "}}") {
		return p
	}
	// 偵測常見正則特徵（錨點、逸出、群組、或運算子、量詞）
	if strings.ContainsAny(p, `^$|\()+`) {
		return "{{" + p + "}}"
	}
	return p
}

// Transfer 以 `rclone copy` 在兩個 Rclone Remote 之間直接跨雲互傳（支援可選 include glob/regex 篩選）。
func (c *Client) Transfer(ctx context.Context, srcRemotePath, dstRemotePath, includePattern string, onProgress ProgressFn) (*UploadResult, error) {
	if _, _, err := SplitRemotePath(srcRemotePath); err != nil {
		return nil, fmt.Errorf("來源路徑無效: %w", err)
	}
	if _, _, err := SplitRemotePath(dstRemotePath); err != nil {
		return nil, fmt.Errorf("目標路徑無效: %w", err)
	}
	args := append([]string{}, c.baseArgs()...)
	args = append(args, "copy")
	args = append(args, c.transportArgs()...)
	if p := strings.TrimSpace(includePattern); p != "" {
		if strings.ContainsAny(p, "\r\n\x00") {
			return nil, errors.New("upload: 過濾規則不可包含控制字元")
		}
		// 智慧識別篩選語法：
		// 1) 已以 rclone {{regex}} 包裹 → 原樣透傳避免雙重包裝
		// 2) 常見 glob（如 *.mp4、**/*.zip）→ 原樣透傳給 rclone --include
		// 3) 顯式正則（含 ^ $ | \ ( ) [ ] + 等正則語法）→ 自動以 {{...}} 包裹
		inc := formatRcloneIncludePattern(p)
		args = append(args, "--include", inc)
	}
	args = append(args, "--", srcRemotePath, dstRemotePath)

	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("upload: 建立管道失敗: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("upload: 建立管道失敗: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("upload: 啟動 rclone 失敗: %w", err)
	}

	var (
		last       *Stats
		errLines   []string
		stdoutDone = make(chan struct{})
		stderrDone = make(chan struct{})
	)
	go func() {
		defer close(stdoutDone)
		drainLines(stdoutPipe)
	}()
	go func() {
		defer close(stderrDone)
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if st := parseStatsLine(line); st != nil {
				last = st
				if onProgress != nil {
					onProgress(st.Bytes, st.TotalBytes, st.Speed)
				}
				continue
			}
			if detail := extractErrorDetail(line); detail != "" {
				if len(errLines) == 0 || errLines[len(errLines)-1] != detail {
					errLines = append(errLines, detail)
					if len(errLines) > 3 {
						errLines = errLines[len(errLines)-3:]
					}
				}
			}
		}
	}()
	<-stdoutDone
	<-stderrDone
	if err := cmd.Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		exit := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		}
		if exit == 9 {
			if last == nil {
				last = &Stats{}
			}
			return &UploadResult{Bytes: last.Bytes, TotalBytes: last.TotalBytes, Elapsed: last.ElapsedTime, SpeedBps: last.Speed}, nil
		}
		return nil, &ExitError{Exit: exit, Err: err, Detail: strings.Join(errLines, "; ")}
	}
	if last == nil {
		last = &Stats{}
	}
	return &UploadResult{Bytes: last.Bytes, TotalBytes: last.TotalBytes, Elapsed: last.ElapsedTime, SpeedBps: last.Speed}, nil
}

// UploadResult 為單次上傳結果。
type UploadResult struct {
	Bytes      int64
	TotalBytes int64
	Elapsed    float64
	SpeedBps   float64
	// Skipped 表示目標已存在且策略為 skip：本輪未傳輸任何位元組（非失敗）。
	Skipped bool
}

// remotePathExists 以 `rclone lsjson` 檢查遠端單一檔案是否已存在；
// 供 rcat 這類無條件覆寫的操作實作 skip 衝突策略。
func (c *Client) remotePathExists(ctx context.Context, dst string) (bool, error) {
	remote, p, err := SplitRemotePath(dst)
	if err != nil {
		return false, err
	}
	// 取父目錄與檔名：lsjson 對單一檔案路徑回傳含該檔的陣列，不存在時為空陣列
	dir, name := pathDirBase(p)
	args := append([]string{}, c.baseArgs()...)
	args = append(args, "lsjson", "--contimeout", "10s", "--timeout", "20s", "--retries", "1", "--", remote+":"+dir)
	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()
	var stdout strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return false, err
	}
	var entries []struct {
		Name string `json:"Name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &entries); err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// CopyTo 上傳單一檔案到 remote 目標（rclone copyto：目標可指定不同檔名）。
func (c *Client) CopyTo(ctx context.Context, src, dst string, onProgress ProgressFn) (*UploadResult, error) {
	return c.upload(ctx, "copyto", src, dst, onProgress)
}

// Copy 上傳目錄到 remote 目標（rclone copy：保留結構、可重入、跳過相同檔案）。
func (c *Client) Copy(ctx context.Context, srcDir, dstDir string, onProgress ProgressFn) (*UploadResult, error) {
	return c.upload(ctx, "copy", srcDir, dstDir, onProgress)
}

// uploadArgs 組裝 copy/copyto 命令列：旗標全部置於 -- 之前，src/dst 為
// 位置參數且 dst 由使用者設定；以 -- 終止旗標解析避免以 '-' 開頭的 remote
// 被 rclone 當成旗標。
func (c *Client) uploadArgs(command, src, dst string) []string {
	args := append([]string{}, c.baseArgs()...)
	args = append(args, command)
	args = append(args, c.transportArgs()...)
	args = append(args, "--", src, dst)
	return args
}

// upload 為 copy/copyto 的共用執行路徑。
//
// 校驗語意：copy 完成時 rclone 自動比對 hash（不符報 "corrupted on transfer"
// 並以非零退出碼結束）；後端無 hash 時退化為 size 比對——依賴 rclone 內建
// 校驗即可，無需本程序二次實作（架構 §8 風險 #9）。
//
// 進度經 NDJSON stats 逐行解析後回調；上傳中的 stats 事件與完成事件均觸發。
func (c *Client) upload(ctx context.Context, command, src, dst string, onProgress ProgressFn) (*UploadResult, error) {
	if src == "" || dst == "" {
		return nil, errors.New("upload: 上傳來源與目標不可為空")
	}
	// 目標必須為 remote: 語意（含冒號）——避免把本地路徑誤當目標
	if !strings.Contains(dst, ":") {
		return nil, fmt.Errorf("upload: 上傳目標 %q 不含 remote 前綴（預期 remote:path）", dst)
	}

	// 所有旗標需置於 -- 之前；src/dst 為位置參數且 dst 由使用者設定，
	// 以 -- 終止旗標解析避免以 '-' 開頭的 remote 被 rclone 當成旗標。
	args := c.uploadArgs(command, src, dst)
	cmd := exec.CommandContext(ctx, c.cfg.Path, args...)
	cmd.Env = c.env()

	// stderr 承載 NDJSON stats；stdout 通常為空——兩者都 drain 防止 pipe 死鎖
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("upload: 建立管道失敗: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("upload: 建立管道失敗: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("upload: 啟動 rclone 失敗: %w", err)
	}

	// 逐行解析 stats。兩個 pipe 都必須先讀到 EOF 再呼叫 Wait：
	// os/exec 的 Wait 會關閉 pipe，過早 Wait 可能丟失尚未讀取的進度；
	// 同時也確保背景 goroutine 不再寫 last，避免資料競爭。
	var (
		last       *Stats
		errLines   []string
		stdoutDone = make(chan struct{})
		stderrDone = make(chan struct{})
	)
	go func() {
		defer close(stdoutDone)
		drainLines(stdoutPipe)
	}()
	go func() {
		defer close(stderrDone)
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			st := parseStatsLine(line)
			if st != nil {
				last = st
				if onProgress != nil {
					onProgress(st.Bytes, st.TotalBytes, st.Speed)
				}
				continue
			}
			if detail := extractErrorDetail(line); detail != "" {
				// 僅保留最後 3 條不重複的錯誤詳情，避免大量日誌撐爆錯誤訊息
				if len(errLines) == 0 || errLines[len(errLines)-1] != detail {
					errLines = append(errLines, detail)
					if len(errLines) > 3 {
						errLines = errLines[len(errLines)-3:]
					}
				}
			}
		}
	}()

	<-stdoutDone
	<-stderrDone
	if err := cmd.Wait(); err != nil {
		// 優雅停止／暫停／取消時 exec.CommandContext 會殺掉子進程並回傳 ExitError，
		// 必須優先回傳 ctx.Err()，確保上層不誤判為 failed_up。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		exit := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		}
		// --error-on-no-transfer：目標已存在全部檔案、本輪零傳輸時 rclone
		// 以退出碼 9 結束（fs.ExitNoFilesTransferred）。這發生在「上傳實際
		// 成功但本地結算失敗後的重試」——目標內容與來源一致正是上傳成功的
		// 證明，視為冪等成功；否則此類 item 會永遠 failed_up（除非手動清空
		// 雲端檔案）。
		// 但源目錄被外部清空（使用者清理、清理競態）時同樣是零傳輸：此時不能
		// 當成成功，否則 item 標 done、extracted_dir 清空，若再搭配
		// DeleteArchiveAfterExtract 就會「雲端沒有新產物而本地來源已滅」。
		if exit == 9 && sourceHasFiles(src) {
			if last == nil {
				last = &Stats{}
			}
			return &UploadResult{
				Bytes:      last.Bytes,
				TotalBytes: last.TotalBytes,
				Elapsed:    last.ElapsedTime,
				SpeedBps:   last.Speed,
			}, nil
		}
		return nil, &ExitError{
			Exit:   exit,
			Err:    err,
			Detail: strings.Join(errLines, "; "),
		}
	}
	if last == nil {
		// 無 stats 輸出仍視為成功（極小檔案時 rclone 可能僅輸出一行）
		last = &Stats{}
	}
	return &UploadResult{
		Bytes:      last.Bytes,
		TotalBytes: last.TotalBytes,
		Elapsed:    last.ElapsedTime,
		SpeedBps:   last.Speed,
	}, nil
}

// ExitError 表示 rclone 以非零退出碼結束（校驗失敗 / 後端錯誤等）。
// Exit 為進程退出碼（無法取得時 -1），Detail 保留 stderr 關鍵錯誤訊息供診斷。
type ExitError struct {
	Exit   int
	Err    error
	Detail string
}

func (e *ExitError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("upload: rclone 失敗（退出碼 %d）: %s", e.Exit, e.Detail)
	}
	return fmt.Sprintf("upload: rclone 失敗（退出碼 %d）: %v", e.Exit, e.Err)
}

// Unwrap 暴露底層錯誤，確保 errors.Is / errors.As 鏈不斷裂。
func (e *ExitError) Unwrap() error {
	return e.Err
}

// extractErrorDetail 從 rclone stderr 單行中提取錯誤詳情（支援 JSON 與純文字）。
func extractErrorDetail(line []byte) string {
	trimmed := trimSpace(line)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' {
		var entry jsonLogEntry
		if err := json.Unmarshal(trimmed, &entry); err == nil {
			lvl := strings.ToLower(strings.TrimSpace(entry.Level))
			if lvl == "error" || lvl == "critical" || lvl == "fatal" {
				return strings.TrimSpace(entry.Msg)
			}
			return ""
		}
	}
	return string(trimmed)
}

// drainLines 消耗 stdout 防止 pipe buffer 寫滿死鎖。
func drainLines(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
	}
}

// Stats 為 rclone NDJSON stats 事件（欄位實測自 rclone v1.75/v1.76：
// bytes=已傳、totalBytes=總量、speed=bytes/s、elapsedTime=秒）。
type Stats struct {
	Bytes       int64   `json:"bytes"`
	TotalBytes  int64   `json:"totalBytes"`
	Speed       float64 `json:"speed"`
	ElapsedTime float64 `json:"elapsedTime"`
	Errors      int     `json:"errors"`
}

// jsonLogEntry 為 --use-json-log 的外層結構。
type jsonLogEntry struct {
	Level string          `json:"level"`
	Msg   string          `json:"msg"`
	Stats json.RawMessage `json:"stats"`
}

// parseStatsLine 解析一行 NDJSON；非 stats 事件回傳 nil。
func parseStatsLine(line []byte) *Stats {
	line = trimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil
	}
	var entry jsonLogEntry
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil
	}
	if len(entry.Stats) == 0 || string(entry.Stats) == "null" {
		return nil
	}
	var st Stats
	if err := json.Unmarshal(entry.Stats, &st); err != nil {
		return nil
	}
	return &st
}

func trimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isSpaceByte(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isSpaceByte(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// SplitRemotePath 拆分 "remote:path" 為 (remote, path)；
// 無冒號（本地路徑）或 Windows 盤符路徑（C:/...）回傳錯誤——上傳目標必須為 remote 語意。
func SplitRemotePath(dst string) (string, string, error) {
	remote, path, found := strings.Cut(dst, ":")
	if !found || remote == "" {
		return "", "", fmt.Errorf("upload: 目標 %q 不是有效的 remote:path 形式", dst)
	}
	// Windows 盤符（單字母 + 冒號）是本地路徑，不是 remote——防誤傳本地
	if len(remote) == 1 && (remote[0] >= 'A' && remote[0] <= 'Z' || remote[0] >= 'a' && remote[0] <= 'z') {
		return "", "", fmt.Errorf("upload: 目標 %q 看似本地盤符路徑而非 remote:path", dst)
	}
	return remote, filepath.ToSlash(path), nil
}

// pathDirBase 將遠端路徑拆為父目錄與檔名（以 / 分隔的 POSIX 形式）。
func pathDirBase(p string) (string, string) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return "", ""
	}
	dir := path.Dir(p)
	if dir == "." {
		dir = ""
	}
	return dir, path.Base(p)
}

// sourceHasFiles 回報本地來源是否「確實存在但沒有任何內容」；
// 供 exit 9 區分「目標已齊、真的無需傳輸」與「來源已被外部清空」。
// 來源不存在時回傳 true（沿用冪等語意）：本地清理後重試、或來源為遠端路徑時，
// 不應因 stat 失敗而破壞冪等成功。
func sourceHasFiles(src string) bool {
	st, err := os.Stat(src)
	if err != nil {
		return true
	}
	if st.Mode().IsRegular() {
		return st.Size() > 0
	}
	if !st.IsDir() {
		return true
	}
	found := false
	_ = filepath.WalkDir(src, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}
