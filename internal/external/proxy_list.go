package external

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	maxExternalProxyEntries = 50
	defaultIPSBGeoIPEndpoint = "https://api.ip.sb/geoip"
)

var proxyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)

// ProxyEntry 代表一個已命名的外部下載出口代理（供所有非 Telegram 下載與解析引擎共用）。
type ProxyEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// NormalizeProxyEntries 校驗並正規化外部下載代理清單（自動補齊缺少的 ID，拒絕非法 URL 與重複 ID）。
func NormalizeProxyEntries(entries []ProxyEntry) ([]ProxyEntry, error) {
	if len(entries) > maxExternalProxyEntries {
		return nil, fmt.Errorf("外部代理數量不可超過 %d 個", maxExternalProxyEntries)
	}
	out := make([]ProxyEntry, 0, len(entries))
	seenID := make(map[string]bool, len(entries))
	for i, item := range entries {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			return nil, fmt.Errorf("第 %d 個代理名稱不可為空", i+1)
		}
		if strings.ContainsAny(name, "\r\n\x00") {
			return nil, fmt.Errorf("第 %d 個代理名稱不可包含控制字元", i+1)
		}
		if len([]rune(name)) > 64 {
			return nil, fmt.Errorf("第 %d 個代理名稱不可超過 64 字元", i+1)
		}
		rawURL := strings.TrimSpace(item.URL)
		if rawURL == "" {
			return nil, fmt.Errorf("代理「%s」位址不可為空", name)
		}
		if err := ValidateProxyURL(rawURL); err != nil {
			return nil, fmt.Errorf("代理「%s」位址無效：%w", name, err)
		}
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = generateProxyID(seenID)
		} else {
			if !proxyIDPattern.MatchString(id) {
				return nil, fmt.Errorf("代理「%s」ID 格式無效（僅允許英數與 _ -）", name)
			}
			if seenID[id] {
				return nil, fmt.Errorf("代理 ID %q 重複", id)
			}
		}
		seenID[id] = true
		out = append(out, ProxyEntry{
			ID:   id,
			Name: name,
			URL:  rawURL,
		})
	}
	return out, nil
}

func generateProxyID(seen map[string]bool) string {
	for i := 0; i < 16; i++ {
		var b [4]byte
		_, _ = rand.Read(b[:])
		cand := "p_" + hex.EncodeToString(b[:])
		if !seen[cand] {
			return cand
		}
	}
	return fmt.Sprintf("p_%d", len(seen)+1)
}

// ParseProxyListJSON 解析 settings 表中的 external.proxies JSON，並在尚未建立新清單時向下相容舊單一代理鍵。
func ParseProxyListJSON(rawProxiesJSON, legacyProxyURL string) []ProxyEntry {
	raw := strings.TrimSpace(rawProxiesJSON)
	if raw != "" {
		var list []ProxyEntry
		if json.Unmarshal([]byte(raw), &list) == nil {
			out := make([]ProxyEntry, 0, len(list))
			for _, it := range list {
				u := strings.TrimSpace(it.URL)
				if u == "" {
					continue
				}
				id := strings.TrimSpace(it.ID)
				if id == "" {
					id = fmt.Sprintf("p_%d", len(out)+1)
				}
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = RedactProxyURL(u)
				}
				out = append(out, ProxyEntry{ID: id, Name: name, URL: u})
			}
			return out
		}
	}
	if legacy := strings.TrimSpace(legacyProxyURL); legacy != "" {
		return []ProxyEntry{
			{
				ID:   "default",
				Name: "預設代理",
				URL:  legacy,
			},
		}
	}
	return []ProxyEntry{}
}

// ResolveProxyEntry 依 proxyID 從代理清單挑選目標代理：
//   - proxyID 為空時回傳清單第一筆（清單空則 false）
//   - proxyID 非空時精準比對 ID（找不到則 false，避免靜默退回其他節點）
func ResolveProxyEntry(entries []ProxyEntry, proxyID string) (ProxyEntry, bool) {
	if len(entries) == 0 {
		return ProxyEntry{}, false
	}
	id := strings.TrimSpace(proxyID)
	if id == "" {
		return entries[0], true
	}
	for _, e := range entries {
		if e.ID == id {
			return e, true
		}
	}
	return ProxyEntry{}, false
}

