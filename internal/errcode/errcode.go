// Package errcode 定義 omniarchive 統一錯誤碼體系（格式：TGA-<CATEGORY>-<NNNN>）。
//
// 設計目標：
//  1. 系統中每一個回傳給 API、寫入資料庫（tasks / task_items / uploads / events）、
//     或經由 Webhook / Telegram Bot 派發的錯誤，皆具備確定性的標準錯誤碼；
//  2. 每個錯誤碼綁定結構化元資料（是否可重試、斷點續傳與自動化建議動作、預設 HTTP 狀態與說明），
//     方便後續直接依錯誤碼驅動斷點續傳、自動切代理／切帳號、密碼重試與外部自動化流程。
package errcode

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"syscall"
)

// Code 為唯一錯誤代碼（格式：TGA-<CAT>-<NNNN>）。
type Code string

// Category 為錯誤所屬模組分類。
type Category string

const (
	CatSys  Category = "sys"
	CatAuth Category = "auth"
	CatTask Category = "task"
	CatNode Category = "node"
	CatNet  Category = "net"
	CatTG   Category = "tg"
	CatExt  Category = "ext"
	CatArc  Category = "arc"
	CatUpl  Category = "upl"
	CatDisk Category = "disk"
)

// ResumeAction 為機器可讀的斷點續傳與自動化處置建議動作。
type ResumeAction string

const (
	ActionRetryBackoff     ResumeAction = "retry_backoff"      // 退避後直接重試
	ActionResumePart       ResumeAction = "resume_part"        // 保留既有 .part 進度執行斷點續傳
	ActionRestartDownload  ResumeAction = "restart_download"   // 捨棄損毀或遺失的暫存檔重新下載
	ActionRefreshAndResume ResumeAction = "refresh_and_resume" // 重新取得檔案參照或直鏈後從斷點續傳
	ActionWaitFlood        ResumeAction = "wait_flood"         // 依限流等待時間後自動續跑
	ActionSwitchProxy      ResumeAction = "switch_proxy"       // 切換出口代理（或改由不同區域節點）重試
	ActionSwitchAccount    ResumeAction = "switch_account"     // 切換其他可用 Telegram 帳號或歸屬節點
	ActionChangePassword   ResumeAction = "change_password"    // 保留已下載檔案，更換或補充解壓密碼後重試解壓
	ActionCheckSpace       ResumeAction = "check_space"        // 清理磁碟空間後恢復續跑
	ActionCheckConfig      ResumeAction = "check_config"       // 檢查工具安裝、路徑或系統設定後重試
	ActionReauth           ResumeAction = "reauth"             // 重新登入或刷新雲端／Telegram 授權
	ActionReassignNode     ResumeAction = "reassign_node"      // 回收租約並改派其他健康節點接手
	ActionManual           ResumeAction = "manual"             // 需人工檢視錯誤細節
	ActionAbort            ResumeAction = "abort"              // 永久性錯誤（不可自動重試）
)

// Meta 描述單一錯誤碼的完整自動化屬性。
type Meta struct {
	Code         Code         `json:"code"`
	Category     Category     `json:"category"`
	HTTPStatus   int          `json:"http_status"`
	Retryable    bool         `json:"retryable"`
	ResumeAction ResumeAction `json:"resume_action"`
	Title        string       `json:"title"`
	Description  string       `json:"description"`
}

// ══════════ 全部標準錯誤碼定義 ══════════

