// Package nodes 實作分散式子節點（Worker Agent）的中控端管理、租約調度與最小權限工單組裝。
package nodes

import (
	"github.com/gakiyukr/omniarchive/internal/service"
	"github.com/gakiyukr/omniarchive/internal/tasks"
)

// 節點狀態常數。
const (
	StatusOnline   = "online"
	StatusOffline  = "offline"
	StatusDraining = "draining" // 維護排空：不再領新單，手上任務跑完為止
	StatusDisabled = "disabled" // 已停用：拒絕領單
)

// 遠端維運指令常數。
const (
	CmdUpgrade       = "upgrade"
	CmdInstallChrome = "install_chrome"
	// CmdShutdown 要求子節點取消全部在途任務、回報結果後優雅停止並停用服務。
	// 中控移除節點時先下發此指令，讓節點自己停下來；完整的移除（刪除目錄與
	// systemd unit）由管理員在子節點機器上自行處理——中控不應也無法代勞。
	CmdShutdown = "shutdown"
)

// BoundAccountBrief 為節點詳情中附帶的已綁定 Telegram 帳號摘要（不含敏感資料）。
type BoundAccountBrief struct {
	ID       int64  `json:"id"`
	Label    string `json:"label"`
	Phone    string `json:"phone,omitempty"`
	Username string `json:"username,omitempty"`
	Enabled  bool   `json:"enabled"`
}

// Node 為中控端回傳給 Web UI 的子節點完整狀態視圖。
type Node struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Status          string              `json:"status"`
	Version         string              `json:"version"`
	OSArch          string              `json:"os_arch"`
	IPAddr          string              `json:"ip_addr"`
	Tags            []string            `json:"tags"`
	Capabilities    []string            `json:"capabilities"`
	MaxConcurrent   int                 `json:"max_concurrent"`
	RunningCount    int                 `json:"running_count"`
	FreeBytes       int64               `json:"free_bytes"`
	TotalBytes      int64               `json:"total_bytes"`
	PendingCommand  string              `json:"pending_command,omitempty"`
	LastError       string              `json:"last_error,omitempty"`
	LastHeartbeatAt int64               `json:"last_heartbeat_at"`
	CreatedAt       int64               `json:"created_at"`
	UpdatedAt       int64               `json:"updated_at"`
	BoundAccounts   []BoundAccountBrief `json:"bound_accounts"`
}

// EnrollTokenResult 為建立一次性安裝註冊權杖後的回傳結果（明文 Token 僅回傳這一次）。
type EnrollTokenResult struct {
	Token             string   `json:"token"`
	NodeName          string   `json:"node_name"`
	Tags              []string `json:"tags"`
	MaxConcurrent     int      `json:"max_concurrent"`
	MasterURL         string   `json:"master_url"`
	AllowInsecureHTTP bool     `json:"allow_insecure_http"`
	ExpiresAt         int64    `json:"expires_at"`
}

// ValidatedEnrollToken 為通過驗證的一次性權杖記錄（含建權杖時綁定的中控網址）。
type ValidatedEnrollToken struct {
	NodeName          string
	MasterURL         string
	AllowInsecureHTTP bool
}

// EnrollRequest 為子節點首次註冊請求（`POST /api/agent/enroll`）。
type EnrollRequest struct {
	Token        string   `json:"token"`
	Name         string   `json:"name,omitempty"`
	Version      string   `json:"version"`
	OSArch       string   `json:"os_arch"`
	Capabilities []string `json:"capabilities"`
}

// EnrollResponse 為子節點首次註冊成功後取得的長期身份與密鑰。
type EnrollResponse struct {
	NodeID        string   `json:"node_id"`
	NodeSecret    string   `json:"node_secret"`
	Name          string   `json:"name"`
	Tags          []string `json:"tags"`
	MaxConcurrent int      `json:"max_concurrent"`
}

