package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gakiyukr/omniarchive/internal/archive"
	"github.com/gakiyukr/omniarchive/internal/crypt"
	"github.com/gakiyukr/omniarchive/internal/database"
	"github.com/gakiyukr/omniarchive/internal/errcode"
	"github.com/gakiyukr/omniarchive/internal/telegram"
	"github.com/gakiyukr/omniarchive/internal/telegraph"
)

// 常見錯誤（CLI / API 層映射為適當的提示或狀態碼）。
var (
	// ErrNotFound 表示任務不存在。
	ErrNotFound = errors.New("任務不存在")
	// ErrDuplicate 表示相同指紋的任務已存在（架構 §8：避免重複建立）。
	ErrDuplicate = errors.New("重複任務：相同內容的任務已存在")
	// ErrInvalidTransition 表示非法狀態轉移。
	ErrInvalidTransition = errors.New("任務狀態轉移非法")
	// ErrNoItems 表示任務沒有任何可執行項目。
	ErrNoItems = errors.New("任務沒有可執行項目（無符合條件的消息或媒體）")
)

// TaskType 為任務類型。
type TaskType string

const (
	TypeMediaDownload TaskType = "media_download"
	TypeArchive       TaskType = "archive" // Milestone 4 起使用
	TypeUpload        TaskType = "upload"  // Milestone 5 起使用
	// TypeTelegraph 為 telegra.ph 頁面圖片下載任務：來源不是 Telegram 媒體，
	// items 以 source_url 記錄圖片 URL，由 Worker 以 HTTP 下載。
	TypeTelegraph TaskType = "telegraph"
	// TypeTransfer 為 Rclone 跨 Remote 互傳任務（免 Telegram，直接 rclone copy）。
	TypeTransfer TaskType = "transfer"
	// TypeYtdlp / TypeDirectLink / TypeAria2 / TypeMediaFire 為外部下載源任務（免 Telegram，可接續解壓與 Rclone 上傳）。
	TypeYtdlp      TaskType = "ytdlp"
	TypeDirectLink TaskType = "direct_link"
	TypeAria2      TaskType = "aria2"
	TypeMediaFire  TaskType = "mediafire"
	// TypeLocalProcess 為本地檔案管理頁發起的單獨解壓／上傳任務（免下載、免 Telegram）。
	TypeLocalProcess TaskType = "local_process"
)

// ProxyMode 定義非 Telegram 外部下載任務的代理使用策略。
const (
	ProxyModeDirect      = "direct"       // 本次直連（不走代理）
	ProxyModeResolveOnly = "resolve_only" // 僅解析分享頁／API 走代理，實際下載轉本機直連
	ProxyModeAll         = "all"          // 解析與下載全程走代理
)

// ValidProxyMode 校驗任務代理模式是否合法（空值視為 direct）。
func ValidProxyMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ProxyModeDirect, ProxyModeResolveOnly, ProxyModeAll:
		return true
	default:
		return false
	}
}

// NodePolicy 定義分散式任務的目標節點路由策略。
const (
	NodePolicyAuto  = "auto"  // 自動均衡（中控本機與在線子節點皆可領取）
	NodePolicyLocal = "local" // 僅由中控本機執行
	NodePolicyPin   = "pin"   // 指定由 TargetNodeID 執行
	NodePolicyTag   = "tag"   // 僅由具備全部 TargetTags 的子節點執行
)

// ValidNodePolicy 校驗任務節點路由策略是否合法（空值視為 auto）。
func ValidNodePolicy(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", NodePolicyAuto, NodePolicyLocal, NodePolicyPin, NodePolicyTag:
		return true
	default:
		return false
	}
}

// Config 為任務參數（序列化於 tasks.config JSON 欄位）。
type Config struct {
	TargetRemote string `json:"target_remote,omitempty"` // 空 = 僅下載不上傳（M5 起使用）
	AutoUpload   bool   `json:"auto_upload,omitempty"`
	KeepLocal    bool   `json:"keep_local,omitempty"`
	// DestName 為用戶命名的目標資料夾名（下載產物落 <files_dir>/<DestName>/）；
	// 空 = 使用 <downloads>/<task_id>/（舊行為）。
	DestName string `json:"dest_name,omitempty"`
	// RemoteFolder 為上傳時在目標 remote 下建立的資料夾名稱；空 = 沿用本機
	// 產物資料夾名（與下載時的 A 資料夾同名），絕不自動加任務號層級。
	RemoteFolder string `json:"remote_folder,omitempty"`

	// 解壓配置（archive 類任務；架構 §7.6）
	Extract                   bool    `json:"extract,omitempty"`       // 下載後執行解壓
	PasswordMode              string  `json:"password_mode,omitempty"` // 空=無密碼 | "vault"=密碼庫候選 | "manual"=手動輸入 | "mixed"=手動+密碼庫
	PasswordIDs               []int64 `json:"password_ids,omitempty"`  // vault/mixed 模式：候選順序
	ManualPasswordsEnc        string  `json:"manual_passwords_enc,omitempty"`
	ManualPasswordCount       int     `json:"manual_password_count,omitempty"`
	DeleteArchiveAfterExtract bool    `json:"delete_archive_after_extract,omitempty"`
	MaxExtractSize            int64   `json:"max_extract_size,omitempty"` // 覆蓋全域上限（0 = 用全域）
	MaxFileCount              int     `json:"max_file_count,omitempty"`   // 同上

	// RetryItemID > 0 時，上傳階段只重試這個 task_item（Web「單筆上傳重試」）。
	// 任務整體 Retry 會清空此欄，恢復為重試所有 failed_up 項目。
	RetryItemID int64 `json:"retry_item_id,omitempty"`

	// 流式直傳（邊下邊傳 Rclone rcat，不落盤；僅限純媒體直傳且 keep_local=false）
	Stream bool `json:"stream,omitempty"`
	// SaveMetadata 為 true 時於同目錄輸出 .meta.json 並一併上傳至雲端
	SaveMetadata bool `json:"save_metadata,omitempty"`
	// ConflictPolicy 控制同名檔衝突策略（rename | overwrite | skip）
	ConflictPolicy string `json:"conflict_policy,omitempty"`
	// FilenameTemplate 自訂檔名模板（支援 {date}/{time}/{msg_id}/{name}/{ext}/{caption}）
	FilenameTemplate string `json:"filename_template,omitempty"`

	// Rclone 跨 Remote 互傳專用參數
	SourceRemote   string `json:"source_remote,omitempty"`
	TransferFilter string `json:"transfer_filter,omitempty"`

	// 外部下載源參數（yt-dlp / HTTP 直鏈 / MediaFire / Telegraph / Aria2）
	// ProxyMode 控制本次任務是否使用外部下載代理：direct（預設直連）| resolve_only（僅解析走代理）| all（全程走代理）
	// ProxyID 指定使用哪一個已配置的外部代理（留空時於非直連模式下回退第一個代理）
	// MediaFireEngine / MediaFireChromeMode 允許逐任務指定下載引擎（chrome / auto / http）與 Chrome 下載方式（browser / hybrid）
	ProxyMode           string            `json:"proxy_mode,omitempty"`
	ProxyID             string            `json:"proxy_id,omitempty"`
	MediaFireEngine     string            `json:"mediafire_engine,omitempty"`
	MediaFireChromeMode string            `json:"mediafire_chrome_mode,omitempty"`
	YtdlpFormat         string            `json:"ytdlp_format,omitempty"`
	ExtractAudio bool              `json:"extract_audio,omitempty"`
	AudioFormat  string            `json:"audio_format,omitempty"`
	YtdlpArgs    []string          `json:"ytdlp_args,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`

	// 分散式子節點調度路由（空值向後相容單機自動模式）
	// NodePolicy: ""|"auto"（自動均衡）| "local"（僅中控本機）| "pin"（指定 TargetNodeID）| "tag"（依 TargetTags）
	// TargetAccountID: Telegram 任務可選指定執行帳號；若該帳號綁定至特定子節點，調度器將強制交由該節點執行
	NodePolicy      string   `json:"node_policy,omitempty"`
	TargetNodeID    string   `json:"target_node_id,omitempty"`
	TargetTags      []string `json:"target_tags,omitempty"`
	TargetAccountID int64    `json:"target_account_id,omitempty"`
}

type activeRun struct {
	token  uint64
	cancel context.CancelFunc
}

// TransitionHook 於任務狀態成功轉移後被呼叫（供通知派發器訂閱終態／暫停事件）。
type TransitionHook func(t *Task, to Status, errMsg string)

// Service 提供任務的建立、查詢與狀態操作；CLI 與 Web 共用。
type Service struct {
	db             *database.DB
	cancelMu       sync.Mutex
	cancelSeq      uint64
	activeRuns     map[int64]activeRun
	transitionHook TransitionHook
}

// SetTransitionHook 註冊任務狀態轉移回調（通知派發用）。
func (s *Service) SetTransitionHook(fn TransitionHook) {
	s.transitionHook = fn
}

// NewService 建立任務服務。
func NewService(db *database.DB) *Service {
	return &Service{
		db:         db,
		activeRuns: make(map[int64]activeRun),
	}
}

// registerCancel 登記正在執行的任務 context 取消函式，回傳本次執行的唯一權杖。
func (s *Service) registerCancel(taskID int64, cancel context.CancelFunc) uint64 {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.activeRuns == nil {
		s.activeRuns = make(map[int64]activeRun)
	}
	s.cancelSeq++
	tok := s.cancelSeq
	s.activeRuns[taskID] = activeRun{token: tok, cancel: cancel}
	return tok
}

// unregisterCancel 僅在權杖匹配時移除取消函式，避免舊執行序覆蓋新恢復任務的登記。
func (s *Service) unregisterCancel(taskID int64, token uint64) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if cur, ok := s.activeRuns[taskID]; ok && cur.token == token {
		delete(s.activeRuns, taskID)
	}
}

