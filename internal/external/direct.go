package external

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// CheckSafePublicURL 驗證目標 URL 為公開 http/https 位址，阻擋內網／本機／CGNAT／雲端 metadata SSRF。
func CheckSafePublicURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("external: 無效 URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("external: 不支援的協定 %q（僅允許 http / https）", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("external: URL 缺少主機名稱")
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return fmt.Errorf("external: 拒絕存取內網主機 %q（SSRF 防護）", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return fmt.Errorf("external: 拒絕存取內網位址 %s（SSRF 防護）", ip.String())
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("external: 無法解析主機 %q（SSRF 防護拒絕未驗證主機）", host)
	}
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return fmt.Errorf("external: 主機 %q 解析到內網位址 %s（SSRF 防護）", host, ip.String())
		}
	}
	return nil
}

var extraBlockedCIDRs = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",       // 本網段（IsUnspecified 僅含 0.0.0.0，會漏掉 0.0.0.1 等）
		"100.64.0.0/10",   // CGNAT / Tailscale / 雲端私網常用
		"192.0.0.0/24",    // IETF 協議保留
		"198.18.0.0/15",   // 基準測試保留
		"240.0.0.0/4",     // 保留位址空間
		"169.254.0.0/16",  // Link-Local / 雲端 Metadata
		"fc00::/7",        // IPv6 ULA
		"fe80::/10",       // IPv6 Link-Local
	}
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			out = append(out, n)
		}
	}
	return out
}()

func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, block := range extraBlockedCIDRs {
		if block.Contains(ip) {
			return true
		}
	}
	return false
}

// NewSafeHTTPClient 建立具備 Dial 階段 IP 校驗與重定向 SSRF 防護的 HTTP Client，
// 可同時防範 302 重定向與 DNS Rebinding 攻擊。
func NewSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if isPrivateIP(ip) {
					return nil, fmt.Errorf("external: 拒絕連線至內網位址 %s（SSRF 防護）", ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("external: 無法解析主機 %q: %w", host, err)
			}
			for _, ipAddr := range ips {
				if isPrivateIP(ipAddr.IP) {
					return nil, fmt.Errorf("external: 主機 %q 解析到內網位址 %s（SSRF 防護）", host, ipAddr.IP.String())
				}
			}
			// 直接連線至剛驗證通過的 IP，阻斷 TOCTOU DNS Rebinding
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("external: 重新導向次數過多")
			}
			if !allowPrivate {
				return CheckSafePublicURL(r.URL.String())
			}
			return nil
		},
	}
}

// DirectRequest 描述單次安全 HTTP 直鏈下載參數（支援 .part Range 續傳與自訂 Header）。
type DirectRequest struct {
	URL          string
	PartPath     string
	Headers      map[string]string
	HTTPClient   *http.Client
	AllowPrivate bool
	OnProgress   func(done, total int64)
}

// DirectResult 回傳下載後的檔名提示與位元組大小。
type DirectResult struct {
	FileName    string
	ContentType string
	Bytes       int64
}

// DownloadDirect 執行 HTTP 直鏈下載到 PartPath，支援 Range 斷點續傳與防重定向 SSRF。
func DownloadDirect(ctx context.Context, req DirectRequest) (*DirectResult, error) {
	if !req.AllowPrivate {
		if err := CheckSafePublicURL(req.URL); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(req.PartPath), 0o750); err != nil {
		return nil, fmt.Errorf("external: 建立下載目錄失敗: %w", err)
	}

	var offset int64
	if st, err := os.Stat(req.PartPath); err == nil && !st.IsDir() {
		offset = st.Size()
	}

	client := req.HTTPClient
	if client == nil {
		client = NewSafeHTTPClient(0, req.AllowPrivate)
	} else if !req.AllowPrivate {
		// 若呼叫端提供自訂 client，仍強制複製並包覆 CheckRedirect 防止重定向 SSRF
		cloned := *client
		origCheck := cloned.CheckRedirect
		cloned.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("external: 重新導向次數過多")
			}
			if err := CheckSafePublicURL(r.URL.String()); err != nil {
				return err
			}
			if origCheck != nil {
				return origCheck(r, via)
			}
			return nil
		}
		client = &cloned
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", "tg-archive/1.0")
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && !strings.ContainsAny(v, "\r\n") {
			httpReq.Header.Set(k, v)
		}
	}
	if offset > 0 {
		httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("external: HTTP 請求失敗: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		return &DirectResult{
			FileName:    inferDirectFileName(req.URL, resp),
			ContentType: resp.Header.Get("Content-Type"),
			Bytes:       offset,
		}, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("external: HTTP %d", resp.StatusCode)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if resp.StatusCode == http.StatusPartialContent && offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
		offset = 0
	}

	f, err := os.OpenFile(req.PartPath, flags, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	total := resp.ContentLength
	if total > 0 && offset > 0 {
		total += offset
	}
	done := offset
	buf := make([]byte, 64*1024)
	lastEmit := time.Now()
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				return nil, wErr
			}
			done += int64(n)
			if req.OnProgress != nil && (time.Since(lastEmit) >= 200*time.Millisecond || rErr == io.EOF) {
				lastEmit = time.Now()
				req.OnProgress(done, total)
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return nil, rErr
		}
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	return &DirectResult{
		FileName:    inferDirectFileName(req.URL, resp),
		ContentType: resp.Header.Get("Content-Type"),
		Bytes:       done,
	}, nil
}

func inferDirectFileName(rawURL string, resp *http.Response) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn := strings.TrimSpace(params["filename"]); fn != "" {
				return filepath.Base(fn)
			}
		}
	}
	if u, err := url.Parse(rawURL); err == nil {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			return base
		}
	}
	return "download"
}