// HeartbeatRequest 為子節點週期心跳請求（續租、健康狀態與在途任務列表）。
type HeartbeatRequest struct {
	Version        string   `json:"version"`
	OSArch         string   `json:"os_arch"`
	Capabilities   []string `json:"capabilities"`
	RunningCount   int      `json:"running_count"`
	RunningTaskIDs []int64  `json:"running_task_ids"`
	FreeBytes      int64    `json:"free_bytes"`
	TotalBytes     int64    `json:"total_bytes"`
	CommandResult  string   `json:"command_result,omitempty"`
}

// HeartbeatResponse 為中控對心跳的回覆（含最新併發上限、需立即中止的任務與待執行維運指令）。
type HeartbeatResponse struct {
	Status         string  `json:"status"`
	MaxConcurrent  int     `json:"max_concurrent"`
	CancelTaskIDs  []int64 `json:"cancel_task_ids,omitempty"`
	PendingCommand string  `json:"pending_command,omitempty"`
	ServerVersion  string  `json:"server_version"`
}

// ClaimRequest 為子節點拉取待執行工單的請求。
type ClaimRequest struct {
	Capabilities []string `json:"capabilities"`
	FreeBytes    int64    `json:"free_bytes"`
	RunningCount int      `json:"running_count"`
}

// ClaimResponse 為領單回應（Job 為 nil 表示目前無適合本節點的待處理任務）。
type ClaimResponse struct {
	Job *JobBundle `json:"job,omitempty"`
}

// BundleItem 為工單中單一任務項目的完整快照。
type BundleItem struct {
	ID             int64  `json:"id"`
	PeerType       string `json:"peer_type"`
	PeerID         int64  `json:"peer_id"`
	MessageID      int64  `json:"message_id"`
	MediaType      string `json:"media_type,omitempty"`
	FileName       string `json:"file_name,omitempty"`
	FileSize       int64  `json:"file_size,omitempty"`
	MimeType       string `json:"mime_type,omitempty"`
	MediaKey       string `json:"media_key,omitempty"`
	SourceURL      string `json:"source_url,omitempty"`
	Status         string `json:"status"`
	SkipReason     string `json:"skip_reason,omitempty"`
	LocalPath      string `json:"local_path,omitempty"`
	PartOffset     int64  `json:"part_offset,omitempty"`
	ArchiveFormat  string `json:"archive_format,omitempty"`
	FormatMismatch bool   `json:"format_mismatch,omitempty"`
	ExtractedDir   string `json:"extracted_dir,omitempty"`
	ContentHash    string `json:"content_hash,omitempty"`
	MetadataJSON   string `json:"metadata_json,omitempty"`
}

// BundleChat 為 Telegram 任務來源聊天的存取快照（含帳號專屬 access_hash）。
type BundleChat struct {
	PeerType          string `json:"peer_type"`
	PeerID            int64  `json:"peer_id"`
	Title             string `json:"title"`
	Username          string `json:"username,omitempty"`
	AccessHash        int64  `json:"access_hash,omitempty"`
	AccountAccessHash int64  `json:"account_access_hash,omitempty"`
	ChatKind          string `json:"chat_kind,omitempty"`
}

// BundleMessage 為 Telegram 任務項目對應的消息元資料快照。
type BundleMessage struct {
	PeerType     string `json:"peer_type"`
	PeerID       int64  `json:"peer_id"`
	MessageID    int64  `json:"message_id"`
	Date         int64  `json:"date"`
	Text         string `json:"text,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	FileName     string `json:"file_name,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	MediaKey     string `json:"media_key,omitempty"`
	MediaGroupID string `json:"media_group_id,omitempty"`
}

// JobBundle 為中控動態組裝的最小權限執行工單：
// 僅含本任務所需的單一 Remote 片段、本任務解壓密碼、本任務單一代理與（若是 TG 任務）
// 綁定給此節點的單一 Telegram 帳號 Session，絕不下發中控整份配置或密碼庫。
type JobBundle struct {
	Task             tasks.Task                `json:"task"`
	Items            []BundleItem              `json:"items"`
	RcloneINI        string                    `json:"rclone_ini,omitempty"`
	Passwords        []tasks.PasswordCandidate `json:"passwords,omitempty"`
	Settings         map[string]string         `json:"settings,omitempty"`
	TelegramAccount  *service.ExportedAccount  `json:"telegram_account,omitempty"`
	TelegramChats    []BundleChat              `json:"telegram_chats,omitempty"`
	TelegramMessages []BundleMessage           `json:"telegram_messages,omitempty"`
	LeaseTTLSeconds  int                       `json:"lease_ttl_seconds"`
}

