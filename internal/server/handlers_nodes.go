package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/agent"
	"github.com/gakiyukr/omniarchive/internal/nodes"
	"github.com/gakiyukr/omniarchive/internal/selfupdate"
	"github.com/gakiyukr/omniarchive/internal/tasks"
	"github.com/gakiyukr/omniarchive/internal/version"
)

// agentPublicLimiter 限制無 Cookie 公開端點（install.sh / agent enroll）的單 IP 請求頻率（每分鐘最多 20 次）。
type ipWindowLimiter struct {
	mu     sync.Mutex
	counts map[string][]int64
}

var agentPublicLimiter = &ipWindowLimiter{counts: make(map[string][]int64)}

func (l *ipWindowLimiter) allow(ip string) bool {
	now := time.Now().UnixMilli()
	cutoff := now - 60_000
	l.mu.Lock()
	defer l.mu.Unlock()
	prev := l.counts[ip]
	kept := prev[:0]
	for _, ts := range prev {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= 20 {
		l.counts[ip] = kept
		return false
	}
	l.counts[ip] = append(kept, now)
	// 定期收斂表大小，防止記憶體膨脹
	if len(l.counts) > 1024 {
		for k, v := range l.counts {
			if len(v) == 0 || v[len(v)-1] < cutoff {
				delete(l.counts, k)
			}
		}
	}
	return true
}

// validateNodeRouting 統一校驗與正規化所有建單端點的節點調度參數（node_policy / target_node_id / target_tags）。
func (s *Server) validateNodeRouting(ctx context.Context, rawPolicy, rawNodeID string, rawTags []string) (policy, nodeID string, tags []string, err error) {
	if !tasks.ValidNodePolicy(rawPolicy) {
		return "", "", nil, errors.New("無效的節點調度策略（支援 auto / local / pin / tag）")
	}
	policy = strings.ToLower(strings.TrimSpace(rawPolicy))
	nodeID = strings.TrimSpace(rawNodeID)
	seen := make(map[string]bool, len(rawTags))
	for _, t := range rawTags {
		v := strings.TrimSpace(t)
		if v != "" && !seen[v] {
			seen[v] = true
			tags = append(tags, v)
		}
	}

	switch policy {
	case tasks.NodePolicyPin:
		if nodeID == "" {
			return "", "", nil, errors.New("指定節點模式（pin）必須提供目標節點 ID")
		}
		if nodeID != "local" && s.nodes != nil {
			if _, nerr := s.nodes.Get(ctx, nodeID); nerr != nil {
				return "", "", nil, fmt.Errorf("指定的目標子節點不存在：%s", nodeID)
			}
		}
		tags = nil
	case tasks.NodePolicyTag:
		if len(tags) == 0 {
			return "", "", nil, errors.New("標籤路由模式（tag）必須填寫至少一個目標節點標籤")
		}
		nodeID = ""
	case tasks.NodePolicyLocal:
		nodeID = ""
		tags = nil
	default:
		nodeID = ""
		tags = nil
	}
	return policy, nodeID, tags, nil
}

// ── 管理員節點管理 API（Web Session + CSRF）──

// handleNodesList 列出全部子節點、集群摘要與純中控模式狀態。
func (s *Server) handleNodesList(w http.ResponseWriter, r *http.Request) {
	list, err := s.nodes.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	var (
		onlineCount   int
		totalSlots    int
		runningCount  int
		totalFreeByte int64
	)
	for _, n := range list {
		if n.Status == nodes.StatusOnline || n.Status == nodes.StatusDraining {
			onlineCount++
			totalSlots += n.MaxConcurrent
			runningCount += n.RunningCount
			totalFreeByte += n.FreeBytes
		}
	}
	writeJSON(w, map[string]any{
		"nodes":                list,
		"local_worker_enabled": s.nodes.LocalWorkerEnabled(r.Context()),
		"server_version":       version.Version,
		"summary": map[string]any{
			"total_nodes":   len(list),
			"online_nodes":  onlineCount,
			"total_slots":   totalSlots,
			"running_count": runningCount,
			"free_bytes":    totalFreeByte,
		},
	})
}

// handleNodesLocalWorkerPut 切換中控本機 Worker 開關（false = 純中控模式，僅派單給子節點）。
func (s *Server) handleNodesLocalWorkerPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "INVALID", "缺少 enabled 欄位")
		return
	}
	if err := s.nodes.SetLocalWorkerEnabled(r.Context(), *req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok":                   true,
		"local_worker_enabled": *req.Enabled,
	})
}

