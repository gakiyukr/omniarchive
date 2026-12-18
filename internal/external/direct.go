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

// CheckSafePublicURL 驗證目標 URL 為公開 http/https 位址，阻擋內網／本機／雲端 metadata SSRF。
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
	if err != nil {
		// DNS 暫時無法解析時交給後續實際 HTTP 請求處理；但若能解析且含私網 IP 一律拒絕
		return nil
	}
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return fmt.Errorf("external: 主機 %q 解析到內網位址 %s（SSRF 防護）", host, ip.String())
		}
	}
	return nil
}

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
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
		client = &http.Client{
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("external: 重新導向次數過多")
				}
				if !req.AllowPrivate {
					return CheckSafePublicURL(r.URL.String())
				}
				return nil
			},
		}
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