const (
	// 0xxx：系統與通用（SYS）
	SysInternal      Code = "TGA-SYS-0001"
	SysDatabase      Code = "TGA-SYS-0002"
	SysInvalidInput  Code = "TGA-SYS-0003"
	SysNotFound      Code = "TGA-SYS-0004"
	SysConflict      Code = "TGA-SYS-0005"
	SysRestarted     Code = "TGA-SYS-0006"
	SysRateLimited   Code = "TGA-SYS-0007"
	SysCryptoFailed  Code = "TGA-SYS-0008"
	SysUnsupported   Code = "TGA-SYS-0009"

	// 1xxx：認證與授權（AUTH）
	AuthUnauthorized Code = "TGA-AUTH-1001"
	AuthCSRF         Code = "TGA-AUTH-1002"
	AuthLockedOut    Code = "TGA-AUTH-1003"
	AuthNodeDenied   Code = "TGA-AUTH-1004"
	AuthTokenInvalid Code = "TGA-AUTH-1005"

	// 2xxx：任務與狀態機（TASK）
	TaskDuplicate         Code = "TGA-TASK-2001"
	TaskInvalidTransition Code = "TGA-TASK-2002"
	TaskNoItems           Code = "TGA-TASK-2003"
	TaskPaused            Code = "TGA-TASK-2004"
	TaskCancelled         Code = "TGA-TASK-2005"
	TaskPartialFailed     Code = "TGA-TASK-2006"

	// 3xxx：分散式子節點與租約（NODE）
	NodeNotFound        Code = "TGA-NODE-3001"
	NodeLeaseMismatch   Code = "TGA-NODE-3002"
	NodeOfflineTimeout  Code = "TGA-NODE-3003"
	NodeDispatchFailed  Code = "TGA-NODE-3004"
	NodeCapabilityMiss  Code = "TGA-NODE-3005"
	NodeRemoved         Code = "TGA-NODE-3006"

	// 4xxx：網路、HTTP 與代理（NET）
	NetConnection   Code = "TGA-NET-4001"
	NetTimeout      Code = "TGA-NET-4002"
	NetRateLimited  Code = "TGA-NET-4003"
	NetForbidden    Code = "TGA-NET-4004"
	NetNotFound     Code = "TGA-NET-4005"
	NetUpstream5xx  Code = "TGA-NET-4006"
	NetProxyFailed  Code = "TGA-NET-4007"
	NetSSRFBlocked  Code = "TGA-NET-4008"
	NetRangeInvalid Code = "TGA-NET-4009"

	// 5xxx：Telegram MTProto（TG）
	TGNoCredentials  Code = "TGA-TG-5001"
	TGFloodWait      Code = "TGA-TG-5002"
	TGAuthInvalid    Code = "TGA-TG-5003"
	TGSessionDup     Code = "TGA-TG-5004"
	TGFileRefExpired Code = "TGA-TG-5005"
	TGPeerDenied     Code = "TGA-TG-5006"
	TGMediaRemoved   Code = "TGA-TG-5007"
	TGAccountBusy    Code = "TGA-TG-5008"
	TGDownloadFailed Code = "TGA-TG-5009"

	// 6xxx：外部下載引擎與瀏覽器（EXT）
	ExtChallenge     Code = "TGA-EXT-6001"
	ExtChromeStart   Code = "TGA-EXT-6002"
	ExtDisplayFailed Code = "TGA-EXT-6003"
	ExtPageTimeout   Code = "TGA-EXT-6004"
	ExtMediaFireFail Code = "TGA-EXT-6005"
	ExtYtdlpFailed   Code = "TGA-EXT-6006"
	ExtAria2Failed   Code = "TGA-EXT-6007"
	ExtTelegraphFail Code = "TGA-EXT-6008"
	ExtPluginFailed  Code = "TGA-EXT-6009"

	// 7xxx：壓縮包與解壓（ARC）
	ArcWrongPassword Code = "TGA-ARC-7001"
	ArcCorrupted     Code = "TGA-ARC-7002"
	ArcLimitExceeded Code = "TGA-ARC-7003"
	ArcUnsafePath    Code = "TGA-ARC-7004"
	ArcToolMissing   Code = "TGA-ARC-7005"
	ArcOOM           Code = "TGA-ARC-7006"
	ArcFailed        Code = "TGA-ARC-7007"

	// 8xxx：Rclone 上傳與雲端儲存（UPL）
	UplNotConfigured Code = "TGA-UPL-8001"
	UplTransient     Code = "TGA-UPL-8002"
	UplAuthFailed    Code = "TGA-UPL-8003"
	UplQuotaOrLimit  Code = "TGA-UPL-8004"
	UplInvalidTarget Code = "TGA-UPL-8005"
	UplSourceMissing Code = "TGA-UPL-8006"
	UplFailed        Code = "TGA-UPL-8007"

	// 9xxx：磁碟與本地檔案系統（DISK）
	DiskNoSpace      Code = "TGA-DISK-9001"
	DiskPermission   Code = "TGA-DISK-9002"
	DiskNotFound     Code = "TGA-DISK-9003"
	DiskUnsafePath   Code = "TGA-DISK-9004"
	DiskIOFailed     Code = "TGA-DISK-9005"
)

