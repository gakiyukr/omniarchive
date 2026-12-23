package external

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Aria2Client 封裝 Aria2 Next（相容標準 Aria2）JSON-RPC 2.0 介面，
// 支援 HTTP/HTTPS、SFTP、磁力連結、ED2K 與 HLS/DASH 下載並輪詢進度。
type Aria2Client struct {
	RPCURL   string // 例如 http://127.0.0.1:6800/jsonrpc
	Secret   string // Aria2 Next rpc-secret（可空）
	ProxyURL string // 選填：支援 http/https/socks5/socks5h（轉為 all-proxy）
	HTTP     *http.Client
}

func (c *Aria2Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

type aria2RPCReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type aria2RPCResp struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Aria2Client) call(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if strings.TrimSpace(c.RPCURL) == "" {
		return nil, errors.New("external: 尚未設定 Aria2 RPC 位址")
	}
	fullParams := make([]any, 0, len(params)+1)
	if sec := strings.TrimSpace(c.Secret); sec != "" {
		fullParams = append(fullParams, "token:"+sec)
	}
	fullParams = append(fullParams, params...)

	body, err := json.Marshal(aria2RPCReq{
		JSONRPC: "2.0",
		ID:      "omniarchive",
		Method:  method,
		Params:  fullParams,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.RPCURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("external: Aria2 RPC 請求失敗: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("external: Aria2 RPC HTTP %d", resp.StatusCode)
	}
	var rpcResp aria2RPCResp
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return nil, err
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("external: Aria2 錯誤（%d）: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

// GetVersion 檢查 Aria2 RPC 連通性與版本號。
func (c *Aria2Client) GetVersion(ctx context.Context) (string, error) {
	raw, err := c.call(ctx, "aria2.getVersion")
	if err != nil {
		return "", err
	}
	var res struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	return res.Version, nil
}

// Aria2Status 描述 Aria2 任務即時狀態。
type Aria2Status struct {
	GID             string   `json:"gid"`
	Status          string   `json:"status"` // active|waiting|paused|error|complete|removed
	TotalLength     int64    `json:"total_length"`
	CompletedLength int64    `json:"completed_length"`
	ErrorMessage    string   `json:"error_message"`
	FollowedBy      []string `json:"followed_by"`
	Files           []string `json:"files"`
}

// AddAndWait 將 URI（HTTP/HTTPS 或 magnet:）提交至 Aria2 並輪詢至完成，回傳落盤檔案清單。
func (c *Aria2Client) AddAndWait(ctx context.Context, uri, outputDir string, onProgress func(done, total int64)) ([]string, error) {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return nil, errors.New("external: Aria2 URI 不可為空")
	}
	opts := map[string]string{}
	if strings.TrimSpace(outputDir) != "" {
		opts["dir"] = outputDir
	}
	if p := strings.TrimSpace(c.ProxyURL); p != "" {
		lower := strings.ToLower(p)
		if strings.HasPrefix(lower, "http://") ||
			strings.HasPrefix(lower, "https://") ||
			strings.HasPrefix(lower, "socks5://") ||
			strings.HasPrefix(lower, "socks5h://") {
			opts["all-proxy"] = p
		}
	}
	rawGID, err := c.call(ctx, "aria2.addUri", []string{uri}, opts)
	if err != nil {
		return nil, err
	}
	var gid string
	if err := json.Unmarshal(rawGID, &gid); err != nil || gid == "" {
		return nil, errors.New("external: Aria2 未回傳有效 GID")
	}

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	cleanupGID := func(targetGID string) {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.call(cleanCtx, "aria2.forceRemove", targetGID)
	}

	const maxConsecutiveErrs = 5
	consecutiveErrs := 0

	for {
		st, err := c.TellStatus(ctx, gid)
		if err != nil {
			if ctx.Err() != nil {
				cleanupGID(gid)
				return nil, ctx.Err()
			}
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutiveErrs {
				cleanupGID(gid)
				return nil, err
			}
			select {
			case <-ctx.Done():
				cleanupGID(gid)
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}
		}
		consecutiveErrs = 0
		if onProgress != nil {
			onProgress(st.CompletedLength, st.TotalLength)
		}
		switch st.Status {
		case "complete":
			// 磁力連結 metadata 下載完成後會跟隨產生實際種子 GID（followedBy）
			if len(st.FollowedBy) > 0 {
				gid = st.FollowedBy[0]
				continue
			}
			return st.Files, nil
		case "paused":
			cleanupGID(gid)
			return nil, errors.New("external: Aria2 任務處於已暫停狀態")
		case "error":
			cleanupGID(gid)
			return nil, fmt.Errorf("external: Aria2 下載失敗: %s", st.ErrorMessage)
		case "removed":
			return nil, errors.New("external: Aria2 任務已被移除")
		}

		select {
		case <-ctx.Done():
			cleanupGID(gid)
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// TellStatus 查詢指定 GID 的當前狀態與產物路徑。
func (c *Aria2Client) TellStatus(ctx context.Context, gid string) (*Aria2Status, error) {
	raw, err := c.call(ctx, "aria2.tellStatus", gid)
	if err != nil {
		return nil, err
	}
	var wire struct {
		GID             string   `json:"gid"`
		Status          string   `json:"status"`
		TotalLength     string   `json:"totalLength"`
		CompletedLength string   `json:"completedLength"`
		ErrorMessage    string   `json:"errorMessage"`
		FollowedBy      []string `json:"followedBy"`
		Files           []struct {
			Path     string `json:"path"`
			Selected string `json:"selected"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	total, _ := strconv.ParseInt(wire.TotalLength, 10, 64)
	done, _ := strconv.ParseInt(wire.CompletedLength, 10, 64)
	files := make([]string, 0, len(wire.Files))
	for _, f := range wire.Files {
		if f.Selected != "" && f.Selected != "true" {
			continue
		}
		if strings.TrimSpace(f.Path) != "" {
			files = append(files, f.Path)
		}
	}
	return &Aria2Status{
		GID:             wire.GID,
		Status:          wire.Status,
		TotalLength:     total,
		CompletedLength: done,
		ErrorMessage:    wire.ErrorMessage,
		FollowedBy:      wire.FollowedBy,
		Files:           files,
	}, nil
}