// ProxyTestResult 為透過 api.ip.sb/geoip 測試出口代理（或本機直連）的診斷結果。
type ProxyTestResult struct {
	OK              bool   `json:"ok"`
	LatencyMS       int64  `json:"latency_ms"`
	IP              string `json:"ip,omitempty"`
	ASN             int    `json:"asn,omitempty"`
	ASNOrganization string `json:"asn_organization,omitempty"`
	ISP             string `json:"isp,omitempty"`
	Country         string `json:"country,omitempty"`
	CountryCode     string `json:"country_code,omitempty"`
	Region          string `json:"region,omitempty"`
	City            string `json:"city,omitempty"`
	Error           string `json:"error,omitempty"`
	ErrorCode       string `json:"error_code,omitempty"`
}

// TestProxyViaIPSB 透過與外部下載引擎一致的 HTTP Client 呼叫 api.ip.sb/geoip，
// 檢測指定代理（proxyURL 為空時強制本機直連）的連通性、延遲、出口 IP 與 ASN 資訊。
func TestProxyViaIPSB(ctx context.Context, proxyURL, endpoint string, allowPrivate bool) ProxyTestResult {
	start := time.Now()
	p := strings.TrimSpace(proxyURL)
	if err := ValidateProxyURL(p); err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}
	target := strings.TrimSpace(endpoint)
	if target == "" {
		target = defaultIPSBGeoIPEndpoint
	}
	client, err := NewSafeHTTPClientWithProxy(12*time.Second, allowPrivate, p, p == "", false)
	if err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     redactErr(err.Error(), p),
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     redactErr(err.Error(), p),
		}
	}
	req.Header.Set("User-Agent", mediaFireBrowserUA)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: latency,
			Error:     redactErr(err.Error(), p),
		}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: latency,
			Error:     fmt.Sprintf("讀取 ip.sb 回應失敗：%s", redactErr(err.Error(), p)),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: latency,
			Error:     fmt.Sprintf("ip.sb 回應異常（HTTP %d）", resp.StatusCode),
		}
	}

	var wire struct {
		IP              string `json:"ip"`
		ASN             int    `json:"asn"`
		ASNOrganization string `json:"asn_organization"`
		ISP             string `json:"isp"`
		Organization    string `json:"organization"`
		Country         string `json:"country"`
		CountryCode     string `json:"country_code"`
		Region          string `json:"region"`
		City            string `json:"city"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: latency,
			Error:     "解析 ip.sb JSON 回應失敗",
		}
	}
	if strings.TrimSpace(wire.IP) == "" {
		return ProxyTestResult{
			OK:        false,
			LatencyMS: latency,
			Error:     "ip.sb 回應缺少 IP 欄位",
		}
	}
	asnOrg := strings.TrimSpace(wire.ASNOrganization)
	if asnOrg == "" {
		asnOrg = strings.TrimSpace(wire.Organization)
	}
	if asnOrg == "" {
		asnOrg = strings.TrimSpace(wire.ISP)
	}
	return ProxyTestResult{
		OK:              true,
		LatencyMS:       latency,
		IP:              strings.TrimSpace(wire.IP),
		ASN:             wire.ASN,
		ASNOrganization: asnOrg,
		ISP:             strings.TrimSpace(wire.ISP),
		Country:         strings.TrimSpace(wire.Country),
		CountryCode:     strings.TrimSpace(wire.CountryCode),
		Region:          strings.TrimSpace(wire.Region),
		City:            strings.TrimSpace(wire.City),
	}
}

func redactErr(msg, proxyURL string) string {
	if proxyURL == "" {
		return msg
	}
	return strings.ReplaceAll(msg, proxyURL, RedactProxyURL(proxyURL))
}
