// API client：統一處理 Cookie credentials、CSRF header 與錯誤格式。
// 會話以 HttpOnly Cookie 承載（JS 不可讀）；CSRF token 存於可讀 cookie，
// 狀態變更請求時附帶 X-CSRF-Token（雙重驗證，架構 §7.1）。

function getCookie(name: string): string {
  const match = document.cookie.match(new RegExp(`(?:^|; )${name}=([^;]*)`));
  return match ? decodeURIComponent(match[1]) : "";
}

export interface ErrorCodeMeta {
  code: string;
  category: string;
  http_status: number;
  retryable: boolean;
  resume_action: string;
  title: string;
  description: string;
}

export class ApiError extends Error {
  status: number;
  code: string;
  errorCode: string;
  category?: string;
  retryable?: boolean;
  resumeAction?: string;
  title?: string;
  rawMessage: string;
  constructor(
    status: number,
    code: string,
    message: string,
    extra?: {
      errorCode?: string;
      category?: string;
      retryable?: boolean;
      resumeAction?: string;
      title?: string;
    },
  ) {
    const ec = extra?.errorCode || "";
    const formatted =
      ec && !message.includes(ec) ? `[${ec}] ${message}` : message;
    super(formatted);
    this.status = status;
    this.code = code;
    this.errorCode = ec;
    this.category = extra?.category;
    this.retryable = extra?.retryable;
    this.resumeAction = extra?.resumeAction;
    this.title = extra?.title;
    this.rawMessage = message;
  }
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {};
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  // 狀態變更請求附帶 CSRF token
  if (method !== "GET" && method !== "HEAD") {
    const csrf = getCookie("tgarch_csrf");
    if (csrf) headers["X-CSRF-Token"] = csrf;
  }

  const res = await fetch(path, {
    method,
    headers,
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body),
  });

  if (!res.ok) {
    let code = "ERROR";
    let message = `HTTP ${res.status}`;
    let errorCode = "";
    let category: string | undefined;
    let retryable: boolean | undefined;
    let resumeAction: string | undefined;
    let title: string | undefined;
    try {
      const data = await res.json();
      if (data?.error) {
        code = data.error.code ?? code;
        message = data.error.message ?? message;
        errorCode = data.error.error_code ?? "";
        category = data.error.category;
        retryable = typeof data.error.retryable === "boolean" ? data.error.retryable : undefined;
        resumeAction = data.error.resume_action;
        title = data.error.title;
      }
    } catch {
      // 非 JSON 回應，保留 HTTP 狀態
    }
    if (res.status === 401 && path !== "/api/auth/login") {
      window.dispatchEvent(new Event("tgarch:unauthorized"));
    }
    throw new ApiError(res.status, code, message, {
      errorCode,
      category,
      retryable,
      resumeAction,
      title,
    });
  }
  return (await res.json()) as T;
}

let errorCodeMapPromise: Promise<Record<string, ErrorCodeMeta>> | null = null;

/** 載入並快取後端標準錯誤碼字典（GET /api/error-codes）。 */
export function loadErrorCodeMap(): Promise<Record<string, ErrorCodeMeta>> {
  if (!errorCodeMapPromise) {
    errorCodeMapPromise = api
      .get<{ items: ErrorCodeMeta[] }>("/api/error-codes")
      .then((res) => {
        const map: Record<string, ErrorCodeMeta> = {};
        for (const item of res.items ?? []) {
          map[item.code] = item;
        }
        return map;
      })
      .catch(() => {
        // 失敗時清除快取以便登入後或下次自動重試
        errorCodeMapPromise = null;
        return {};
      });
  }
  return errorCodeMapPromise;
}

export const api = {
  get: async <T>(path: string) => {
    const data = await request<T>("GET", path);
    // 後端列表欄位防禦：任何 items 欄位為 null 時歸一為空陣列
    if (data && typeof data === "object" && (data as any).items === null) {
      (data as any).items = [];
    }
    return data;
  },
  post: <T>(path: string, body?: unknown) => request<T>("POST", path, body ?? {}),
  put: <T>(path: string, body: unknown) => request<T>("PUT", path, body),
  del: <T>(path: string) => request<T>("DELETE", path),
};

// ── 類型定義（與後端 DTO 對應）──