// cancelActive 中斷正在執行該任務的 Worker context（若有）。
func (s *Service) cancelActive(taskID int64) {
	s.cancelMu.Lock()
	cur, ok := s.activeRuns[taskID]
	if ok {
		delete(s.activeRuns, taskID)
	}
	s.cancelMu.Unlock()
	if ok && cur.cancel != nil {
		cur.cancel()
	}
}

// Task 為任務的完整記錄。
type Task struct {
	ID          int64    `json:"id"`
	Type        TaskType `json:"type"`
	PeerType    string   `json:"peer_type"`
	PeerID      int64    `json:"peer_id"`
	Title       string   `json:"title"`
	Status      Status   `json:"status"`
	Phase       string   `json:"phase"`
	Config      Config   `json:"config"`
	Fingerprint string   `json:"fingerprint"`
	TotalItems  int      `json:"total_items"`
	DoneItems   int      `json:"done_items"`
	FailedItems int      `json:"failed_items"`
	TotalBytes  int64    `json:"total_bytes"`
	DoneBytes   int64    `json:"done_bytes"`
	// 上傳階段真實進度（uploads 表統計）：DoneItems 在下载完成时就已計滿，
	// 上傳期間用它避免 UI 顯示「滿格但仍在 uploading」的假進度。
	UploadedItems    int    `json:"uploaded_items"`
	UploadTotalItems int    `json:"upload_total_items"`
	AccountID        int64  `json:"account_id"` // 本任務下載所用的賬號（0 = 單賬號模式）
	// AssignedNodeID 為目前承接此任務的子節點 ID（空字串 = 中控本機）。
	AssignedNodeID string `json:"assigned_node_id,omitempty"`
	// LeaseUntil 為子節點持有此任務的租約截止時間（UTC 毫秒；0 = 本機或未租用）。
	LeaseUntil  int64  `json:"lease_until,omitempty"`
	Error       string `json:"error"`
	ErrorCode   string `json:"error_code,omitempty"`
	Attempts         int    `json:"attempts"`
	CreatedAt        int64  `json:"created_at"`
	StartedAt        int64  `json:"started_at"`
	CompletedAt      int64  `json:"completed_at"`
}

// Item 為任務項目（恢復最小單位）。
type Item struct {
	ID        int64  `json:"id"`
	TaskID    int64  `json:"task_id"`
	PeerType  string `json:"peer_type"`
	PeerID    int64  `json:"peer_id"`
	MessageID int64  `json:"message_id"`
	MediaType string `json:"media_type"`
	FileName  string `json:"file_name"`
	FileSize  int64  `json:"file_size"`
	MimeType  string `json:"mime_type"`
	MediaKey  string `json:"media_key"`
	// SourceURL 為非 Telegram 來源的下載位址（Telegraph 圖片）；
	// Telegram 媒體項目為空字串。
	SourceURL      string     `json:"source_url,omitempty"`
	Status         ItemStatus `json:"status"`
	SkipReason     string     `json:"skip_reason"`
	LocalPath      string     `json:"local_path"`
	PartOffset     int64      `json:"part_offset"`
	ArchiveFormat  string     `json:"archive_format"`
	FormatMismatch bool       `json:"format_mismatch"`
	ExtractedDir   string     `json:"extracted_dir"`
	ContentHash    string     `json:"content_hash"`
	// Attempts 為「重試次數」：僅在 Retry 重排項目時遞增，
	// 不代表下載進度更新次數（後者可能高達數十次，沒有可讀語意）。
	Attempts     int    `json:"attempts"`
	Error        string `json:"error"`
	ErrorCode    string `json:"error_code,omitempty"`
	MetadataJSON string `json:"metadata_json,omitempty"`
}