// handleNodeEnrollTokenCreate 建立一次性子節點安裝權杖並將中控對外網址寫入 DB 綁定，產出單引號安全的一鍵安裝指令。
func (s *Server) handleNodeEnrollTokenCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name              string   `json:"name"`
		Tags              []string `json:"tags"`
		MaxConcurrent     int      `json:"max_concurrent"`
		MasterURL         string   `json:"master_url"`
		AllowInsecureHTTP bool     `json:"allow_insecure_http"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	masterURL := strings.TrimRight(strings.TrimSpace(req.MasterURL), "/")
	if masterURL == "" {
		masterURL = inferExternalOrigin(r, s.cfg.Server.TLS)
	}
	u, err := url.Parse(masterURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "無效的中控對外網址（需以 https:// 或 http:// 開頭且不可含帳密）")
		return
	}
	// 僅保留正規化後的 scheme://host[:port]，杜絕任何路徑／參數／shell 元字元
	canonicalMaster := u.Scheme + "://" + u.Host
	if u.Scheme == "http" {
		req.AllowInsecureHTTP = true
	}

	res, err := s.nodes.CreateEnrollToken(r.Context(), req.Name, req.Tags, req.MaxConcurrent, canonicalMaster, req.AllowInsecureHTTP, 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}

	q := url.Values{}
	q.Set("token", res.Token)
	scriptURL := fmt.Sprintf("%s/api/nodes/install.sh?%s", canonicalMaster, q.Encode())
	// 單引號包裹 URL，杜絕終端貼上時的二次展開
	installCmd := fmt.Sprintf("curl -fsSL '%s' | sudo bash", strings.ReplaceAll(scriptURL, "'", `'\''`))

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{
		"token":           res.Token,
		"node_name":       res.NodeName,
		"tags":            res.Tags,
		"max_concurrent":  res.MaxConcurrent,
		"expires_at":      res.ExpiresAt,
		"master_url":      canonicalMaster,
		"script_url":      scriptURL,
		"install_command": installCmd,
	})
}

// handleNodeInstallScript 驗證一次性權杖後動態回傳一鍵安裝 Bash 腳本：
// 中控網址一律取自建權杖時綁定於資料庫的值，絕不接受未驗證的 query 參數覆蓋。
func (s *Server) handleNodeInstallScript(w http.ResponseWriter, r *http.Request) {
	if !agentPublicLimiter.allow(s.clientIP(r)) {
		http.Error(w, "[TGA-SYS-0007] 請求過於頻繁，請稍後再試。\n", http.StatusTooManyRequests)
		return
	}
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	rec, err := s.nodes.ValidateEnrollToken(r.Context(), token)
	if err != nil {
		http.Error(w, "[TGA-AUTH-1005] 無效或已過期的註冊權杖，請回中控重新產生安裝指令。\n", http.StatusNotFound)
		return
	}
	masterURL := strings.TrimRight(strings.TrimSpace(rec.MasterURL), "/")
	if masterURL == "" {
		masterURL = inferExternalOrigin(r, s.cfg.Server.TLS)
	}
	script := agent.RenderInstallScript(masterURL, token, selfupdate.DefaultRepo, version.Version, rec.AllowInsecureHTTP)

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(script))
}

// handleNodeUpdate 編輯節點名稱、路由標籤與併發上限。
func (s *Server) handleNodeUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Name          string   `json:"name"`
		Tags          []string `json:"tags"`
		MaxConcurrent int      `json:"max_concurrent"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	n, err := s.nodes.Update(r.Context(), id, req.Name, req.Tags, req.MaxConcurrent)
	if errors.Is(err, nodes.ErrNodeNotFound) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	writeJSON(w, n)
}

// handleNodeDrain 將節點切為排空維護模式（手上任務跑完後不再領新單）。
func (s *Server) handleNodeDrain(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.nodes.SetStatus(r.Context(), id, nodes.StatusDraining); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "status": nodes.StatusDraining})
}

// handleNodeResume 恢復節點接單。
func (s *Server) handleNodeResume(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.nodes.SetStatus(r.Context(), id, nodes.StatusOnline); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "status": nodes.StatusOnline})
}