export interface Task {
  id: number;
  type: string;
  peer_type: string;
  peer_id: number;
  title: string;
  status: string;
  phase: string;
  total_items: number;
  done_items: number;
  failed_items: number;
  total_bytes: number;
  done_bytes: number;
  /** 上傳階段真實進度（uploads 表統計）；DoneItems 在下載完成即計滿。 */
  uploaded_items: number;
  upload_total_items: number;
  /** 本任務下載所用的賬號卡片 ID（0 = 單賬號模式或未分流）。 */
  account_id: number;
  /** 承接此任務的子節點 ID（空 = 中控本機）。 */
  assigned_node_id?: string;
  /** 子節點租約截止時間（UTC 毫秒）。 */
  lease_until?: number;
  error: string;
  error_code?: string;
  attempts: number;
  created_at: number;
}

/** Telegram 賬號卡片（多賬號管理與下載分流）。 */
export interface Account {
  id: number;
  label: string;
  phone?: string;
  tg_user_id: number;
  name?: string;
  username?: string;
  enabled: boolean;
  /** 該帳號手動分配的唯一執行節點 ID（空 = 中控本機）。 */
  bound_node_id?: string;
  has_own_credentials: boolean;
  last_used_at: number;
  created_at: number;
}

/** GET /api/tasks/{id} 的完整視圖（列表介面只有上面的欄位）。 */
export interface TaskDetail extends Task {
  config?: Record<string, unknown>;
  fingerprint?: string;
  started_at?: number;
  completed_at?: number;
}

export interface BoundAccountBrief {
  id: number;
  label: string;
  phone?: string;
  username?: string;
  enabled: boolean;
}

export interface WorkerNode {
  id: string;
  name: string;
  status: "online" | "offline" | "draining" | "disabled" | string;
  version: string;
  os_arch: string;
  ip_addr: string;
  tags: string[];
  capabilities: string[];
  max_concurrent: number;
  running_count: number;
  free_bytes: number;
  total_bytes: number;
  pending_command?: string;
  last_error?: string;
  last_heartbeat_at: number;
  created_at: number;
  updated_at: number;
  bound_accounts: BoundAccountBrief[];
}

export interface NodesListResponse {
  nodes: WorkerNode[];
  local_worker_enabled: boolean;
  server_version: string;
  summary: {
    total_nodes: number;
    online_nodes: number;
    total_slots: number;
    running_count: number;
    free_bytes: number;
  };
}

export interface EnrollTokenResponse {
  token: string;
  node_name: string;
  tags: string[];
  max_concurrent: number;
  expires_at: number;
  master_url: string;
  script_url: string;
  install_command: string;
}

export interface ChatRow {
  peer_ref: string;
  type: string;
  id: number;
  title: string;
  username: string;
  kind: string;
  last_synced_at: number;
}

export interface TaskItem {
  id: number;
  peer_type?: string;
  peer_id?: number;
  message_id: number;
  status: string;
  file_name: string;
  file_size: number;
  skip_reason: string;
  error: string;
  error_code?: string;
  media_type?: string;
  local_path?: string;
  extracted_dir?: string;
  /** 非 Telegram 來源的下載位址（Telegraph 圖片） */
  source_url?: string;
  /** 歸檔產出的元資料 Sidecar JSON 內容 */
  metadata_json?: string;
}

export interface PasswordRow {
  id: number;
  label: string;
  password: string;
  success_count: number;
  last_used_at: number;
  created_at: number;
}

export interface UploadRow {
  id: number;
  task_id: number;
  remote_name: string;
  remote_path: string;
  status: string;
  bytes_total: number;
  bytes_done: number;
  speed_bps: number;
  error: string;
  error_code?: string;
  attempts: number;
}

export interface RcloneFieldView {
  key: string;
  value: string;
  sensitive: boolean;
  obscure: boolean;
  has_value: boolean;
}

export interface RcloneRemoteView {
  name: string;
  type: string;
  fields: RcloneFieldView[];
}

export interface RcloneConfigSnapshot {
  config_mode: string;
  config_path: string;
  exists: boolean;
  editable: boolean;
  encrypted: boolean;
  notice?: string;
  remotes: RcloneRemoteView[];
}

export interface RcloneTestResult {
  ok: boolean;
  latency_ms: number;
  entries: number;
  error?: string;
  error_code?: string;
}

export interface RcloneRawConfig {
  config_path: string;
  exists: boolean;
  content: string;
}

export interface LocalFileRow {
  id: number;
  /** "file" = 媒體檔；"dir" = 解壓產物目錄（負 ID 避免與 files 衝突） */
  kind?: string;
  media_key: string;
  file_name: string;
  local_path: string;
  effective_path: string;
  folder: string;
  file_size: number;
  upload_status: string;
  remote_name: string;
  remote_path: string;
  exists: boolean;
  /** 存在、安全、未被使用且尚未上傳；僅 include_unuploaded+confirm_unuploaded 可刪 */
  unuploaded?: boolean;
  deletable: boolean;
  reason: string;
}