var registry = map[Code]Meta{
	// 0xxx SYS
	SysInternal:     {Code: SysInternal, Category: CatSys, HTTPStatus: http.StatusInternalServerError, Retryable: false, ResumeAction: ActionManual, Title: "系統內部錯誤", Description: "伺服器內部發生未預期異常，請查閱後端日誌。"},
	SysDatabase:     {Code: SysDatabase, Category: CatSys, HTTPStatus: http.StatusInternalServerError, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "資料庫讀寫異常", Description: "SQLite 查詢、鎖定或寫入失敗，稍後重試通常可恢復。"},
	SysInvalidInput: {Code: SysInvalidInput, Category: CatSys, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "請求參數無效", Description: "傳入的參數格式或數值不符合驗證規則。"},
	SysNotFound:     {Code: SysNotFound, Category: CatSys, HTTPStatus: http.StatusNotFound, Retryable: false, ResumeAction: ActionAbort, Title: "資源不存在", Description: "指定的任務、帳號、檔案或端點不存在。"},
	SysConflict:     {Code: SysConflict, Category: CatSys, HTTPStatus: http.StatusConflict, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "狀態衝突或作業進行中", Description: "目標資源正在執行互斥操作或狀態已被並發變更。"},
	SysRestarted:    {Code: SysRestarted, Category: CatSys, HTTPStatus: http.StatusServiceUnavailable, Retryable: true, ResumeAction: ActionResumePart, Title: "服務重啟中斷（可續傳）", Description: "程序重啟導致進行中階段中斷，既有下載與解壓產物均已保留。"},
	SysRateLimited:  {Code: SysRateLimited, Category: CatSys, HTTPStatus: http.StatusTooManyRequests, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "請求頻率過高", Description: "觸發系統速率保護，請退避後再試。"},
	SysCryptoFailed: {Code: SysCryptoFailed, Category: CatSys, HTTPStatus: http.StatusInternalServerError, Retryable: false, ResumeAction: ActionCheckConfig, Title: "金鑰加解密失敗", Description: "主金鑰或加密資料損壞，無法解密憑證或密碼。"},
	SysUnsupported:  {Code: SysUnsupported, Category: CatSys, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "不支援的操作或平台", Description: "目前環境、架構或設定模式不支援此功能。"},

	// 1xxx AUTH
	AuthUnauthorized: {Code: AuthUnauthorized, Category: CatAuth, HTTPStatus: http.StatusUnauthorized, Retryable: false, ResumeAction: ActionReauth, Title: "未認證或會話失效", Description: "請重新登入 Web 管理介面。"},
	AuthCSRF:         {Code: AuthCSRF, Category: CatAuth, HTTPStatus: http.StatusForbidden, Retryable: false, ResumeAction: ActionReauth, Title: "CSRF 驗證失敗", Description: "缺少或無效的 X-CSRF-Token，請重新整理頁面後操作。"},
	AuthLockedOut:    {Code: AuthLockedOut, Category: CatAuth, HTTPStatus: http.StatusTooManyRequests, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "登入嘗試遭鎖定", Description: "連續密碼錯誤次數過多，已暫時鎖定該來源 IP。"},
	AuthNodeDenied:   {Code: AuthNodeDenied, Category: CatAuth, HTTPStatus: http.StatusUnauthorized, Retryable: false, ResumeAction: ActionReauth, Title: "子節點認證失敗", Description: "子節點 Bearer 密鑰無效或已被中控吊銷。"},
	AuthTokenInvalid: {Code: AuthTokenInvalid, Category: CatAuth, HTTPStatus: http.StatusUnauthorized, Retryable: false, ResumeAction: ActionManual, Title: "註冊權杖無效或過期", Description: "一次性子節點安裝權杖不存在、已使用或超過有效期。"},

	// 2xxx TASK
	TaskDuplicate:         {Code: TaskDuplicate, Category: CatTask, HTTPStatus: http.StatusConflict, Retryable: false, ResumeAction: ActionAbort, Title: "重複任務", Description: "相同內容指紋的任務已存在。"},
	TaskInvalidTransition: {Code: TaskInvalidTransition, Category: CatTask, HTTPStatus: http.StatusConflict, Retryable: false, ResumeAction: ActionAbort, Title: "非法任務狀態轉移", Description: "任務目前狀態不允許執行此操作。"},
	TaskNoItems:           {Code: TaskNoItems, Category: CatTask, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "無可執行項目", Description: "未找到任何符合條件的媒體、檔案或連結。"},
	TaskPaused:            {Code: TaskPaused, Category: CatTask, HTTPStatus: http.StatusOK, Retryable: true, ResumeAction: ActionResumePart, Title: "任務已暫停", Description: "任務已暫停並保留斷點進度，隨時可恢復續跑。"},
	TaskCancelled:         {Code: TaskCancelled, Category: CatTask, HTTPStatus: http.StatusOK, Retryable: true, ResumeAction: ActionResumePart, Title: "任務已取消", Description: "任務已被使用者取消，已完成階段仍保留，可透過重試續跑。"},
	TaskPartialFailed:     {Code: TaskPartialFailed, Category: CatTask, HTTPStatus: http.StatusInternalServerError, Retryable: true, ResumeAction: ActionResumePart, Title: "部分或全部項目失敗", Description: "任務中存在失敗項目，重試將僅補跑失敗階段。"},

	// 3xxx NODE
	NodeNotFound:       {Code: NodeNotFound, Category: CatNode, HTTPStatus: http.StatusNotFound, Retryable: false, ResumeAction: ActionAbort, Title: "子節點不存在", Description: "指定的子節點 ID 未註冊或已被刪除。"},
	NodeLeaseMismatch:  {Code: NodeLeaseMismatch, Category: CatNode, HTTPStatus: http.StatusConflict, Retryable: false, ResumeAction: ActionReassignNode, Title: "任務租約不匹配或已失效", Description: "任務已不歸屬此子節點或已遭暫停／回收。"},
	NodeOfflineTimeout: {Code: NodeOfflineTimeout, Category: CatNode, HTTPStatus: http.StatusGatewayTimeout, Retryable: true, ResumeAction: ActionReassignNode, Title: "子節點心跳逾時離線", Description: "執行子節點失聯超過租約時間，非保留本機任務已自動回收重派。"},
	NodeDispatchFailed: {Code: NodeDispatchFailed, Category: CatNode, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionReassignNode, Title: "子節點工單派發失敗", Description: "組裝最小權限工單或初始化子節點執行環境失敗。"},
	NodeCapabilityMiss: {Code: NodeCapabilityMiss, Category: CatNode, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionCheckConfig, Title: "節點缺少必要工具能力", Description: "目標節點未安裝任務所需的 Chrome、rclone、7z 或 yt-dlp。"},
	NodeRemoved:        {Code: NodeRemoved, Category: CatNode, HTTPStatus: http.StatusConflict, Retryable: true, ResumeAction: ActionReassignNode, Title: "原執行節點已移除", Description: "原承接此任務的子節點已被吊銷刪除，任務已暫停待重派。"},

	// 4xxx NET
	NetConnection:   {Code: NetConnection, Category: CatNet, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionResumePart, Title: "網路連線中斷或失敗", Description: "DNS、TCP、TLS 或連線重置導致傳輸中斷，可保留 .part 斷點續傳。"},
	NetTimeout:      {Code: NetTimeout, Category: CatNet, HTTPStatus: http.StatusGatewayTimeout, Retryable: true, ResumeAction: ActionResumePart, Title: "網路請求或下載逾時", Description: "遠端伺服器回應過慢或連線逾時，可從斷點繼續下載。"},
	NetRateLimited:  {Code: NetRateLimited, Category: CatNet, HTTPStatus: http.StatusTooManyRequests, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "遠端站點限流（HTTP 429）", Description: "目標站點回傳 429 Too Many Requests，建議退避重試或切換出口代理。"},
	NetForbidden:    {Code: NetForbidden, Category: CatNet, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionSwitchProxy, Title: "遠端拒絕存取（HTTP 401/403）", Description: "IP 受限、直鏈過期或權限遭拒，建議切換代理或重新取得直鏈。"},
	NetNotFound:     {Code: NetNotFound, Category: CatNet, HTTPStatus: http.StatusNotFound, Retryable: false, ResumeAction: ActionAbort, Title: "遠端資源不存在（HTTP 404/410）", Description: "目標檔案或頁面已刪除或網址失效。"},
	NetUpstream5xx:  {Code: NetUpstream5xx, Category: CatNet, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionResumePart, Title: "上游伺服器異常（HTTP 5xx）", Description: "遠端站點暫時性內部錯誤，可稍後從斷點續傳。"},
	NetProxyFailed:  {Code: NetProxyFailed, Category: CatNet, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionSwitchProxy, Title: "出口代理連線或認證失敗", Description: "代理伺服器無法連線、帳密錯誤或連線逾時，請檢查或切換代理。"},
	NetSSRFBlocked:  {Code: NetSSRFBlocked, Category: CatNet, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "SSRF 安全檢查攔截", Description: "目標網址指向內網、回環或禁止存取之位址，已由安全策略阻擋。"},
	NetRangeInvalid: {Code: NetRangeInvalid, Category: CatNet, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRestartDownload, Title: "斷點續傳校驗不符", Description: "遠端檔案長度或 Content-Range 偏移與本機 .part 不符，需重新下載。"},

	// 5xxx TG
	TGNoCredentials:  {Code: TGNoCredentials, Category: CatTG, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionCheckConfig, Title: "尚未設定 Telegram API 憑證", Description: "請先於 Telegram 設定填入 API ID／API Hash 或啟用本機可用帳號。"},
	TGFloodWait:      {Code: TGFloodWait, Category: CatTG, HTTPStatus: http.StatusTooManyRequests, Retryable: true, ResumeAction: ActionWaitFlood, Title: "Telegram 限流（FLOOD_WAIT）", Description: "觸發 Telegram 官方頻率限制，需等待指定秒數後自動續傳。"},
	TGAuthInvalid:    {Code: TGAuthInvalid, Category: CatTG, HTTPStatus: http.StatusUnauthorized, Retryable: false, ResumeAction: ActionReauth, Title: "Telegram 授權已失效", Description: "Session 已過期、遭撤銷或尚未登入，請重新登入該帳號。"},
	TGSessionDup:     {Code: TGSessionDup, Category: CatTG, HTTPStatus: http.StatusConflict, Retryable: false, ResumeAction: ActionSwitchAccount, Title: "Telegram Session 多端衝突", Description: "同一 auth_key 在多個端點同時連線（AUTH_KEY_DUPLICATED），請檢查帳號節點分配。"},
	TGFileRefExpired: {Code: TGFileRefExpired, Category: CatTG, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRefreshAndResume, Title: "Telegram 檔案參照過期", Description: "FILE_REFERENCE_EXPIRED，重新拉取訊息即可續傳剩餘分塊。"},
	TGPeerDenied:     {Code: TGPeerDenied, Category: CatTG, HTTPStatus: http.StatusForbidden, Retryable: false, ResumeAction: ActionSwitchAccount, Title: "無法存取目標頻道或對話", Description: "頻道無效、未加入私有頻道或帳號無讀取權限（CHANNEL_INVALID / PRIVATE）。"},
	TGMediaRemoved:   {Code: TGMediaRemoved, Category: CatTG, HTTPStatus: http.StatusNotFound, Retryable: false, ResumeAction: ActionAbort, Title: "原訊息或媒體已刪除", Description: "Telegram 伺服器上已找不到該訊息或附件媒體。"},
	TGAccountBusy:    {Code: TGAccountBusy, Category: CatTG, HTTPStatus: http.StatusConflict, Retryable: true, ResumeAction: ActionSwitchAccount, Title: "Telegram 帳號被遠端獨佔或忙碌中", Description: "指定帳號已分配給其他節點或正有進行中任務，無法直接連線或切換。"},
	TGDownloadFailed: {Code: TGDownloadFailed, Category: CatTG, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionResumePart, Title: "Telegram 媒體下載失敗", Description: "MTProto 分塊傳輸中斷或 DC 異常，已下載進度已保存可續傳。"},

	// 6xxx EXT
	ExtChallenge:     {Code: ExtChallenge, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionSwitchProxy, Title: "觸發反機器人或 Cloudflare 驗證", Description: "來源站點要求人機驗證，建議切換出口代理或改用 Chrome 引擎。"},
	ExtChromeStart:   {Code: ExtChromeStart, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: false, ResumeAction: ActionCheckConfig, Title: "Chrome／Chromium 無法啟動", Description: "找不到瀏覽器執行檔或系統缺少共享庫，請於設定頁一鍵安裝 Chrome。"},
	ExtDisplayFailed: {Code: ExtDisplayFailed, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: false, ResumeAction: ActionCheckConfig, Title: "虛擬顯示器（Xvfb）啟動失敗", Description: "有頭瀏覽器缺少 Xvfb 或無可用顯示編號，請確認已安裝 xvfb。"},
	ExtPageTimeout:   {Code: ExtPageTimeout, Category: CatExt, HTTPStatus: http.StatusGatewayTimeout, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "瀏覽器頁面載入逾時", Description: "目標頁面未於時限內呈現下載元素，可退避重試或加大逾時設定。"},
	ExtMediaFireFail: {Code: ExtMediaFireFail, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRefreshAndResume, Title: "MediaFire 解析或下載失敗", Description: "無法解析 MediaFire 分享頁或直鏈已過期，可重新取直鏈續傳。"},
	ExtYtdlpFailed:   {Code: ExtYtdlpFailed, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "yt-dlp 音視頻下載失敗", Description: "yt-dlp 執行返回錯誤，請檢查網址有效性、格式參數或更新 yt-dlp。"},
	ExtAria2Failed:   {Code: ExtAria2Failed, Category: CatExt, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "Aria2 RPC 下載失敗", Description: "無法連線 Aria2 RPC 或下載任務報錯。"},
	ExtTelegraphFail: {Code: ExtTelegraphFail, Category: CatExt, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "Telegraph 頁面解析失敗", Description: "頁面不存在、網址無效或不包含可下載圖片。"},
	ExtPluginFailed:  {Code: ExtPluginFailed, Category: CatExt, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionManual, Title: "JS 解析器插件執行失敗", Description: "自訂解析腳本執行異常或未回傳有效資源清單。"},

	// 7xxx ARC
	ArcWrongPassword: {Code: ArcWrongPassword, Category: CatArc, HTTPStatus: http.StatusBadRequest, Retryable: true, ResumeAction: ActionChangePassword, Title: "壓縮包解壓密碼錯誤", Description: "候選密碼皆無法解開此壓縮包；已下載檔案完整保留，更換密碼即可直接重試解壓。"},
	ArcCorrupted:     {Code: ArcCorrupted, Category: CatArc, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRestartDownload, Title: "壓縮包損毀或格式不符", Description: "CRC 校驗失敗、檔案不完整或非合法壓縮包，建議重新下載來源檔案。"},
	ArcLimitExceeded: {Code: ArcLimitExceeded, Category: CatArc, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "壓縮包超出解壓安全上限", Description: "預估解壓體積或檔案數超過上限（Zip Bomb 防護）。"},
	ArcUnsafePath:    {Code: ArcUnsafePath, Category: CatArc, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "壓縮包含不安全路徑或 Symlink", Description: "偵測到 Zip Slip 路徑穿越或符號連結，已拒絕解壓。"},
	ArcToolMissing:   {Code: ArcToolMissing, Category: CatArc, HTTPStatus: http.StatusInternalServerError, Retryable: false, ResumeAction: ActionCheckConfig, Title: "7-Zip 工具缺失或無法呼叫", Description: "找不到 7z/7zz 執行檔或命令參數錯誤，請確認伺服器已安裝 p7zip-full。"},
	ArcOOM:           {Code: ArcOOM, Category: CatArc, HTTPStatus: http.StatusInternalServerError, Retryable: false, ResumeAction: ActionManual, Title: "解壓記憶體不足（OOM）", Description: "7-Zip 回報記憶體不足（退出碼 8），請降低併發或移交高配子節點處理。"},
	ArcFailed:        {Code: ArcFailed, Category: CatArc, HTTPStatus: http.StatusInternalServerError, Retryable: false, ResumeAction: ActionManual, Title: "壓縮包解壓失敗", Description: "解壓過程回報異常，已下載原始檔案仍保留於磁碟。"},

	// 8xxx UPL
	UplNotConfigured: {Code: UplNotConfigured, Category: CatUpl, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionCheckConfig, Title: "Rclone 尚未配置", Description: "找不到 rclone 執行檔、rclone.conf 或指定的 Remote 不存在。"},
	UplTransient:     {Code: UplTransient, Category: CatUpl, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "雲端上傳暫時性中斷", Description: "rclone 傳輸遭遇網路波動或暫時錯誤，直接重試上傳即可（不重下）。"},
	UplAuthFailed:    {Code: UplAuthFailed, Category: CatUpl, HTTPStatus: http.StatusUnauthorized, Retryable: false, ResumeAction: ActionReauth, Title: "雲端儲存認證失敗", Description: "目標 Remote 密鑰無效或 OAuth Token 已過期，請於上傳頁更新 Remote 配置。"},
	UplQuotaOrLimit:  {Code: UplQuotaOrLimit, Category: CatUpl, HTTPStatus: http.StatusTooManyRequests, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "雲端限流或容量配額不足", Description: "目標網盤觸發寫入限流、單檔大小限制或儲存空間已滿。"},
	UplInvalidTarget: {Code: UplInvalidTarget, Category: CatUpl, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionCheckConfig, Title: "無效的上傳目標或資料夾名", Description: "目標 Remote 路徑格式非法或未指定雲端資料夾名。"},
	UplSourceMissing: {Code: UplSourceMissing, Category: CatUpl, HTTPStatus: http.StatusNotFound, Retryable: true, ResumeAction: ActionRestartDownload, Title: "待上傳本機產物遺失", Description: "本機磁碟找不到對應的已下載或已解壓檔案，需重新下載後上傳。"},
	UplFailed:        {Code: UplFailed, Category: CatUpl, HTTPStatus: http.StatusBadGateway, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "Rclone 上傳失敗", Description: "雲端上傳階段失敗，已下載／解壓產物完整保留，重試絕不重新下載。"},

	// 9xxx DISK
	DiskNoSpace:    {Code: DiskNoSpace, Category: CatDisk, HTTPStatus: http.StatusInsufficientStorage, Retryable: true, ResumeAction: ActionCheckSpace, Title: "磁碟可用空間不足", Description: "工作目錄低於最低空間門檻或寫入時觸發 ENOSPC，清理後即可續傳。"},
	DiskPermission: {Code: DiskPermission, Category: CatDisk, HTTPStatus: http.StatusForbidden, Retryable: false, ResumeAction: ActionCheckConfig, Title: "檔案系統權限不足", Description: "服務帳號對目標目錄或配置檔沒有讀寫權限。"},
	DiskNotFound:   {Code: DiskNotFound, Category: CatDisk, HTTPStatus: http.StatusNotFound, Retryable: false, ResumeAction: ActionAbort, Title: "本地檔案或目錄不存在", Description: "指定的本地檔案已被移除或路徑不存在。"},
	DiskUnsafePath: {Code: DiskUnsafePath, Category: CatDisk, HTTPStatus: http.StatusBadRequest, Retryable: false, ResumeAction: ActionAbort, Title: "本地路徑超出允許範圍", Description: "偵測到路徑穿越或非受控目錄，已由安全策略拒絕存取。"},
	DiskIOFailed:   {Code: DiskIOFailed, Category: CatDisk, HTTPStatus: http.StatusInternalServerError, Retryable: true, ResumeAction: ActionRetryBackoff, Title: "本地檔案讀寫異常", Description: "建立、寫入或搬移本機檔案時發生 I/O 錯誤。"},
}

