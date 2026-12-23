package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gakiyukr/omniarchive/internal/nodes"
)

// Client 封裝子節點與中控 HTTPS API 的通訊協定。
type Client struct {
	masterURL  string
	nodeID     string
	nodeSecret string
	httpc      *http.Client
}

// NewClient 建立中控 API 客戶端。
func NewClient(masterURL, nodeID, nodeSecret string) *Client {
	return &Client{
		masterURL:  strings.TrimRight(strings.TrimSpace(masterURL), "/"),
		nodeID:     strings.TrimSpace(nodeID),
		nodeSecret: strings.TrimSpace(nodeSecret),
		httpc: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Enroll 使用一次性註冊權杖向中控換取長期 node_id 與 node_secret。
func (c *Client) Enroll(ctx context.Context, req nodes.EnrollRequest) (*nodes.EnrollResponse, error) {
	var resp nodes.EnrollResponse
	if err := c.postJSON(ctx, "/api/agent/enroll", req, &resp, false); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Heartbeat 上報節點健康與在途任務列表、續期租約並取得控制指令。
func (c *Client) Heartbeat(ctx context.Context, req nodes.HeartbeatRequest) (*nodes.HeartbeatResponse, error) {
	var resp nodes.HeartbeatResponse
	if err := c.postJSON(ctx, "/api/agent/heartbeat", req, &resp, true); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Claim 向中控請求領取一筆符合本節點能力與綁定帳號的待處理工單。
func (c *Client) Claim(ctx context.Context, req nodes.ClaimRequest) (*nodes.JobBundle, error) {
	var resp nodes.ClaimResponse
	if err := c.postJSON(ctx, "/api/agent/claim", req, &resp, true); err != nil {
		return nil, err
	}
	return resp.Job, nil
}

// ReportProgress 同步任務執行中進度與增量事件至中控。
func (c *Client) ReportProgress(ctx context.Context, taskID int64, rep nodes.ProgressReport) error {
	path := fmt.Sprintf("/api/agent/tasks/%d/progress", taskID)
	return c.postJSON(ctx, path, rep, nil, true)
}

// CompleteJob 上報任務終態、項目明細、上傳紀錄與檔案登記至中控（內建 3 次退避重試）。
func (c *Client) CompleteJob(ctx context.Context, taskID int64, rep nodes.CompleteReport) error {
	path := fmt.Sprintf("/api/agent/tasks/%d/complete", taskID)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		if err := c.postJSON(ctx, path, rep, nil, true); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return lastErr
}

func (c *Client) postJSON(ctx context.Context, apiPath string, payload any, out any, withAuth bool) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.masterURL+apiPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+c.nodeID+"."+c.nodeSecret)
	}

	resp, err := c.httpc.Do(req)
	if err != nil {
		return fmt.Errorf("連線中控失敗 (%s): %w", apiPath, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("讀取中控回應失敗 (%s): %w", apiPath, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error.Message != "" {
			return fmt.Errorf("中控拒絕請求 (%d %s): %s", resp.StatusCode, errBody.Error.Code, errBody.Error.Message)
		}
		return fmt.Errorf("中控回應錯誤狀態 %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("解析中控回應 JSON 失敗 (%s): %w", apiPath, err)
		}
	}
	return nil
}