export interface LocalFolderSummary {
  name: string;
  total_count: number;
  total_bytes: number;
  existing_count: number;
  existing_bytes: number;
  uploaded_count: number;
  uploaded_bytes: number;
  unuploaded_count: number;
  unuploaded_bytes: number;
  deletable_count: number;
  deletable_bytes: number;
  uploading_count: number;
  upload_status: "uploaded" | "partial" | "uploading" | "none" | string;
}

export interface LocalFileList {
  items: LocalFileRow[];
  folders: string[];
  folder_summaries?: LocalFolderSummary[];
  total_count: number;
  total_bytes: number;
  deletable_count: number;
  deletable_bytes: number;
  unuploaded_count?: number;
  unuploaded_bytes?: number;
}

export interface CleanupSkip {
  id: number;
  path: string;
  reason: string;
}

export interface CleanupResult {
  dry_run: boolean;
  deleted: number;
  freed_bytes: number;
  candidates: LocalFileRow[];
  skipped: CleanupSkip[];
  errors: string[];
  confirm_sent: boolean;
}

export interface MonitorRow {
  id: number;
  peer_type: string;
  peer_id: number;
  title: string;
  username: string;
  enabled: boolean;
  interval_seconds: number;
  last_message_id: number;
  dest_name: string;
  target_remote: string;
  auto_upload: boolean;
  keep_local: boolean;
  extract: boolean;
  password_mode: string;
  password_ids: number[];
  media_kinds: string[];
  message_regex?: string;
  realtime?: boolean;
  last_checked_at: number;
  last_task_id: number;
  last_error: string;
  created_at: number;
  updated_at: number;
}

export interface LogRow {
  id: number;
  ts: number;
  level: string;
  task_id: number;
  type: string;
  payload: any;
}

export interface Stats {
  tasks_total: number;
  tasks_active: number;
  tasks_completed: number;
  tasks_cancelled?: number;
  tasks_failed: number;
  chats: number;
  messages: number;
  files: number;
  files_uploaded: number;
  upload_speed_bps: number;
  disk_free_bytes: number;
  session: boolean;
}

export interface RoutingRule {
  id: number;
  name: string;
  enabled: boolean;
  priority: number;
  rule_type: "filename_regex" | "message_regex" | "is_album" | string;
  pattern: string;
  target_remote: string;
  target_path: string;
  extract: boolean;
  keep_local: boolean;
  stream: boolean;
  created_at: number;
  updated_at: number;
}

export interface RemoteEntry {
  name: string;
  path: string;
  size: number;
  is_dir: boolean;
  mod_time?: string;
  mime_type?: string;
}

export interface ParserPluginRow {
  id: number;
  name: string;
  version: string;
  description: string;
  author: string;
  enabled: boolean;
  script: string;
  created_at: number;
  updated_at: number;
}

export interface ParserResource {
  url: string;
  filename: string;
  mime_type?: string;
  headers?: Record<string, string>;
}

export interface ParseResult {
  plugin: string;
  site: string;
  url: string;
  title: string;
  resources: ParserResource[];
}

export interface HelperBotRow {
  id: number;
  name: string;
  username: string;
  enabled: boolean;
  last_used_at: number;
  created_at: number;
  updated_at?: number;
}

export interface WebhookRow {
  id: number;
  name: string;
  kind: "webhook" | "exec" | string;
  target: string;
  has_secret: boolean;
  events: string[];
  enabled: boolean;
  created_at: number;
  updated_at: number;
}

export interface BotConfigView {
  enabled: boolean;
  token_set: boolean;
  allowed_users: number[];
  notify_enabled: boolean;
}

export interface UpdateCheckResult {
  current_version: string;
  latest_version: string;
  update_available: boolean;
  asset_name: string;
  download_url?: string;
  sha256?: string;
  release_url?: string;
  release_notes?: string;
  published_at?: string;
  can_apply: boolean;
  reason?: string;
}

export function humanBytes(n: number): string {
  if (!n) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(i > 0 ? 1 : 0)} ${units[i]}`;
}

export function fmtTime(ms: number): string {
  if (!ms) return "-";
  return new Date(ms).toLocaleString("zh-TW", { hour12: false });
}

export function fmtUnix(sec: number): string {
  if (!sec) return "-";
  return fmtTime(sec * 1000);
}

export const STATUS_COLORS: Record<string, string> = {
  pending: "text-soft",
  scanning: "text-sky-400",
  downloading: "text-sky-400",
  extracting: "text-violet-400",
  uploading: "text-amber-400",
  completed: "text-emerald-400",
  failed: "text-red-400",
  paused: "text-yellow-400",
  cancelled: "text-dim",
};