// fingerprint 計算任務指紋：type + peer + 排序後 message_ids + dest_name 的
// SHA-256。相同輸入視為重複；dest_name 不同（產物資料夾不同）視為不同任務。
func fingerprint(taskType TaskType, peer string, messageIDs []int64, destName string) string {
	ids := append([]int64(nil), messageIDs...)
	SortInt64s(ids)
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|dest=%s|", taskType, peer, len(ids), destName)
	for _, id := range ids {
		fmt.Fprintf(h, "%d,", id)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fingerprintGroups 計算混合 peer 任務的指紋：type + dest_name + 每組
// 「peer|count|排序後 ids」串接。組間按 PeerRef 排序（組順序不敏感）、
// 組內 ids 排序——相同 groups 任意輸入順序都得到同一指紋。與單 peer 的
// fingerprint 格式不同（groups=N 前綴區隔），兩種任務不會互相誤判重複。
func fingerprintGroups(taskType TaskType, groups []CreateGroup, destName string) string {
	sorted := append([]CreateGroup(nil), groups...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].PeerRef < sorted[j].PeerRef })
	h := sha256.New()
	fmt.Fprintf(h, "%s|groups=%d|dest=%s|", taskType, len(sorted), destName)
	for _, g := range sorted {
		ids := append([]int64(nil), g.MessageIDs...)
		SortInt64s(ids)
		fmt.Fprintf(h, "%s|%d|", g.PeerRef, len(ids))
		for _, id := range ids {
			fmt.Fprintf(h, "%d,", id)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SortInt64s 升冪排序 int64 切片。
func SortInt64s(v []int64) {
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
}

// CreateGroup 為混合來源的一組消息（同一 peer 下的 message_ids）。
// 「訊息 + 評論區」等場景在一個任務中混合多個 peer 的項目：
// task_items 每行記錄自己的 peer，Worker 依 item 的 peer 取媒體，
// 產物（下載與上傳）共用任務的 dest_name 資料夾。
type CreateGroup struct {
	PeerRef    string
	MessageIDs []int64
}

// CreateParams 為建立任務的輸入。
type CreateParams struct {
	Type       TaskType
	PeerRef    string // 如 channel:123；空 = 純上傳任務（M5）；Groups 非空時為任務級主 peer
	MessageIDs []int64
	// Groups 非空時以此為 items 來源（支援混合 peer），MessageIDs 忽略；
	// 空時以 PeerRef + MessageIDs 構成單一組（原行為）。
	Groups []CreateGroup
	Config Config
	Title  string
}

// Create 建立下載任務：從 messages 表複製選定消息到 task_items，
// 入隊時執行 media_key 身份去重（架構 §5.3 第一階段）。
// Groups 非空時支援混合 peer（如「訊息 + 評論區」）：每組 items 落各自的
// peer_type/peer_id，任務級 peer 取主 peer（第一組）供顯示。
func (s *Service) Create(ctx context.Context, p CreateParams) (*Task, error) {
	if p.Type == "" {
		return nil, fmt.Errorf("任務類型不可為空")
	}
	if p.PeerRef == "" {
		return nil, fmt.Errorf("任務缺少來源 peer_ref")
	}
	peerType, peerID, err := telegram.DecodePeerRef(p.PeerRef)
	if err != nil {
		return nil, err
	}

	// items 來源：Groups（混合 peer）優先；否則單一 PeerRef + MessageIDs
	groups := p.Groups
	if len(groups) == 0 {
		if len(p.MessageIDs) == 0 {
			return nil, fmt.Errorf("任務至少需要一個 message_id")
		}
		groups = []CreateGroup{{PeerRef: p.PeerRef, MessageIDs: p.MessageIDs}}
	}
	totalItems := 0
	for _, g := range groups {
		if len(g.MessageIDs) == 0 {
			return nil, fmt.Errorf("任務群組 %s 缺少 message_id", g.PeerRef)
		}
		totalItems += len(g.MessageIDs)
	}

	var fp string
	if len(p.Groups) > 0 {
		fp = fingerprintGroups(p.Type, groups, p.Config.DestName)
	} else {
		// 單組沿用原指紋格式（與既有任務與 CLI 相容）
		fp = fingerprint(p.Type, p.PeerRef, p.MessageIDs, p.Config.DestName)
	}
	now := time.Now().UnixMilli()
	cfgJSON, err := json.Marshal(p.Config)
	if err != nil {
		return nil, fmt.Errorf("序列化任務配置失敗: %w", err)
	}
	title := p.Title
	if title == "" {
		title = fmt.Sprintf("%s %s（%d 條消息）", p.Type, p.PeerRef, totalItems)
	}

	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		// 指紋唯一約束由 schema 強制；衝突即重複任務
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, peer_type, peer_id, title, status, phase, config, fingerprint, total_items, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'pending', '', ?, ?, ?, ?, ?)`,
			string(p.Type), string(peerType), peerID, title, string(cfgJSON), fp, totalItems, now, now)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.fingerprint") ||
				strings.Contains(err.Error(), "idx_tasks_fingerprint") {
				return ErrDuplicate
			}
			return err
		}
		taskID, err = res.LastInsertId()
		if err != nil {
			return err
		}

		// 從 messages 表複製選定消息 → task_items（各組用各自的 peer）；
		// 同時做 media_key 身份去重
		queryMsg, err := tx.PrepareContext(ctx, `SELECT media_type, file_name, file_size, mime_type, media_key
			FROM messages WHERE peer_type = ? AND peer_id = ? AND message_id = ?`)
		if err != nil {
			return err
		}
		defer queryMsg.Close()

		insertItem, err := tx.PrepareContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type, media_key,
			 status, skip_reason, local_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer insertItem.Close()

		for _, g := range groups {
			gType, gID, err := telegram.DecodePeerRef(g.PeerRef)
			if err != nil {
				return err
			}
			for _, mid := range g.MessageIDs {
				var (
					mediaType, fileName, mimeType, mediaKey sql.NullString
					fileSize                                sql.NullInt64
				)
				err := queryMsg.QueryRowContext(ctx, string(gType), gID, mid).
					Scan(&mediaType, &fileName, &fileSize, &mimeType, &mediaKey)
				if errors.Is(err, sql.ErrNoRows) {
					// 掃描結果中不存在：可能是過濾後被捨棄的消息
					return fmt.Errorf("消息 %s#%d 不在掃描結果中（請先執行 scan）", g.PeerRef, mid)
				}
				if err != nil {
					return err
				}

				// 身份級去重：media_key 已登記且本地檔案有效 → 處理依任務語意：
				//   上傳任務（auto_upload）→ 保持 pending（下載階段標 downloaded 供上傳）
				//   純下載任務 → skipped(duplicate)（避免重複下載）
				status := ItemPending
				skipReason := ""
				// 僅當「純下載、無 dest_name、非強制解壓」且磁碟上確實存在該檔時，才在入隊階段直接去重跳過；
				// auto_upload / dest_name / archive(extract) 須保留 pending，交由 downloadItem 執行複製、解壓或上傳。
				canEnqueueSkip := !p.Config.AutoUpload && strings.TrimSpace(p.Config.DestName) == "" && !(p.Type == TypeArchive && p.Config.Extract)
				if canEnqueueSkip && mediaKey.Valid && mediaKey.String != "" {
					var localPath sql.NullString
					if err := tx.QueryRowContext(ctx,
						"SELECT local_path FROM files WHERE media_key = ?", mediaKey.String,
					).Scan(&localPath); err == nil && localPath.Valid && localPath.String != "" {
						if st, statErr := os.Stat(localPath.String); statErr == nil && st.Mode().IsRegular() {
							status = ItemSkipped
							skipReason = "duplicate"
							// 引用既有檔案：ref_count+1（檔案歸零清理策略依據）
							if _, err := tx.ExecContext(ctx,
								"UPDATE files SET ref_count = ref_count + 1, updated_at = ? WHERE media_key = ?",
								now, mediaKey.String); err != nil {
								return err
							}
						}
					}
				}

				if _, err := insertItem.ExecContext(ctx,
					taskID, string(gType), gID, mid,
					mediaType, fileName, fileSize, mimeType, mediaKey,
					string(status), skipReason, "", now, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// ── Telegraph 圖片下載 ──

// TelegraphImage 為待下載的圖片；FileName 空時由 URL 推導。
type TelegraphImage struct {
	URL      string
	FileName string
}

// CreateTelegraphParams 為建立 Telegraph 圖片下載任務的輸入。
type CreateTelegraphParams struct {
	PagePath string
	PageURL  string
	Title    string
	Images   []TelegraphImage
	Config   Config
}

// CreateTelegraph 建立 telegra.ph 圖片下載任務。
//
// 來源不是 Telegram 媒體：items 直接寫入 task_items（message_id = 圖片序號，
// source_url = 圖片位址），之後與其他任務共用同一套狀態機、上傳階段與本地
// 檔案管理。資料夾名必填——本機產物落 <files_dir>/<名稱>/，上傳時在目標下
// 建立同名資料夾，避免圖片散落到雲端根目錄。
func (s *Service) CreateTelegraph(ctx context.Context, p CreateTelegraphParams) (*Task, error) {
	if strings.TrimSpace(p.PagePath) == "" {
		return nil, fmt.Errorf("缺少 Telegraph 頁面路徑")
	}
	if len(p.Images) == 0 {
		return nil, ErrNoItems
	}
	dest := strings.TrimSpace(p.Config.DestName)
	if dest == "" {
		return nil, fmt.Errorf("請指定保存資料夾名（本機與雲端使用同一個資料夾）")
	}
	p.Config.DestName = dest

	fp := fingerprint(TypeTelegraph, "telegraph:"+p.PagePath, []int64{int64(len(p.Images))}, dest)
	cfgJSON, err := json.Marshal(p.Config)
	if err != nil {
		return nil, fmt.Errorf("序列化任務配置失敗: %w", err)
	}
	title := "Telegraph " + p.PagePath
	if t := strings.TrimSpace(p.Title); t != "" {
		title = "Telegraph：" + t
	}

	now := time.Now().UnixMilli()
	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, peer_type, peer_id, title, status, phase, config, fingerprint, total_items, created_at, updated_at)
			VALUES (?, 'telegraph', 0, ?, 'pending', '', ?, ?, ?, ?, ?)`,
			string(TypeTelegraph), title, string(cfgJSON), fp, len(p.Images), now, now)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.fingerprint") ||
				strings.Contains(err.Error(), "idx_tasks_fingerprint") {
				return ErrDuplicate
			}
			return err
		}
		taskID, err = res.LastInsertId()
		if err != nil {
			return err
		}

		stmt, err := tx.PrepareContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type,
			 media_key, source_url, status, skip_reason, local_path, created_at, updated_at)
			VALUES (?, 'telegraph', 0, ?, 'photo', ?, 0, ?, ?, ?, 'pending', '', '', ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for i, img := range p.Images {
			name := strings.TrimSpace(img.FileName)
			if name == "" {
				name = telegraph.FileNameFromURL(img.URL)
			}
			// 序號前綴保留頁面內的出現順序（Telegraph 檔名多為雜湊，沒有順序資訊）
			name = fmt.Sprintf("%03d-%s", i+1, name)
			if _, err := stmt.ExecContext(ctx, taskID, int64(i+1), name,
				telegraph.MimeType(name), telegraphMediaKey(img.URL), img.URL, now, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// telegraphMediaKey 由圖片 URL 產生身份鍵（files.media_key 唯一索引）。
func telegraphMediaKey(u string) string {
	sum := sha256.Sum256([]byte(u))
	return "telegraph:" + hex.EncodeToString(sum[:12])
}

// Get 讀取任務（含聚合統計）；不存在回傳 ErrNotFound。
func (s *Service) Get(ctx context.Context, id int64) (*Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, type, COALESCE(peer_type,''), COALESCE(peer_id,0), title, status, COALESCE(phase,''),
		config, COALESCE(fingerprint,''),
		total_items, done_items, failed_items, total_bytes, done_bytes,
		COALESCE(account_id,0), COALESCE(assigned_node_id,''), COALESCE(lease_until,0),
		COALESCE(error,''), COALESCE(error_code,''), attempts, created_at, COALESCE(started_at,0), COALESCE(completed_at,0)
		FROM tasks WHERE id = ?`, id)

	var (
		t         Task
		typeStr   string
		statusStr string
		cfgJSON   string
		err       error
	)
	err = row.Scan(&t.ID, &typeStr, &t.PeerType, &t.PeerID, &t.Title, &statusStr, &t.Phase,
		&cfgJSON, &t.Fingerprint,
		&t.TotalItems, &t.DoneItems, &t.FailedItems, &t.TotalBytes, &t.DoneBytes,
		&t.AccountID, &t.AssignedNodeID, &t.LeaseUntil,
		&t.Error, &t.ErrorCode, &t.Attempts, &t.CreatedAt, &t.StartedAt, &t.CompletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("讀取任務失敗: %w", err)
	}
	t.Type = TaskType(typeStr)
	t.Status = Status(statusStr)
	if t.Error != "" && t.ErrorCode == "" {
		t.ErrorCode = string(errcode.ClassifyMessage(t.Error, t.Phase))
	}
	_ = json.Unmarshal([]byte(cfgJSON), &t.Config)
	t.UploadedItems, t.UploadTotalItems = s.uploadCounters(ctx, t.ID)
	return &t, nil
}

// List 查詢任務列表；status/type 過濾（空 = 全部）。
// status 除精準狀態值外，亦支援前端分組別名：
//   - "active" / "running"：pending / scanning / downloading / extracting / uploading
//   - "done"：completed / cancelled
func (s *Service) List(ctx context.Context, status, taskType string) ([]Task, error) {
	var (
		where []string
		args  []any
	)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "":
	case "active", "running":
		where = append(where, "status IN ('pending','scanning','downloading','extracting','uploading')")
	case "done":
		where = append(where, "status IN ('completed','cancelled')")
	default:
		where = append(where, "status = ?")
		args = append(args, strings.TrimSpace(status))
	}
	if tt := strings.TrimSpace(taskType); tt != "" {
		where = append(where, "type = ?")
		args = append(args, tt)
	}
	q := `SELECT
		id, type, COALESCE(peer_type,''), COALESCE(peer_id,0), title, status, COALESCE(phase,''),
		total_items, done_items, failed_items, total_bytes, done_bytes,
		COALESCE(account_id,0), COALESCE(assigned_node_id,''), COALESCE(lease_until,0),
		COALESCE(error,''), COALESCE(error_code,''), attempts, created_at, COALESCE(started_at,0), COALESCE(completed_at,0)
		FROM tasks`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("查詢任務列表失敗: %w", err)
	}
	defer rows.Close()

	var result []Task
	for rows.Next() {
		var (
			t         Task
			typeStr   string
			statusStr string
		)
		if err := rows.Scan(&t.ID, &typeStr, &t.PeerType, &t.PeerID, &t.Title, &statusStr, &t.Phase,
			&t.TotalItems, &t.DoneItems, &t.FailedItems, &t.TotalBytes, &t.DoneBytes,
			&t.AccountID, &t.AssignedNodeID, &t.LeaseUntil,
			&t.Error, &t.ErrorCode, &t.Attempts, &t.CreatedAt, &t.StartedAt, &t.CompletedAt); err != nil {
			return nil, err
		}
		t.Type = TaskType(typeStr)
		t.Status = Status(statusStr)
		if t.Error != "" && t.ErrorCode == "" {
			t.ErrorCode = string(errcode.ClassifyMessage(t.Error, t.Phase))
		}
		result = append(result, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 單連線資料庫：先關閉結果集再查 uploads 統計，避免等待連線。
	_ = rows.Close()

	ids := make([]int64, 0, len(result))
	for _, t := range result {
		ids = append(ids, t.ID)
	}
	counters := s.uploadCountersBatch(ctx, ids)
	for i := range result {
		if c, ok := counters[result[i].ID]; ok {
			result[i].UploadedItems, result[i].UploadTotalItems = c[0], c[1]
		}
	}
	return result, nil
}

// Items 查詢任務項目；status 過濾（空 = 全部）。
func (s *Service) Items(ctx context.Context, taskID int64, status string) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT
		id, task_id, peer_type, peer_id, message_id,
		COALESCE(media_type,''), COALESCE(file_name,''), COALESCE(file_size,0), COALESCE(mime_type,''), COALESCE(media_key,''),
		COALESCE(source_url,''),
		status, COALESCE(skip_reason,''), COALESCE(local_path,''), COALESCE(part_offset,0),
		COALESCE(archive_format,''), format_mismatch, COALESCE(extracted_dir,''), COALESCE(content_hash,''),
		attempts, COALESCE(error,''), COALESCE(error_code,''), COALESCE(metadata_json,'')
		FROM task_items WHERE task_id = ? AND (? = '' OR status = ?)
		ORDER BY CASE WHEN peer_type = 'extracted' THEN peer_id ELSE id END,
		         CASE WHEN peer_type = 'extracted' THEN 1 ELSE 0 END,
		         message_id, id`, taskID, status, status)
	if err != nil {
		return nil, fmt.Errorf("查詢任務項目失敗: %w", err)
	}
	defer rows.Close()

	var result []Item
	for rows.Next() {
		var (
			it       Item
			itStatus string
		)
		if err := rows.Scan(&it.ID, &it.TaskID, &it.PeerType, &it.PeerID, &it.MessageID,
			&it.MediaType, &it.FileName, &it.FileSize, &it.MimeType, &it.MediaKey,
			&it.SourceURL,
			&itStatus, &it.SkipReason, &it.LocalPath, &it.PartOffset,
			&it.ArchiveFormat, &it.FormatMismatch, &it.ExtractedDir, &it.ContentHash,
			&it.Attempts, &it.Error, &it.ErrorCode, &it.MetadataJSON); err != nil {
			return nil, err
		}
		it.Status = ItemStatus(itStatus)
		if it.Error != "" && it.ErrorCode == "" {
			it.ErrorCode = string(errcode.ClassifyMessage(it.Error, domainOfItemStatus(it.Status)))
		}
		result = append(result, it)
	}
	return result, rows.Err()
}

// domainOfItemStatus 依項目狀態推斷錯誤分類領域提示（供自動歸類精準命中階段錯誤碼）。
func domainOfItemStatus(st ItemStatus) string {
	switch st {
	case ItemFailedEX, ItemExtracting:
		return "extract"
	case ItemFailedUP, ItemUploading:
		return "upload"
	default:
		return "download"
	}
}

// ItemStatus 重載式更新單一項目狀態與相關欄位（worker 執行路徑）。
type ItemUpdate struct {
	Status        ItemStatus
	SkipReason    string
	LocalPath     string
	PartOffset    int64
	HasPartOffset bool
	ExtractedDir  string
	ContentHash   string
	Error         string
	ErrorCode     string
}

// UpdateItem 更新項目狀態與欄位（含部分更新語意：零值欄位不覆寫既有值）。
func (s *Service) UpdateItem(ctx context.Context, itemID int64, u ItemUpdate) error {
	now := time.Now().UnixMilli()
	ec := strings.TrimSpace(u.ErrorCode)
	if u.Error == "" {
		ec = ""
	} else if ec == "" {
		ec = string(errcode.ClassifyMessage(u.Error, domainOfItemStatus(u.Status)))
	}
	_, err := s.db.ExecContext(ctx, `UPDATE task_items SET
		status = ?,
		skip_reason = CASE WHEN ? <> '' THEN ? ELSE skip_reason END,
		local_path = CASE WHEN ? <> '' THEN ? ELSE local_path END,
		part_offset = CASE WHEN ? THEN ? ELSE part_offset END,
		extracted_dir = CASE WHEN ? <> '' THEN ? ELSE extracted_dir END,
		content_hash = CASE WHEN ? <> '' THEN ? ELSE content_hash END,
		error = ?,
		error_code = ?,
		updated_at = ?
		WHERE id = ?`,
		string(u.Status),
		u.SkipReason, u.SkipReason,
		u.LocalPath, u.LocalPath,
		u.HasPartOffset, u.PartOffset,
		u.ExtractedDir, u.ExtractedDir,
		u.ContentHash, u.ContentHash,
		u.Error, ec, now, itemID)
	if err != nil {
		return fmt.Errorf("更新任務項目失敗: %w", err)
	}
	return nil
}

// Transition 將任務轉移到新狀態（唯一合法路徑：內部經 CanTransition 驗證）。
// 非 pending 起點時自動填 started_at；終態時填 completed_at。
//
// 併發語意：以 `WHERE status = 讀到的舊狀態` 做樂觀鎖（CAS）。狀態變更
// （Pause / Cancel / Worker 階段轉移 / Resume）可能同時發生；若期間狀態
// 已被他人改變，重讀後重新驗證合法轉移，絕不讓過期判斷覆寫新狀態。
func (s *Service) Transition(ctx context.Context, id int64, to Status, errMsg string) error {
	return s.transition(ctx, id, "", to, errMsg)
}

// transition 為狀態轉移內部實作。onlyFrom 非空時要求目前狀態必須等於該值：
// cancelled→pending 對 Retry 合法，但 Resume 不可藉此把已取消任務復活。
func (s *Service) transition(ctx context.Context, id int64, onlyFrom Status, to Status, errMsg string) error {
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		t, err := s.Get(ctx, id)
		if err != nil {
			return err
		}
		if onlyFrom != "" && t.Status != onlyFrom {
			return fmt.Errorf("%w: 當前狀態為 %s，無法轉移至 %s（要求 %s）",
				ErrInvalidTransition, t.Status, to, onlyFrom)
		}
		if err := CanTransition(t.Status, to); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidTransition, err)
		}

		now := time.Now().UnixMilli()
		var (
			startedAt = t.StartedAt
			completed int64
		)
		if startedAt == 0 && to.Active() {
			startedAt = now
		}
		if to == StatusCompleted || to == StatusFailed || to == StatusCancelled {
			completed = now
		}

		// phase 語意（架構 §5.2）：暫停/失敗時保留「暫停/失敗前的階段」作為恢復依據；
		// 進入新活動階段或 PENDING 時則重算為該階段（或清空）
		phase := PhaseOfStatus(to)
		if to == StatusPaused || to == StatusFailed {
			phase = PhaseOfStatus(t.Status)
		}

		// 計算任務級標準錯誤碼：若為失敗匯總訊息，優先繼承第一個失敗項目的精準錯誤碼（如密碼錯／限流／代理異常），
		// 方便外部自動化直接依據任務層級 error_code 決策斷點續傳或處置動作。
		errCode := ""
		if errMsg != "" {
			c := errcode.ClassifyMessage(errMsg, phase)
			if to == StatusFailed && (c == errcode.TaskPartialFailed || c == errcode.SysInternal) {
				if root := s.firstFailedItemErrorCode(ctx, id); root != "" {
					c = root
				}
			}
			errCode = string(c)
		}

		clearErr := to == StatusCompleted
		res, err := s.db.ExecContext(ctx, `UPDATE tasks SET
			status = ?, phase = ?,
			error = CASE WHEN ? THEN '' WHEN ? <> '' THEN ? ELSE error END,
			error_code = CASE WHEN ? THEN '' WHEN ? <> '' THEN ? ELSE error_code END,
			started_at = ?, completed_at = CASE WHEN ? > 0 THEN ? ELSE completed_at END,
			updated_at = ?
			WHERE id = ? AND status = ?`,
			string(to), phase,
			clearErr, errMsg, errMsg,
			clearErr, errCode, errCode,
			startedAt, completed, completed, now,
			id, string(t.Status))
		if err != nil {
			return fmt.Errorf("更新任務狀態失敗: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("更新任務狀態失敗: %w", err)
		}
		if n == 0 {
			continue // 狀態在此期間已被其他操作改變：重讀後再驗證
		}

		// 狀態變化寫入事件流（SSE / 日誌頁共用；架構 §5.6 events 表）
		s.recordEvent(ctx, id, to, errMsg, errCode)
		if s.transitionHook != nil && (to == StatusCompleted || to == StatusFailed || to == StatusPaused) {
			if latest, gerr := s.Get(context.WithoutCancel(ctx), id); gerr == nil {
				s.transitionHook(latest, to, errMsg)
			}
		}
		return nil
	}
	return fmt.Errorf("%w: 任務 %d 狀態被其他操作頻繁變更", ErrInvalidTransition, id)
}