// handleNodeUpgrade 下發遠端自我升級指令至子節點。
func (s *Server) handleNodeUpgrade(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.nodes.QueueCommand(r.Context(), id, nodes.CmdUpgrade); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "command": nodes.CmdUpgrade})
}

// handleNodeInstallChrome 下發遠端一鍵安裝 Chrome for Testing 指令至子節點。
func (s *Server) handleNodeInstallChrome(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.nodes.QueueCommand(r.Context(), id, nodes.CmdInstallChrome); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "command": nodes.CmdInstallChrome})
}

// handleNodeDelete 移除子節點：停用並下發 shutdown，讓節點自行取消在途任務並停止。
// 子節點機器上的 systemd 服務與安裝目錄由管理員自行清理，回應中一併提示。
func (s *Server) handleNodeDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	node, err := s.nodes.Delete(r.Context(), id)
	if err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"ok":                 true,
		"shutdown_requested": true,
		"interrupted_tasks":  node.RunningCount,
		"local_cleanup_hint": "子節點已收到停止指令並取消在途任務；請在該機器上執行 systemctl disable --now omniarchive-agent 並自行刪除 /opt/tg-agent。",
	})
}

// ── 子節點協議 API（獨立 Bearer 認證，與管理員 Cookie / CSRF 完全隔離）──

// handleAgentEnroll 子節點持一次性權杖向中控註冊（含單 IP 速率限制）。
func (s *Server) handleAgentEnroll(w http.ResponseWriter, r *http.Request) {
	if !agentPublicLimiter.allow(s.clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "請求過於頻繁，請稍後再試")
		return
	}
	var req nodes.EnrollRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	resp, err := s.nodes.Enroll(r.Context(), req, s.clientIP(r))
	if errors.Is(err, nodes.ErrInvalidToken) {
		writeError(w, http.StatusUnauthorized, "INVALID_TOKEN", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "ENROLL_FAILED", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, resp)
}

// handleAgentHeartbeat 子節點週期心跳與租約續期。
func (s *Server) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	var req nodes.HeartbeatRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	resp, err := s.nodes.Heartbeat(r.Context(), node.ID, req, s.clientIP(r))
	if err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, resp)
}

// handleAgentClaim 子節點領取最小權限執行工單。
func (s *Server) handleAgentClaim(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	var req nodes.ClaimRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	bundle, err := s.nodes.ClaimForNode(r.Context(), node.ID, req)
	if err != nil {
		writeNodeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, nodes.ClaimResponse{Job: bundle})
}

// handleAgentTaskProgress 子節點回報任務執行中進度與增量事件。
func (s *Server) handleAgentTaskProgress(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	var rep nodes.ProgressReport
	if err := readJSON(r, &rep); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.nodes.ReportProgress(r.Context(), node.ID, taskID, rep); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleAgentTaskComplete 子節點回報任務最終結果。
func (s *Server) handleAgentTaskComplete(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeError(w, http.StatusBadRequest, "INVALID", "無效任務 ID")
		return
	}
	var rep nodes.CompleteReport
	if err := readJSON(r, &rep); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID", "請求格式錯誤")
		return
	}
	if err := s.nodes.CompleteJob(r.Context(), node.ID, taskID, rep); err != nil {
		writeNodeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) authenticateAgent(w http.ResponseWriter, r *http.Request) (*nodes.Node, bool) {
	node, err := s.nodes.Authenticate(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "子節點認證失敗或密鑰已被吊銷")
		return nil, false
	}
	return node, true
}

func writeNodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, nodes.ErrNodeNotFound), errors.Is(err, tasks.ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, nodes.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", err.Error())
	case errors.Is(err, nodes.ErrLeaseMismatch):
		writeError(w, http.StatusConflict, "LEASE_MISMATCH", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "INVALID", err.Error())
	}
}

func inferExternalOrigin(r *http.Request, trustProxy bool) string {
	scheme := "https"
	if trustProxy {
		if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "http" || proto == "https" {
			scheme = proto
		}
	} else if r.TLS == nil {
		scheme = "http"
	}
	host := strings.TrimSpace(r.Host)
	if trustProxy {
		if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
			host = xfh
		}
	}
	return scheme + "://" + host
}