// CodedError 為攜帶標準錯誤碼的結構化錯誤，相容 errors.Is 與 errors.As。
type CodedError struct {
	ErrCode Code
	Message string
	Cause   error
}

func (e *CodedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return MetaOf(e.ErrCode).Title
}

func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Code 回傳標準錯誤代碼。
func (e *CodedError) Code() Code {
	if e == nil {
		return SysInternal
	}
	return e.ErrCode
}

// New 建立不帶底層錯誤的標準錯誤。
func New(code Code, message string) error {
	return &CodedError{ErrCode: code, Message: message}
}

// Newf 以格式化字串建立標準錯誤。
func Newf(code Code, format string, args ...any) error {
	return &CodedError{ErrCode: code, Message: fmt.Sprintf(format, args...)}
}

// Wrap 以標準錯誤碼包裝既有錯誤。
func Wrap(code Code, message string, cause error) error {
	if cause == nil {
		return New(code, message)
	}
	if strings.TrimSpace(message) == "" {
		message = cause.Error()
	}
	return &CodedError{ErrCode: code, Message: message, Cause: cause}
}

// IsValid 檢查代碼是否存在於官方註冊表。
func IsValid(code Code) bool {
	_, ok := registry[code]
	return ok
}

// MetaOf 查詢指定錯誤碼的完整元資料（未知代碼安全回退 SysInternal）。
func MetaOf(code Code) Meta {
	if m, ok := registry[code]; ok {
		return m
	}
	return registry[SysInternal]
}