// firstFailedItemErrorCode 查詢該任務第一個失敗項目（或失敗上傳）的標準錯誤碼，供任務層級繼承根因。
func (s *Service) firstFailedItemErrorCode(ctx context.Context, taskID int64) errcode.Code {
	var code, msg, st string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(error_code,''), COALESCE(error,''), status
		FROM task_items
		WHERE task_id = ? AND (status LIKE 'failed_%' OR COALESCE(error,'') <> '')
		ORDER BY id ASC LIMIT 1`, taskID).Scan(&code, &msg, &st)
	if err == nil {
		if code != "" && errcode.IsValid(errcode.Code(code)) {
			return errcode.Code(code)
		}
		if msg != "" {
			return errcode.ClassifyMessage(msg, domainOfItemStatus(ItemStatus(st)))
		}
	}
	var upCode, upMsg string
	if uerr := s.db.QueryRowContext(ctx, `SELECT COALESCE(error_code,''), COALESCE(error,'')
		FROM uploads WHERE task_id = ? AND status = 'failed' ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&upCode, &upMsg); uerr == nil {
		if upCode != "" && errcode.IsValid(errcode.Code(upCode)) {
			return errcode.Code(upCode)
		}
		if upMsg != "" {
			return errcode.ClassifyMessage(upMsg, "upload")
		}
	}
	return ""
}