// ItemReport 為子節點回報單一項目的最新執行狀態。
type ItemReport struct {
	ID             int64  `json:"id"`
	PeerType       string `json:"peer_type,omitempty"`
	PeerID         int64  `json:"peer_id,omitempty"`
	MessageID      int64  `json:"message_id,omitempty"`
	MediaType      string `json:"media_type,omitempty"`
	Status         string `json:"status"`
	SkipReason     string `json:"skip_reason,omitempty"`
	FileName       string `json:"file_name,omitempty"`
	FileSize       int64  `json:"file_size,omitempty"`
	PartOffset     int64  `json:"part_offset,omitempty"`
	LocalPath      string `json:"local_path,omitempty"`
	ExtractedDir   string `json:"extracted_dir,omitempty"`
	ArchiveFormat  string `json:"archive_format,omitempty"`
	FormatMismatch bool   `json:"format_mismatch,omitempty"`
	ContentHash    string `json:"content_hash,omitempty"`
	Error          string `json:"error,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
}

// EventReport 為子節點增量回傳的事件日誌（對齊 events 表：ts, level, task_id, type, payload）。
type EventReport struct {
	Level   string `json:"level"`
	Type    string `json:"type"`
	Payload string `json:"payload"`
	TS      int64  `json:"ts"`
}

// UploadReport 為子節點回報的 rclone 上傳嘗試記錄（對齊 uploads 表欄位）。
type UploadReport struct {
	TaskItemID int64   `json:"task_item_id,omitempty"`
	RemoteName string  `json:"remote_name"`
	RemotePath string  `json:"remote_path"`
	Status     string  `json:"status"`
	BytesTotal int64   `json:"bytes_total"`
	BytesDone  int64   `json:"bytes_done"`
	SpeedBPS   float64 `json:"speed_bps"`
	Attempts   int     `json:"attempts"`
	Error      string  `json:"error,omitempty"`
	ErrorCode  string  `json:"error_code,omitempty"`
	CreatedAt  int64   `json:"created_at"`
	UpdatedAt  int64   `json:"updated_at"`
}

// FileReport 為子節點回報的檔案登記記錄（中控寫入時自動標註 node_id）。
type FileReport struct {
	MediaKey     string `json:"media_key"`
	ContentHash  string `json:"content_hash,omitempty"`
	FileName     string `json:"file_name,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	LocalPath    string `json:"local_path,omitempty"`
	UploadStatus string `json:"upload_status"`
	RemoteName   string `json:"remote_name,omitempty"`
	RemotePath   string `json:"remote_path,omitempty"`
}

// ProgressReport 為子節點執行中週期回報的任務與項目進度。
type ProgressReport struct {
	Status      string        `json:"status"`
	Phase       string        `json:"phase"`
	DoneItems   int           `json:"done_items"`
	FailedItems int           `json:"failed_items"`
	TotalBytes  int64         `json:"total_bytes"`
	DoneBytes   int64         `json:"done_bytes"`
	Error       string        `json:"error,omitempty"`
	ErrorCode   string        `json:"error_code,omitempty"`
	Items       []ItemReport  `json:"items,omitempty"`
	Events      []EventReport `json:"events,omitempty"`
}

// CompleteReport 為子節點任務結束時的一次性終態回報。
type CompleteReport struct {
	FinalStatus    string         `json:"final_status"` // completed | failed | paused | cancelled
	Error          string         `json:"error,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
	Items          []ItemReport   `json:"items,omitempty"`
	Uploads        []UploadReport `json:"uploads,omitempty"`
	Files          []FileReport   `json:"files,omitempty"`
	Events         []EventReport  `json:"events,omitempty"`
	HitPasswordIDs []int64        `json:"hit_password_ids,omitempty"`
}