// All 回傳按代碼升冪排序的完整錯誤碼字典（供 GET /api/error-codes 與自動化文件匯出）。
func All() []Meta {
	out := make([]Meta, 0, len(registry))
	for _, m := range registry {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// CodeOf 從錯誤鏈解析標準錯誤碼：若已顯式包裝 CodedError 直接回傳，否則自動經 Classify 歸類。
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var ce *CodedError
	if errors.As(err, &ce) && ce != nil && IsValid(ce.ErrCode) {
		return ce.ErrCode
	}
	return Classify(err)
}

// Classify 對任意 Go error 自動歸類為確定性的標準錯誤碼，確保無任何報錯遺漏代碼。
func Classify(err error) Code {
	if err == nil {
		return ""
	}
	var ce *CodedError
	if errors.As(err, &ce) && ce != nil && IsValid(ce.ErrCode) {
		return ce.ErrCode
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NetTimeout
	}
	if errors.Is(err, context.Canceled) {
		return TaskPaused
	}
	if errors.Is(err, syscall.ENOSPC) {
		return DiskNoSpace
	}
	if errors.Is(err, os.ErrPermission) {
		return DiskPermission
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return NetTimeout
		}
		return NetConnection
	}
	return ClassifyMessage(err.Error(), "")
}

// legacyCodeMap 將既有 HTTP API 簡碼對應至標準 TGA 錯誤碼。
var legacyCodeMap = map[string]Code{
	"INVALID":                  SysInvalidInput,
	"BAD_REQUEST":              SysInvalidInput,
	"INTERNAL":                 SysInternal,
	"NOT_FOUND":                SysNotFound,
	"CONFLICT":                 SysConflict,
	"IN_PROGRESS":              SysConflict,
	"RATE_LIMITED":             SysRateLimited,
	"UNAUTHORIZED":             AuthUnauthorized,
	"CSRF":                     AuthCSRF,
	"LOCKED":                   AuthLockedOut,
	"INVALID_TOKEN":            AuthTokenInvalid,
	"ENROLL_FAILED":            AuthTokenInvalid,
	"LEASE_MISMATCH":           NodeLeaseMismatch,
	"DUPLICATE":                TaskDuplicate,
	"NO_CREDENTIALS":           TGNoCredentials,
	"NO_LOCAL_ACCOUNT":         TGNoCredentials,
	"SYNC_FAILED":              TGDownloadFailed,
	"LOGOUT_FAILED":            TGAuthInvalid,
	"NO_IMAGES":                ExtTelegraphFail,
	"TELEGRAPH_FAILED":         ExtTelegraphFail,
	"MEDIAFIRE_RESOLVE_FAILED": ExtMediaFireFail,
	"RCLONE_CONFIG_ERROR":      UplNotConfigured,
	"ISOLATED_MODE":            SysUnsupported,
	"RCLONE_TEST_FAILED":       UplFailed,
}