// recordEvent 寫入任務狀態變化事件；事件寫入失敗不影響狀態轉移本身。
func (s *Service) recordEvent(ctx context.Context, taskID int64, to Status, errMsg, errCode string) {
	level := "info"
	data := map[string]any{"status": string(to)}
	if errMsg != "" {
		level = "error"
		data["error"] = errMsg
		code := errcode.Code(strings.TrimSpace(errCode))
		if !errcode.IsValid(code) {
			code = errcode.ClassifyMessage(errMsg, PhaseOfStatus(to))
		}
		meta := errcode.MetaOf(code)
		data["error_code"] = string(meta.Code)
		data["retryable"] = meta.Retryable
		data["resume_action"] = string(meta.ResumeAction)
	}
	b, _ := json.Marshal(data)
	payload := string(b)
	_, err := s.db.ExecContext(ctx, `INSERT INTO events (ts, level, task_id, type, payload)
		VALUES (?, ?, ?, 'task_status', ?)`,
		time.Now().UnixMilli(), level, taskID, payload)
	if err != nil {
		// 事件記錄失敗僅影響可觀測性；輸出 stderr 供診斷
		fmt.Fprintf(os.Stderr, "tasks: 事件記錄失敗 task=%d: %v\n", taskID, err)
	}
}

// Claim 原子領取 PENDING 任務：依規則 R2 推斷起始階段並直接轉移該狀態。
// 以 `WHERE status='pending'` 的影響行數保證多 Worker 競爭下僅一方領取成功；
// 起始階段為 COMPLETED（全部到位）時同樣原子轉移至終態。
// 回傳 (起始階段, 是否領取成功)。
func (s *Service) Claim(ctx context.Context, id int64) (Status, bool, error) {
	// 純上傳任務：直接 UPLOADING（產物已在手）
	var taskType string
	if err := s.db.QueryRowContext(ctx, "SELECT type FROM tasks WHERE id = ?", id).Scan(&taskType); err == nil && taskType == string(TypeUpload) {
		now := time.Now().UnixMilli()
		res, err := s.db.ExecContext(ctx, `UPDATE tasks SET
			status = 'uploading', phase = 'uploading',
			started_at = COALESCE(NULLIF(started_at, 0), ?), updated_at = ?
			WHERE id = ? AND status = 'pending' AND COALESCE(assigned_node_id,'') = ''`,
			now, now, id)
		if err != nil {
			return "", false, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			s.recordEvent(ctx, id, StatusUploading, "", "")
			return StatusUploading, true, nil
		}
		return "", false, nil
	}

	start, err := s.InferStartStatus(ctx, id)
	if err != nil {
		return "", false, err
	}
	now := time.Now().UnixMilli()
	phase := PhaseOfStatus(start)
	if start == StatusCompleted {
		phase = ""
	}
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET
		status = ?, phase = ?, started_at = COALESCE(NULLIF(started_at, 0), ?),
		completed_at = CASE WHEN ? = 'completed' THEN ? ELSE completed_at END,
		updated_at = ?
		WHERE id = ? AND status = 'pending' AND COALESCE(assigned_node_id,'') = ''`,
		string(start), phase, now, string(start), now, now, id)
	if err != nil {
		return "", false, fmt.Errorf("領取任務失敗: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", false, err
	}
	if n == 1 {
		s.recordEvent(ctx, id, start, "", "")
	}
	return start, n == 1, nil
}

// Pause 暫停任務（僅活動狀態允許）；phase 保留暫停前階段，並立即中斷在途 Worker。
func (s *Service) Pause(ctx context.Context, id int64) error {
	if err := s.Transition(ctx, id, StatusPaused, ""); err != nil {
		return err
	}
	s.cancelActive(id)
	return nil
}

// Resume 恢復暫停中的任務。
//
// 關鍵：必須回到 PENDING，而非直接轉回 phase 對應的活動狀態。Scheduler 與
// Claim 只處理 PENDING；若直接顯示為 downloading/uploading，不會有任何 worker
// 被分派，任務會永久卡住（CLI 的 resume --run 亦會因 Claim 失敗而空轉）。
// 回到 PENDING 後由 Claim → InferStartStatus 依 task_items 的實際位置重新推斷
// 該從下載 / 解壓 / 上傳哪個階段接手。
func (s *Service) Resume(ctx context.Context, id int64) error {
	t, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if t.Status != StatusPaused {
		return fmt.Errorf("%w: 僅暫停中的任務可恢復（當前 %s）", ErrInvalidTransition, t.Status)
	}
	// 若曾派發給子節點，必須清空 assigned_node_id / lease_until 才能重新被調度領取；
	// 當 keep_local=true 且原屬特定子節點時，自動 pin 回原節點避免產物散落不同機器。
	cfg := t.Config
	if t.AssignedNodeID != "" && cfg.KeepLocal {
		cfg.NodePolicy = NodePolicyPin
		cfg.TargetNodeID = t.AssignedNodeID
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET
		status = 'pending', phase = '', error = '', error_code = '', config = ?,
		assigned_node_id = '', lease_until = 0, updated_at = ?
		WHERE id = ? AND status = 'paused'`, string(cfgJSON), now, id)
	if err != nil {
		return fmt.Errorf("恢復任務失敗: %w", err)
	}
	if n, nerr := res.RowsAffected(); nerr != nil {
		return nerr
	} else if n != 1 {
		return fmt.Errorf("%w: 任務狀態已變更，無法恢復", ErrInvalidTransition)
	}
	s.recordEvent(ctx, id, StatusPending, "", "")
	return nil
}

// Cancel 取消任務（活動或暫停狀態允許），並立即中斷在途 Worker。
func (s *Service) Cancel(ctx context.Context, id int64) error {
	if err := s.Transition(ctx, id, StatusCancelled, ""); err != nil {
		return err
	}
	s.cancelActive(id)
	return nil
}

// EncryptManualPasswords 將使用者手動輸入的解壓密碼清單去重後以 masterKey 加密，
// 確保 SQLite tasks.config 絕不落明文密碼。
func EncryptManualPasswords(key [crypt.KeySize]byte, raw []string) (enc string, count int, err error) {
	seen := make(map[string]bool, len(raw))
	cleaned := make([]string, 0, len(raw))
	for _, s := range raw {
		p := strings.TrimSpace(s)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		return "", 0, nil
	}
	b, err := json.Marshal(cleaned)
	if err != nil {
		return "", 0, err
	}
	enc, err = crypt.EncryptBase64(key, b)
	if err != nil {
		return "", 0, err
	}
	return enc, len(cleaned), nil
}

// DecryptManualPasswords 解密任務配置中的手動輸入密碼清單。
func DecryptManualPasswords(key [crypt.KeySize]byte, enc string) ([]string, error) {
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return nil, nil
	}
	plain, err := crypt.DecryptBase64(key, enc)
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RetryOptions 控制重試任務時是否一併更新解壓密碼配置（例如已下載完成但密碼錯誤時直接換密碼重試解壓）。
type RetryOptions struct {
	UpdatePasswords     bool
	PasswordMode        string
	PasswordIDs         []int64
	ManualPasswordsEnc  string
	ManualPasswordCount int
}

// Retry 重試失敗/取消的任務（維持既有配置）。
func (s *Service) Retry(ctx context.Context, id int64) error {
	return s.RetryWithOptions(ctx, id, RetryOptions{})
}