// FromAPI 依既有簡碼、錯誤文案與 HTTP 狀態碼精準推導標準 TGA 錯誤碼。
// 若 legacyCode 本身即合法 TGA 代碼則直接回傳。
func FromAPI(legacyCode, message string, httpStatus int) Code {
	trimmed := strings.TrimSpace(legacyCode)
	if IsValid(Code(trimmed)) {
		return Code(trimmed)
	}
	// 先從訊息精準辨識具體業務／底層原因（比通用 INVALID / INTERNAL 更細緻）
	if inferred := ClassifyMessage(message, trimmed); inferred != SysInternal && inferred != SysInvalidInput {
		// 若已有明確認證／權限／衝突類 legacy code，避免被文案誤判
		switch strings.ToUpper(trimmed) {
		case "UNAUTHORIZED", "CSRF", "LOCKED", "INVALID_TOKEN", "LEASE_MISMATCH", "DUPLICATE":
			return legacyCodeMap[strings.ToUpper(trimmed)]
		}
		return inferred
	}
	if c, ok := legacyCodeMap[strings.ToUpper(trimmed)]; ok {
		return c
	}
	switch httpStatus {
	case http.StatusBadRequest:
		return SysInvalidInput
	case http.StatusUnauthorized:
		return AuthUnauthorized
	case http.StatusForbidden:
		return AuthCSRF
	case http.StatusNotFound:
		return SysNotFound
	case http.StatusConflict:
		return SysConflict
	case http.StatusTooManyRequests:
		return SysRateLimited
	case http.StatusInsufficientStorage:
		return DiskNoSpace
	case http.StatusGatewayTimeout:
		return NetTimeout
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return NetConnection
	default:
		return SysInternal
	}
}

// ClassifyMessage 依據錯誤訊息字串與可選階段提示（download/extract/upload）歸類標準錯誤碼。
// 用於對已落庫或來自子進程／第三方庫的純文字錯誤穩定補碼。
func ClassifyMessage(msg string, phaseHint string) Code {
	raw := strings.TrimSpace(msg)
	if raw == "" {
		return ""
	}
	low := strings.ToLower(raw)

	// ── 1. 重啟與租約／節點 ──
	if strings.Contains(low, "recovered after restart") || strings.Contains(raw, "重啟") && strings.Contains(raw, "恢復") {
		return SysRestarted
	}
	if strings.Contains(raw, "子節點心跳逾時") || strings.Contains(raw, "原執行子節點離線") {
		return NodeOfflineTimeout
	}
	if strings.Contains(raw, "原執行子節點已被移除") {
		return NodeRemoved
	}
	if strings.Contains(raw, "派發至子節點失敗") || strings.Contains(raw, "子節點建立工單") {
		return NodeDispatchFailed
	}
	if strings.Contains(raw, "租約") && (strings.Contains(raw, "失效") || strings.Contains(raw, "未分配")) {
		return NodeLeaseMismatch
	}

	// ── 2. 磁碟與路徑安全 ──
	if strings.Contains(low, "no space left") || strings.Contains(low, "enospc") ||
		strings.Contains(raw, "空間不足") || strings.Contains(raw, "最低可用空間") {
		return DiskNoSpace
	}
	if strings.Contains(raw, "ssrf") || strings.Contains(raw, "拒絕存取內網") || strings.Contains(raw, "私有網段") {
		return NetSSRFBlocked
	}
	if strings.Contains(raw, "symlink") || strings.Contains(raw, "路徑越界") || strings.Contains(raw, "路徑穿越") {
		if strings.Contains(raw, "解壓") || strings.Contains(low, "archive:") {
			return ArcUnsafePath
		}
		return DiskUnsafePath
	}

	// ── 3. 壓縮包與解壓（ARC）──
	if strings.Contains(low, "wrong password") || strings.Contains(raw, "密碼錯誤") ||
		strings.Contains(raw, "密碼候選") || strings.Contains(low, "password_candidates_exhausted") {
		return ArcWrongPassword
	}
	if strings.Contains(raw, "超過安全上限") || strings.Contains(raw, "大小上限") || strings.Contains(raw, "檔案數上限") || strings.Contains(raw, "宣告大小總和溢位") {
		return ArcLimitExceeded
	}
	if strings.Contains(low, "archive:") && (strings.Contains(raw, "記憶體不足") || strings.Contains(low, "oom") || strings.Contains(low, "exit 8")) {
		return ArcOOM
	}
	if strings.Contains(raw, "7z") && (strings.Contains(raw, "未配置") || strings.Contains(raw, "找不到") || strings.Contains(low, "not found")) {
		return ArcToolMissing
	}
	if strings.Contains(low, "archive:") || strings.Contains(raw, "解壓") {
		if strings.Contains(low, "crc") ||
			strings.Contains(low, "missing volume") ||
			strings.Contains(low, "unexpected end") ||
			strings.Contains(low, "headers error") ||
			strings.Contains(low, "data error") ||
			strings.Contains(raw, "損毀") ||
			strings.Contains(raw, "缺少分卷") ||
			strings.Contains(raw, "格式不符") ||
			strings.Contains(raw, "非壓縮") {
			return ArcCorrupted
		}
		return ArcFailed
	}

	// ── 4. Telegram MTProto（TG）──
	if strings.Contains(low, "auth_key_duplicated") {
		return TGSessionDup
	}
	if strings.Contains(low, "flood_wait") || strings.Contains(low, "flood wait") {
		return TGFloodWait
	}
	if strings.Contains(low, "file_reference_expired") || strings.Contains(low, "file_reference_invalid") {
		return TGFileRefExpired
	}
	if strings.Contains(low, "auth_key_unregistered") || strings.Contains(low, "session_revoked") ||
		strings.Contains(low, "user_deactivated") || strings.Contains(raw, "授權已失效") || strings.Contains(raw, "未登入") {
		return TGAuthInvalid
	}
	if strings.Contains(low, "channel_invalid") || strings.Contains(low, "channel_private") ||
		strings.Contains(low, "chat_admin_required") || strings.Contains(low, "peer_id_invalid") {
		return TGPeerDenied
	}
	if strings.Contains(raw, "已分配給遠端節點") || strings.Contains(raw, "已分配給節點") ||
		strings.Contains(raw, "目前有進行中的下載任務") || strings.Contains(raw, "歸屬中控本機") {
		return TGAccountBusy
	}
	if strings.Contains(raw, "尚未配置 telegram") || strings.Contains(raw, "無可用下載連線") ||
		strings.Contains(raw, "憑證缺失") || strings.Contains(raw, "無可用的啟用 telegram 帳號") {
		return TGNoCredentials
	}
	if strings.Contains(raw, "原訊息媒體已刪除") || strings.Contains(raw, "消息不存在") || strings.Contains(low, "message_id_invalid") {
		return TGMediaRemoved
	}

	// ── 5. 外部下載與瀏覽器（EXT）──
	if strings.Contains(low, "cf-mitigated") || strings.Contains(raw, "人機驗證") || strings.Contains(raw, "cloudflare") {
		return ExtChallenge
	}
	if strings.Contains(raw, "xvfb") || strings.Contains(raw, "顯示編號") || strings.Contains(raw, "無法取得顯示") {
		return ExtDisplayFailed
	}
	if strings.Contains(raw, "無法啟動 chrome") || strings.Contains(raw, "找不到 chrome") || strings.Contains(low, "chrome_crashpad") {
		return ExtChromeStart
	}
	if strings.Contains(raw, "瀏覽器無法啟用代理認證") || strings.Contains(low, "proxyconnect") ||
		strings.Contains(raw, "代理認證") || strings.Contains(raw, "代理連線") {
		return NetProxyFailed
	}
	if strings.Contains(raw, "等待") && strings.Contains(raw, "超過") || strings.Contains(raw, "瀏覽器無法載入頁面") {
		return ExtPageTimeout
	}
	if strings.Contains(low, "mediafire") {
		if strings.Contains(low, "http 403") || strings.Contains(raw, "拒絕存取") {
			return NetForbidden
		}
		if strings.Contains(low, "http 404") {
			return NetNotFound
		}
		return ExtMediaFireFail
	}
	if strings.Contains(low, "yt-dlp") || strings.Contains(low, "ytdlp") {
		return ExtYtdlpFailed
	}
	if strings.Contains(low, "aria2") {
		return ExtAria2Failed
	}
	if strings.Contains(low, "telegraph") {
		return ExtTelegraphFail
	}
	if strings.Contains(raw, "插件") && strings.Contains(raw, "失敗") {
		return ExtPluginFailed
	}

	// ── 6. Rclone 上傳（UPL）──
	if strings.Contains(raw, "rclone 未配置") || strings.Contains(raw, "rclone.conf") ||
		strings.Contains(low, "didn't find section in config") || strings.Contains(raw, "找不到指定的 remote") {
		return UplNotConfigured
	}
	if strings.Contains(raw, "無法決定雲端資料夾名") || strings.Contains(raw, "無效的上傳遠端目標") {
		return UplInvalidTarget
	}
	if strings.Contains(low, "rclone") || phaseHint == "upload" || phaseHint == "uploading" {
		if strings.Contains(low, "401") || strings.Contains(low, "invalid_grant") || strings.Contains(low, "token expired") || strings.Contains(low, "unauthorized") || strings.Contains(low, "unauthenticated") {
			return UplAuthFailed
		}
		if strings.Contains(low, "quota") || strings.Contains(low, "rate limit") || strings.Contains(low, "429") || strings.Contains(low, "storage full") {
			return UplQuotaOrLimit
		}
		if strings.Contains(low, "no such file") || strings.Contains(raw, "找不到本地檔案") {
			return UplSourceMissing
		}
		if strings.Contains(low, "timeout") || strings.Contains(low, "connection reset") || strings.Contains(low, "eof") || strings.Contains(low, "temporarily") {
			return UplTransient
		}
		return UplFailed
	}

	// ── 7. 網路與 HTTP 狀態（NET）──
	if strings.Contains(low, "http 429") || strings.Contains(low, "too many requests") {
		return NetRateLimited
	}
	if strings.Contains(low, "http 403") || strings.Contains(low, "http 401") {
		return NetForbidden
	}
	if strings.Contains(low, "http 404") || strings.Contains(low, "http 410") {
		return NetNotFound
	}
	if strings.Contains(low, "http 500") || strings.Contains(low, "http 502") || strings.Contains(low, "http 503") || strings.Contains(low, "http 504") {
		return NetUpstream5xx
	}
	if strings.Contains(low, "http 416") || strings.Contains(raw, "content-range") {
		return NetRangeInvalid
	}
	if strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timeout") || strings.Contains(raw, "逾時") {
		return NetTimeout
	}
	if strings.Contains(low, "connection refused") || strings.Contains(low, "connection reset") ||
		strings.Contains(low, "no such host") || strings.Contains(low, "eof") || strings.Contains(low, "tls:") ||
		strings.Contains(raw, "連線中控失敗") || strings.Contains(raw, "http 請求失敗") {
		return NetConnection
	}

	// ── 8. 資料庫／檔案系統／任務通用 ──
	if strings.Contains(low, "sqlite") || strings.Contains(low, "database is locked") || strings.Contains(low, "sql logic error") {
		return SysDatabase
	}
	if strings.Contains(low, "permission denied") || strings.Contains(raw, "沒有寫入權限") {
		return DiskPermission
	}
	if strings.Contains(low, "no such file or directory") || strings.Contains(raw, "檔案不存在") {
		return DiskNotFound
	}
	if strings.Contains(raw, "重複任務") {
		return TaskDuplicate
	}
	if strings.Contains(raw, "狀態轉移非法") || strings.Contains(raw, "狀態已變更") {
		return TaskInvalidTransition
	}
	if strings.Contains(raw, "個項目失敗") {
		return TaskPartialFailed
	}

	// 依階段提示做精準兜底，避免全都退回模糊的 SysInternal
	switch strings.ToLower(strings.TrimSpace(phaseHint)) {
	case "download", "downloading", "failed_dl":
		if strings.Contains(low, "telegram") || strings.Contains(raw, "取回消息失敗") {
			return TGDownloadFailed
		}
		return NetConnection
	case "extract", "extracting", "failed_ex":
		return ArcFailed
	case "upload", "uploading", "failed_up":
		return UplFailed
	}

	return SysInternal
}