// RetryWithOptions 重試失敗/取消的任務，可選擇在重試前更新解壓密碼設定。
//
// 規則 R1（架構 v1.1 §6.5）：僅將 failed_dl/failed_ex/failed_up 與
// crash 殘留的 downloading/extracting/uploading 項目重排為該階段的
// 執行起點；downloaded/extracted/done/skipped 一律保留，絕不重做。
//
// 例外：舊版把「密碼候選耗盡」標為 skipped 且任務誤判 completed 的資料，
// 允許對含有該項目的 completed 任務執行 Retry（該項目重排回 downloaded
// 重新解壓）。
func (s *Service) RetryWithOptions(ctx context.Context, id int64, opt RetryOptions) error {
	t, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	retryableCompleted := false
	switch t.Status {
	case StatusFailed, StatusCancelled:
	case StatusCompleted:
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_items
			WHERE task_id = ?
			  AND (status = 'failed_ex' OR (status = 'skipped' AND skip_reason = 'password_candidates_exhausted'))`,
			id).Scan(&n); err != nil {
			return fmt.Errorf("查詢可重試解壓項目失敗: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("%w: 僅失敗或已取消的任務可重試（當前 %s）", ErrInvalidTransition, t.Status)
		}
		retryableCompleted = true
	default:
		return fmt.Errorf("%w: 僅失敗或已取消的任務可重試（當前 %s）", ErrInvalidTransition, t.Status)
	}

	// 任務整體重試要清除「只重試單一項目」的標記，恢復為重跑所有失敗項。
	cfg := t.Config
	cfg.RetryItemID = 0
	if opt.UpdatePasswords {
		cfg.PasswordMode = opt.PasswordMode
		cfg.PasswordIDs = opt.PasswordIDs
		cfg.ManualPasswordsEnc = opt.ManualPasswordsEnc
		cfg.ManualPasswordCount = opt.ManualPasswordCount
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	taskStatusCond := "status IN ('failed','cancelled')"
	if retryableCompleted {
		taskStatusCond = "status = 'completed'"
	}
	now := time.Now().UnixMilli()
	err = s.db.WithTx(func(tx *sql.Tx) error {
		// R1：重排失敗與 crash 殘留項目；已到位項目不動
		_, err := tx.ExecContext(ctx, `UPDATE task_items SET
			status = CASE
				WHEN status IN ('failed_dl','downloading') THEN 'pending'
				WHEN status = 'failed_ex' THEN 'extracting'
				WHEN status = 'failed_up' THEN 'uploading'
				WHEN status = 'extracting' THEN 'extracting'  -- crash 殘留：重解壓
				WHEN status = 'uploading' THEN 'uploading'    -- crash 殘留：重上傳
				WHEN status = 'skipped' AND skip_reason = 'password_candidates_exhausted' THEN 'downloaded'
				WHEN status = 'skipped' AND skip_reason IN ('duplicate','duplicate_content') THEN 'pending'
				ELSE status
			END,
			skip_reason = CASE
				WHEN status = 'skipped' AND skip_reason IN ('duplicate','duplicate_content','password_candidates_exhausted') THEN ''
				ELSE skip_reason
			END,
			attempts = attempts + 1,
			error = '',
			error_code = '',
			updated_at = ?
			WHERE task_id = ?
			  AND (status IN ('failed_dl','failed_ex','failed_up','downloading','extracting','uploading')
			       OR (status = 'skipped' AND skip_reason IN ('duplicate','duplicate_content','password_candidates_exhausted')))`,
			now, id)
		if err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, `UPDATE tasks SET
			status = 'pending', phase = '', error = '', error_code = '', config = ?,
			assigned_node_id = '', lease_until = 0,
			attempts = attempts + 1, updated_at = ?
			WHERE id = ? AND `+taskStatusCond, string(cfgJSON), now, id)
		if err != nil {
			return err
		}
		if n, nerr := res.RowsAffected(); nerr != nil {
			return nerr
		} else if n != 1 {
			return fmt.Errorf("%w: 任務狀態已變更，無法重試", ErrInvalidTransition)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("重試任務失敗: %w", err)
	}
	return nil
}

// RetryUploadItem 只重試指定上傳記錄所屬的單一項目。
//
// 與 Retry 不同：不重排任務內其他 failed_up 項目、不累加任務 attempts，
// 並在 task.config 上記下 retry_item_id，讓 Worker 的上傳階段只處理該項目。
func (s *Service) RetryUploadItem(ctx context.Context, uploadID int64) error {
	var taskID, itemID int64
	var uploadStatus string
	err := s.db.QueryRowContext(ctx,
		"SELECT task_id, COALESCE(task_item_id,0), status FROM uploads WHERE id = ?", uploadID).
		Scan(&taskID, &itemID, &uploadStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if uploadStatus != "failed" {
		return fmt.Errorf("%w: 僅失敗的上傳記錄可重試（當前 %s）", ErrInvalidTransition, uploadStatus)
	}
	if itemID <= 0 {
		return fmt.Errorf("上傳記錄 #%d 缺少 task_item_id，無法單項重試", uploadID)
	}
	t, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if t.Status != StatusFailed && t.Status != StatusCancelled {
		return fmt.Errorf("%w: 僅失敗或已取消的任務可重試上傳（當前 %s）", ErrInvalidTransition, t.Status)
	}

	cfg := t.Config
	cfg.RetryItemID = itemID
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	return s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"UPDATE task_items SET status = 'uploading', error = '', error_code = '', updated_at = ? WHERE id = ? AND task_id = ?",
			now, itemID, taskID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotFound
		}
		res, err = tx.ExecContext(ctx,
			"UPDATE tasks SET status = 'pending', phase = '', error = '', error_code = '', config = ?, assigned_node_id = '', lease_until = 0, updated_at = ? WHERE id = ? AND status IN ('failed','cancelled')",
			string(cfgJSON), now, taskID)
		if err != nil {
			return err
		}
		if n, nerr := res.RowsAffected(); nerr != nil {
			return nerr
		} else if n != 1 {
			return fmt.Errorf("%w: 任務狀態已變更，無法重試上傳", ErrInvalidTransition)
		}
		return nil
	})
}

// SetAccount 記錄任務的下載賬號（多賬號分流：RunTask 選定後回填）。
func (s *Service) SetAccount(ctx context.Context, taskID, accountID int64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE tasks SET account_id = ?, updated_at = ? WHERE id = ?",
		accountID, time.Now().UnixMilli(), taskID)
	if err != nil {
		return fmt.Errorf("記錄任務賬號失敗: %w", err)
	}
	return nil
}

// RefreshCounters 依 task_items 現況重算任務聚合統計（total/done/failed/bytes）。
// 已展開為獨立上傳子項目的父壓縮包（skip_reason = 'extracted_expanded'）不計入總數與位元組；
// 當任務已存在展開子項目時，亦一併排除分卷續卷（skip_reason = 'multipart_secondary'），
// 避免原始分卷本體與解壓子檔被重複計算造成容量灌水。
func (s *Service) RefreshCounters(ctx context.Context, id int64) error {
	var hasExpanded int
	_ = s.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM task_items WHERE task_id = ? AND skip_reason = ?)",
		id, SkipReasonExtractedExpanded).Scan(&hasExpanded)

	var (
		excludeFilter string
		args          []any
	)
	if hasExpanded != 0 {
		excludeFilter = "COALESCE(skip_reason,'') NOT IN (?, ?)"
		args = []any{
			id, SkipReasonExtractedExpanded, SkipReasonMultipartSecondary,
			id, SkipReasonExtractedExpanded, SkipReasonMultipartSecondary,
			id, SkipReasonExtractedExpanded, SkipReasonMultipartSecondary,
			id,
			id, SkipReasonExtractedExpanded, SkipReasonMultipartSecondary,
			id, SkipReasonExtractedExpanded, SkipReasonMultipartSecondary,
			time.Now().UnixMilli(), id,
		}
	} else {
		excludeFilter = "COALESCE(skip_reason,'') <> ?"
		args = []any{
			id, SkipReasonExtractedExpanded,
			id, SkipReasonExtractedExpanded,
			id, SkipReasonExtractedExpanded,
			id,
			id, SkipReasonExtractedExpanded,
			id, SkipReasonExtractedExpanded,
			time.Now().UnixMilli(), id,
		}
	}

	q := fmt.Sprintf(`UPDATE tasks SET
		total_items = CASE
			WHEN (SELECT COUNT(*) FROM task_items WHERE task_id = ? AND %s) > 0
			THEN (SELECT COUNT(*) FROM task_items WHERE task_id = ? AND %s)
			ELSE total_items
		END,
		done_items = (SELECT COUNT(*) FROM task_items WHERE task_id = ? AND %s AND status IN ('done','downloaded','extracted','skipped')),
		failed_items = (SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status LIKE 'failed_%%'),
		total_bytes = (SELECT COALESCE(SUM(file_size),0) FROM task_items WHERE task_id = ? AND %s),
		done_bytes = (SELECT COALESCE(SUM(CASE WHEN status IN ('done','downloaded','extracted','skipped') THEN file_size ELSE 0 END),0) FROM task_items WHERE task_id = ? AND %s),
		updated_at = ?
		WHERE id = ?`,
		excludeFilter, excludeFilter, excludeFilter, excludeFilter, excludeFilter)
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("更新任務統計失敗: %w", err)
	}
	return nil
}

// RecoverForRestart 程序重啟恢復（架構 §6.4）：
// 1. 僅恢復本機執行的活動狀態任務（COALESCE(assigned_node_id,'') = ''）→ PENDING；
//    已派發給遠端在線子節點的任務由租約與心跳管理，不因中控重啟而被誤殺。
// 2. 本機 crash 殘留的中途項目（downloading/extracting/uploading）→ 對應 failed_*。
func (s *Service) RecoverForRestart(ctx context.Context) (int, error) {
	now := time.Now().UnixMilli()
	err := s.db.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE task_items SET
			status = CASE
				WHEN status = 'downloading' THEN 'failed_dl'
				WHEN status = 'extracting' THEN 'failed_ex'
				WHEN status = 'uploading' THEN 'failed_up'
				ELSE status
			END,
			error = CASE
				WHEN status IN ('downloading','extracting','uploading') THEN 'recovered after restart'
				ELSE error
			END,
			error_code = CASE
				WHEN status IN ('downloading','extracting','uploading') THEN ?
				ELSE error_code
			END,
			updated_at = ?
			WHERE status IN ('downloading','extracting','uploading')
			  AND task_id IN (SELECT id FROM tasks WHERE COALESCE(assigned_node_id,'') = '')`,
			string(errcode.SysRestarted), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE uploads SET
			status = 'failed',
			error = 'recovered after restart',
			error_code = ?,
			updated_at = ?
			WHERE status = 'uploading'
			  AND task_id IN (SELECT id FROM tasks WHERE COALESCE(assigned_node_id,'') = '')`,
			string(errcode.SysRestarted), now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET
			status = 'pending', phase = '',
			error = CASE WHEN status IN ('scanning','downloading','extracting','uploading')
				THEN 'recovered after restart' ELSE error END,
			error_code = CASE WHEN status IN ('scanning','downloading','extracting','uploading')
				THEN ? ELSE error_code END,
			updated_at = ?
			WHERE status IN ('scanning','downloading','extracting','uploading')
			  AND COALESCE(assigned_node_id,'') = ''`,
			string(errcode.SysRestarted), now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("任務重啟恢復失敗: %w", err)
	}

	var n int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tasks WHERE status = 'pending'").Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// UpdateArchiveInfo 更新項目的實際壓縮包格式與 format_mismatch 標記
// （下載後 Magic Bytes 驗證結果）。
func (s *Service) UpdateArchiveInfo(itemID int64, format string, mismatch bool) error {
	_, err := s.db.Exec(`UPDATE task_items SET
		archive_format = ?, format_mismatch = ?, updated_at = ?
		WHERE id = ?`, format, boolToInt(mismatch), time.Now().UnixMilli(), itemID)
	if err != nil {
		return fmt.Errorf("更新壓縮包格式資訊失敗: %w", err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// InferStartStatus 規則 R2（架構 §6.5）：任務從 PENDING 被領取時，
// 依 task_items 管道位置聚合推斷起始階段。
//
// 注意 'downloaded' / 'extracted' 是「已到達位置」而非終態：若任務設定了
// 解壓或自動上傳，停在這些位置的項目仍有後續階段要走。暫停／崩潰恢復後
// 若只依 status 判斷，會把它們誤判為 allDone → 任務被標 completed 但實際
// 尚未解壓／上傳。因此這裡一併讀取 task.config，把待辦的後續階段算進去。
func (s *Service) InferStartStatus(ctx context.Context, id int64) (Status, error) {
	var (
		hasUndownloaded int // pending / failed_dl / downloading
		hasExtractWork  int // failed_ex / extracting / 待解壓的 downloaded
		hasUploadWork   int // failed_up / uploading / 待上傳的 downloaded、extracted
		cfgJSON         string
		taskType        string
	)
	if err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status IN ('pending','failed_dl','downloading')),
		(SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status IN ('failed_ex','extracting')),
		(SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status IN ('failed_up','uploading')),
		COALESCE((SELECT config FROM tasks WHERE id = ?), '{}'),
		COALESCE((SELECT type FROM tasks WHERE id = ?), '')
		FROM (SELECT 1)`,
		id, id, id, id, id).Scan(&hasUndownloaded, &hasExtractWork, &hasUploadWork, &cfgJSON, &taskType); err != nil {
		return "", fmt.Errorf("推斷任務起始階段失敗: %w", err)
	}

	var cfg Config
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return "", fmt.Errorf("解析任務配置失敗: %w", err)
	}
	// 單項上傳重試：直接進入上傳階段，不因任務內其他 failed_dl/pending 項目重跑下載
	if cfg.RetryItemID > 0 {
		return StatusUploading, nil
	}
	// archive 或外部下載任務啟用解壓且已下載的項目仍需解壓（格式不符者 runExtractPhase 會略過）
	if shouldExtractTask(TaskType(taskType), cfg) {
		var n int
		_ = s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status = 'downloaded' AND (archive_format IS NULL OR archive_format <> 'none')",
			id).Scan(&n)
		hasExtractWork += n
	}
	// 配置了自動上傳時，停在 downloaded / extracted 的項目仍需上傳
	if cfg.AutoUpload && cfg.TargetRemote != "" {
		var n int
		_ = s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM task_items WHERE task_id = ? AND status IN ('downloaded','extracted')",
			id).Scan(&n)
		hasUploadWork += n
	}

	allDone := hasUndownloaded == 0 && hasExtractWork == 0 && hasUploadWork == 0
	switch {
	case allDone:
		return StatusCompleted, nil
	case hasUndownloaded > 0:
		return StatusDownloading, nil
	case hasExtractWork > 0:
		return StatusExtracting, nil
	case hasUploadWork > 0:
		return StatusUploading, nil
	default:
		return StatusDownloading, nil
	}
}

// ── 純上傳任務（對已完成任務的產物補上傳）──

// isNumericName 判斷是否為純數字目錄名（<downloads>/<task_id>/ 這類
// 自動生成的目錄不適合作為雲端資料夾名）。
func isNumericName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// CreateUpload 從來源任務的已完成產物建立純上傳任務：
// items 複製來源的 file_name/local_path/extracted_dir（狀態直接置於
// downloaded/extracted——產物已在手），建立後 scheduler 分派即進入
// UPLOADING 階段（絕不重新下載）。
// keepLocal 控制上傳成功後是否保留本地產物；「補上傳」屬既有檔案的再傳輸，
// 呼叫方應傳 true，避免誤刪使用者已下載的檔案。
// remoteFolder 為雲端資料夾名（用戶指定）；留空時沿用來源任務 dest_name /
// 本機產物資料夾名，讓雲端目錄與下載時產生的資料夾同名。
func (s *Service) CreateUpload(ctx context.Context, sourceTaskID int64, targetRemote string, keepLocal bool, remoteFolder string) (*Task, error) {
	if strings.TrimSpace(targetRemote) == "" {
		return nil, errors.New("上傳目標不可為空")
	}
	src, err := s.Get(ctx, sourceTaskID)
	if err != nil {
		return nil, err
	}

	// 收集來源產物（done/downloaded/extracted 且有實體路徑）
	items, err := s.Items(ctx, sourceTaskID, "")
	if err != nil {
		return nil, err
	}
	type uploadItem struct {
		peerType          string
		peerID, messageID int64
		fileName          string
		fileSize          int64
		mediaKey          string
		localPath         string
		extractedDir      string
		stage             ItemStatus // downloaded|extracted
	}
	var collected []uploadItem
	for _, it := range items {
		// 已展開為獨立子項目的父壓縮包直接略過：其解壓子檔皆已以獨立 item 列於下方並收錄，
		// 讓補上傳任務同樣保留逐檔上傳明細，不重複打包整個目錄。
		if it.SkipReason == SkipReasonExtractedExpanded {
			continue
		}
		// 解壓任務上傳完成後 item 會是 ItemDone，但ExtractedDir 仍保留——
		// 補上傳必須沿用當初實際上傳的解壓目錄，而不是誤傳原始壓縮包。
		if it.ExtractedDir != "" {
			if st, statErr := os.Stat(it.ExtractedDir); statErr == nil && st.IsDir() {
				collected = append(collected, uploadItem{
					peerType: it.PeerType, peerID: it.PeerID,
					messageID: it.MessageID,
					fileName:  it.FileName, fileSize: it.FileSize,
					mediaKey: it.MediaKey, extractedDir: it.ExtractedDir,
					stage: ItemExtracted,
				})
				continue
			}
		}
		switch it.Status {
		case ItemDone, ItemDownloaded:
			if it.LocalPath != "" {
				if _, err := os.Stat(it.LocalPath); err == nil {
					collected = append(collected, uploadItem{
						peerType: it.PeerType, peerID: it.PeerID,
						messageID: it.MessageID,
						fileName:  it.FileName, fileSize: it.FileSize,
						mediaKey: it.MediaKey, localPath: it.LocalPath,
						stage: ItemDownloaded,
					})
				}
			}
		}
	}
	if len(collected) == 0 {
		return nil, errors.New("來源任務沒有可上傳的產物（檔案已缺失或已被上傳清理）")
	}

	// 雲端資料夾：用戶指定 > 下載時的 dest_name > 本機產物所在資料夾名。
	// 目的讓雲端與下載時產生的資料夾同名，不再自動產生任務號 / 日期目錄。
	folder := strings.TrimSpace(remoteFolder)
	if folder == "" {
		folder = strings.TrimSpace(src.Config.DestName)
	}
	if folder == "" {
		for _, ci := range collected {
			if ci.localPath == "" {
				continue
			}
			name := filepath.Base(filepath.Dir(ci.localPath))
			if name != "" && !isNumericName(name) {
				folder = name
				break
			}
		}
	}

	cfgJSON, err := json.Marshal(Config{
		TargetRemote: targetRemote,
		AutoUpload:   true,
		KeepLocal:    keepLocal,
		RemoteFolder: folder,
	})
	if err != nil {
		return nil, err
	}

	// 指紋納入資料夾名：同一 remote 下換資料夾可再建任務，
	// 不必為了避開 409 而擅自改目標路徑。
	fp := fingerprint(TypeUpload, src.PeerRefText(), []int64{src.ID}, targetRemote+"|"+folder)
	now := time.Now().UnixMilli()
	title := fmt.Sprintf("上傳 %s → %s（%d 個產物）", src.Title, targetRemote, len(collected))

	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, peer_type, peer_id, title, status, phase, config, fingerprint, total_items, created_at, updated_at)
			VALUES ('upload', ?, ?, ?, 'pending', '', ?, ?, ?, ?, ?)`,
			src.PeerType, src.PeerID, title, string(cfgJSON), fp, len(collected), now, now)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.fingerprint") ||
				strings.Contains(err.Error(), "idx_tasks_fingerprint") {
				return ErrDuplicate
			}
			return err
		}
		taskID, err = res.LastInsertId()
		if err != nil {
			return err
		}

		stmt, err := tx.PrepareContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type, media_key,
			 status, local_path, extracted_dir, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, ci := range collected {
			stage := ci.stage
			if stage == "" {
				stage = ItemDownloaded
			}
			// 參數順序必須與 INSERT 欄位一一對應（14 欄 / 14 值）。
			// 過去多帶一個空字串，導致 local_path 為空、檔案路徑被寫進
			// extracted_dir、created_at 變成空字串：runUploadPhase 會因
			// 「無來源」跳過全部項目，任務卻被標記 completed。
			if _, err := stmt.ExecContext(ctx,
				taskID, ci.peerType, ci.peerID, ci.messageID,
				"document", ci.fileName, ci.fileSize, "", ci.mediaKey,
				string(stage), ci.localPath, ci.extractedDir, now, now,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// PurgeResult 記錄依狀態徹底刪除歷史任務後的統計與已刪任務 ID。
type PurgeResult struct {
	TaskIDs         []int64 `json:"-"`
	DeletedTasks    int64   `json:"deleted_tasks"`
	DeletedItems    int64   `json:"deleted_items"`
	DeletedUploads  int64   `json:"deleted_uploads"`
	DeletedArchives int64   `json:"deleted_archives"`
	DeletedEvents   int64   `json:"deleted_events"`
}

// PurgeByStatus 從資料庫徹底刪除指定終態（僅允許 completed / failed / cancelled）的任務
// 及其關聯的 task_items、uploads、archives 與 events 記錄，釋放資料庫空間；
// 絕不觸碰進行中或待執行任務，也不會刪除使用者保留於磁碟的成品檔。
func (s *Service) PurgeByStatus(ctx context.Context, statuses []Status) (PurgeResult, error) {
	if len(statuses) == 0 {
		return PurgeResult{}, errors.New("請至少指定一個要清除的任務狀態")
	}
	seen := make(map[Status]bool, len(statuses))
	cleanStatuses := make([]any, 0, len(statuses))
	placeholders := make([]string, 0, len(statuses))
	for _, st := range statuses {
		switch st {
		case StatusCompleted, StatusFailed, StatusCancelled:
		default:
			return PurgeResult{}, fmt.Errorf("僅允許清除終態任務（completed / failed / cancelled），拒絕 %q", st)
		}
		if !seen[st] {
			seen[st] = true
			cleanStatuses = append(cleanStatuses, string(st))
			placeholders = append(placeholders, "?")
		}
	}

	var res PurgeResult
	err := s.db.WithTx(func(tx *sql.Tx) error {
		q := fmt.Sprintf("SELECT id FROM tasks WHERE status IN (%s)", strings.Join(placeholders, ","))
		rows, err := tx.QueryContext(ctx, q, cleanStatuses...)
		if err != nil {
			return fmt.Errorf("查詢待清除任務失敗: %w", err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			res.TaskIDs = append(res.TaskIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if len(res.TaskIDs) == 0 {
			return nil
		}

		// 分批刪除（每批最多 500 個 ID，避開 SQLite 參數上限）
		const batchSize = 500
		for start := 0; start < len(res.TaskIDs); start += batchSize {
			end := start + batchSize
			if end > len(res.TaskIDs) {
				end = len(res.TaskIDs)
			}
			chunk := res.TaskIDs[start:end]
			args := make([]any, len(chunk))
			ph := make([]string, len(chunk))
			for i, id := range chunk {
				args[i] = id
				ph[i] = "?"
			}
			inClause := strings.Join(ph, ",")

			if r, err := tx.ExecContext(ctx, "DELETE FROM events WHERE task_id IN ("+inClause+")", args...); err != nil {
				return fmt.Errorf("清除任務日誌失敗: %w", err)
			} else if n, _ := r.RowsAffected(); n > 0 {
				res.DeletedEvents += n
			}
			if r, err := tx.ExecContext(ctx, "DELETE FROM uploads WHERE task_id IN ("+inClause+")", args...); err != nil {
				return fmt.Errorf("清除上傳記錄失敗: %w", err)
			} else if n, _ := r.RowsAffected(); n > 0 {
				res.DeletedUploads += n
			}
			if r, err := tx.ExecContext(ctx,
				"DELETE FROM extractions WHERE task_item_id IN (SELECT id FROM task_items WHERE task_id IN ("+inClause+"))",
				args...); err != nil {
				return fmt.Errorf("清除解壓記錄失敗: %w", err)
			} else if n, _ := r.RowsAffected(); n > 0 {
				res.DeletedArchives += n
			}
			if r, err := tx.ExecContext(ctx, "DELETE FROM task_items WHERE task_id IN ("+inClause+")", args...); err != nil {
				return fmt.Errorf("清除任務項目失敗: %w", err)
			} else if n, _ := r.RowsAffected(); n > 0 {
				res.DeletedItems += n
			}
			if r, err := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id IN ("+inClause+")", args...); err != nil {
				return fmt.Errorf("清除任務失敗: %w", err)
			} else if n, _ := r.RowsAffected(); n > 0 {
				res.DeletedTasks += n
			}
		}
		return nil
	})
	if err != nil {
		return PurgeResult{}, err
	}
	if res.DeletedTasks > 0 {
		// 嘗試收縮 WAL 並觸發分頁整理，讓已釋放的資料庫空間儘快回收
		_, _ = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	return res, nil
}

// LocalProcessItem 描述由「本地檔案管理」選取、待單獨解壓或上傳的單一實體檔案／目錄。
type LocalProcessItem struct {
	Kind      string // "file" | "dir"
	FileName  string
	FileSize  int64
	MediaKey  string
	LocalPath string // 檔案或目錄的已驗證絕對路徑
	Folder    string // 所屬第一層資料夾名（供自動推導雲端資料夾）
}

// CreateLocalProcessParams 建立「本地解壓／上傳」任務的參數。
type CreateLocalProcessParams struct {
	Title  string
	Items  []LocalProcessItem
	Config Config
}

// CreateLocalProcess 針對已落盤的本地檔案／目錄建立單獨解壓與／或上傳任務（免重新下載、免 Telegram）。
//   - 若僅解壓不上傳：項目由 extracting 階段解壓至 extract/<task_id>/<item_id>，完成後於本地檔案頁可見；
//   - 若僅上傳不解壓：檔案項以 downloaded、目錄項以 extracted 進入 uploading 階段直接 rclone 上傳；
//   - 若解壓並上傳：檔案項先解壓為 extracted，再自動進入 uploading 階段上傳解壓結果。
func (s *Service) CreateLocalProcess(ctx context.Context, p CreateLocalProcessParams) (*Task, error) {
	if len(p.Items) == 0 {
		return nil, errors.New("請至少選擇一個本地檔案或目錄")
	}
	if !p.Config.Extract && (!p.Config.AutoUpload || strings.TrimSpace(p.Config.TargetRemote) == "") {
		return nil, errors.New("請至少啟用「解壓壓縮包」或「上傳至雲端」其中一項")
	}

	type prepared struct {
		item          LocalProcessItem
		status        ItemStatus
		localPath     string
		extractedDir  string
		archiveFormat string
	}
	list := make([]prepared, 0, len(p.Items))
	fileCount := 0
	for _, it := range p.Items {
		path := strings.TrimSpace(it.LocalPath)
		if path == "" {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if it.Kind == "dir" || st.IsDir() {
			// 已解壓目錄不可再解壓；僅在啟用上傳時納入上傳清單
			if !p.Config.AutoUpload || strings.TrimSpace(p.Config.TargetRemote) == "" {
				continue
			}
			list = append(list, prepared{
				item:          it,
				status:        ItemExtracted,
				extractedDir:  path,
				archiveFormat: "none",
			})
			continue
		}
		fileCount++
		list = append(list, prepared{
			item:      it,
			status:    ItemDownloaded,
			localPath: path,
		})
	}
	if len(list) == 0 {
		if p.Config.Extract && !p.Config.AutoUpload {
			return nil, errors.New("所選項目皆為已解壓目錄或已不存在，無可解壓的壓縮包檔案")
		}
		return nil, errors.New("所選本地檔案已不存在，請重新整理後再試")
	}
	if p.Config.Extract && fileCount == 0 && !p.Config.AutoUpload {
		return nil, errors.New("所選項目中沒有可解壓的檔案")
	}

	cfg := p.Config
	// 自動推導雲端資料夾名：使用者填寫 > dest_name > 第一個項目的資料夾名 > 父目錄名
	if cfg.AutoUpload && strings.TrimSpace(cfg.RemoteFolder) == "" && strings.TrimSpace(cfg.DestName) == "" {
		for _, pr := range list {
			if f := strings.TrimSpace(pr.item.Folder); f != "" && !isNumericName(f) {
				cfg.RemoteFolder = f
				break
			}
			basePath := pr.localPath
			if basePath == "" {
				basePath = pr.extractedDir
			}
			if basePath != "" {
				parent := filepath.Base(filepath.Dir(basePath))
				if parent != "" && !isNumericName(parent) {
					cfg.RemoteFolder = parent
					break
				}
			}
		}
		if strings.TrimSpace(cfg.RemoteFolder) == "" {
			// 若所有項目皆為單獨壓縮包且無父資料夾名，取第一個檔名去除壓縮／分卷後綴作為雲端資料夾名
			first := archive.TrimArchiveStem(list[0].item.FileName)
			if strings.TrimSpace(first) != "" {
				cfg.RemoteFolder = first
			}
		}
	}

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(p.Title)
	if title == "" {
		action := "本地上傳"
		if cfg.Extract && cfg.AutoUpload {
			action = "本地解壓並上傳"
		} else if cfg.Extract {
			action = "本地解壓"
		}
		if len(list) == 1 {
			title = fmt.Sprintf("%s：%s", action, list[0].item.FileName)
		} else {
			title = fmt.Sprintf("%s（%d 個項目）", action, len(list))
		}
	}

	now := time.Now().UnixMilli()
	var taskID int64
	err = s.db.WithTx(func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks
			(type, peer_type, peer_id, title, status, phase, config, total_items, created_at, updated_at)
			VALUES (?, 'local', 0, ?, 'pending', '', ?, ?, ?, ?)`,
			string(TypeLocalProcess), title, string(cfgJSON), len(list), now, now)
		if err != nil {
			return err
		}
		taskID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO task_items
			(task_id, peer_type, peer_id, message_id, media_type, file_name, file_size, mime_type, media_key,
			 status, local_path, extracted_dir, archive_format, created_at, updated_at)
			VALUES (?, 'local', 0, ?, 'document', ?, ?, '', ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for idx, pr := range list {
			name := strings.TrimSpace(pr.item.FileName)
			if name == "" {
				if pr.localPath != "" {
					name = filepath.Base(pr.localPath)
				} else {
					name = filepath.Base(pr.extractedDir)
				}
			}
			mk := strings.TrimSpace(pr.item.MediaKey)
			if mk == "" {
				mk = fmt.Sprintf("local:%d:%d", taskID, idx+1)
			}
			if _, err := stmt.ExecContext(ctx,
				taskID, int64(idx+1), name, pr.item.FileSize, mk,
				string(pr.status), pr.localPath, pr.extractedDir, pr.archiveFormat, now, now,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("建立本地解壓／上傳任務失敗: %w", err)
	}
	return s.Get(ctx, taskID)
}

// UserRefText 任務來源 peer 的顯示字串（無來源回空）。
func (t *Task) UserRefText() string { return t.PeerType + ":" + strconv.FormatInt(t.PeerID, 10) }

// PeerRefText 同上（保留舊名）。
func (t *Task) PeerRefText() string { return t.UserRefText() }
