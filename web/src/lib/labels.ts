// 統一介面顯示標籤：將後端英文枚舉值、設定鍵名與事件代碼轉為繁體中文，避免畫面殘留英文。

export const TASK_TYPE_LABELS: Record<string, string> = {
  media_download: "媒體下載",
  archive: "壓縮包",
  telegraph: "Telegraph 圖集",
  upload: "補上傳",
  transfer: "跨雲互傳",
  ytdlp: "yt-dlp 音視頻",
  direct_link: "HTTP 直鏈",
  aria2: "Aria2 Next 下載",
  mediafire: "MediaFire 下載",
  local_process: "本地解壓／上傳",
};

export const PHASE_LABELS: Record<string, string> = {
  scan: "掃描",
  scanning: "掃描",
  download: "下載",
  downloading: "下載",
  extract: "解壓",
  extracting: "解壓",
  upload: "上傳",
  uploading: "上傳",
};

export const STATUS_LABELS: Record<string, string> = {
  pending: "待處理",
  scanning: "掃描中",
  downloading: "下載中",
  extracting: "解壓中",
  uploading: "上傳中",
  downloaded: "已下載",
  extracted: "已解壓",
  paused: "已暫停",
  completed: "已完成",
  done: "已完成",
  success: "成功",
  failed: "失敗",
  failed_dl: "下載失敗",
  failed_ex: "解壓失敗",
  failed_up: "上傳失敗",
  wrong_password: "密碼錯誤",
  cancelled: "已取消",
  skipped: "已跳過",
  none: "未上傳",
  uploaded: "已上傳",
  enabled: "啟用中",
  disabled: "已停用",
  online: "在線",
  offline: "離線",
  draining: "排空中",
};

export const LOG_LEVEL_LABELS: Record<string, string> = {
  info: "資訊",
  warn: "警告",
  error: "錯誤",
};

export const TASK_CONFIG_LABELS: Record<string, string> = {
  target_remote: "上傳目標",
  auto_upload: "自動上傳",
  keep_local: "保留本機檔案",
  dest_name: "保存資料夾",
  remote_folder: "雲端資料夾",
  extract: "自動解壓",
  password_mode: "密碼模式",
  password_ids: "選用密碼編號",
  manual_password_count: "手動密碼數",
  delete_archive_after_extract: "解壓後刪除壓縮包",
  max_extract_size: "解壓大小上限",
  max_file_count: "解壓檔案數上限",
  retry_item_id: "單筆重試項目",
  stream: "流式直傳",
  save_metadata: "儲存元資料",
  conflict_policy: "同名衝突策略",
  filename_template: "檔名模板",
  source_remote: "來源遠端",
  transfer_filter: "互傳過濾規則",
  proxy_mode: "代理模式",
  proxy_id: "選用代理",
  mediafire_engine: "MediaFire 下載引擎",
  mediafire_chrome_mode: "Chrome 下載方式",
  ytdlp_format: "下載格式",
  extract_audio: "僅抽取音訊",
  audio_format: "音訊格式",
  ytdlp_args: "額外參數",
  headers: "自訂請求標頭",
  node_policy: "執行節點策略",
  target_node_id: "指定執行節點",
  target_tags: "目標節點標籤",
  target_account_id: "指定執行帳號",
};

export const MEDIA_TYPE_LABELS: Record<string, string> = {
  photo: "圖片",
  video: "影片",
  animation: "動圖",
  audio: "音訊",
  voice: "語音",
  document: "文件",
  archive: "壓縮包",
  sticker: "貼圖",
};

export const PEER_TYPE_LABELS: Record<string, string> = {
  channel: "頻道",
  chat: "群組",
  supergroup: "超級群組",
  user: "私聊",
  telegraph: "Telegraph 頁面",
  external: "外部連結",
  transfer: "跨雲互傳",
  local: "本地檔案",
  extracted: "解壓產物",
};

export const SKIP_REASON_LABELS: Record<string, string> = {
  duplicate: "重複檔案（已略過）",
  duplicate_content: "內容相同（去重沿用）",
  conflict_skip: "同名檔案已存在（略過）",
  not_an_archive: "非壓縮檔格式",
  media_removed: "原訊息媒體已刪除",
  password_candidates_exhausted: "密碼候選已全部嘗試失敗",
  extracted_expanded: "已解壓並展開上傳項目",
  multipart_secondary: "分卷壓縮包續卷（已隨首卷合併解壓）",
};

export const RULE_TYPE_LABELS: Record<string, string> = {
  filename_regex: "檔名正則",
  message_regex: "訊息正文正則",
  is_album: "是否相冊組",
};

export const WEBHOOK_KIND_LABELS: Record<string, string> = {
  webhook: "HTTP 通知",
  exec: "本機腳本",
};

export const WEBHOOK_EVENT_LABELS: Record<string, string> = {
  task_completed: "任務完成",
  task_failed: "任務失敗",
  task_paused: "任務暫停",
  monitor_triggered: "頻道監聽觸發",
};

export const EVENT_TYPE_LABELS: Record<string, string> = {
  task_status: "任務狀態變更",
  local_cleanup: "本地檔案清理",
  rclone_config: "遠端儲存設定",
  upload_adaptive: "上傳參數自動適配",
  mediafire_stage: "MediaFire 下載階段",
  chrome_install: "Chrome 模組安裝",
  auth_password_changed: "管理員密碼變更",
  NODE_CLAIMED: "子節點領單",
  AGENT_INIT_FAILED: "子節點初始化失敗",
};

export const NODE_POLICY_LABELS: Record<string, string> = {
  auto: "自動均衡（所有可用節點）",
  local: "僅中控本機執行",
  pin: "指定子節點執行",
  tag: "依節點標籤匹配",
};

export const NODE_CAPABILITY_LABELS: Record<string, string> = {
  http: "HTTP",
  rclone: "Rclone",
  "7z": "7-Zip",
  ytdlp: "yt-dlp",
  chrome: "Chrome",
};

export const LOGIN_STATE_LABELS: Record<string, string> = {
  awaiting_code: "等待輸入驗證碼",
  awaiting_password: "等待輸入二階段密碼",
  qr_pending: "等待手機掃描二維碼",
  authorized: "授權成功",
  failed: "登入失敗",
};

export const RCLONE_ACTION_LABELS: Record<string, string> = {
  create: "新增遠端",
  update: "更新遠端",
  delete: "刪除遠端",
  save_raw: "儲存原始配置",
};

export const PROXY_MODE_SHORT_LABELS: Record<string, string> = {
  direct: "直連（不走代理）",
  resolve_only: "僅解析走代理，下載轉直連",
  all: "解析與下載全程走代理",
};

export const MEDIAFIRE_ENGINE_LABELS: Record<string, string> = {
  chrome: "Chrome 瀏覽器",
  auto: "自動（HTTP 優先）",
  http: "僅 HTTP",
};

export const MEDIAFIRE_CHROME_MODE_LABELS: Record<string, string> = {
  browser: "Chrome 直接下載",
  hybrid: "取直鏈後 HTTP 下載",
};

export const CONFLICT_POLICY_LABELS: Record<string, string> = {
  rename: "自動重命名",
  overwrite: "覆蓋既有檔案",
  skip: "跳過已存在檔案",
};

export const PASSWORD_MODE_LABELS: Record<string, string> = {
  none: "不使用密碼",
  vault: "密碼庫",
  manual: "手動輸入",
  mixed: "手動輸入＋密碼庫",
};

export const ERROR_CATEGORY_LABELS: Record<string, string> = {
  sys: "系統",
  auth: "認證授權",
  task: "任務狀態",
  node: "子節點調度",
  net: "網路與代理",
  tg: "Telegram",
  ext: "外部下載",
  arc: "壓縮包解壓",
  upl: "雲端上傳",
  disk: "磁碟與檔案",
};

export const RESUME_ACTION_LABELS: Record<string, string> = {
  retry_backoff: "退避後重試",
  resume_part: "保留 .part 斷點續傳",
  restart_download: "重新下載（不沿用舊暫存）",
  refresh_and_resume: "重新解析直鏈／檔案參照後續傳",
  wait_flood: "等待限流冷卻後自動續跑",
  switch_proxy: "切換出口代理或節點後重試",
  switch_account: "切換其他 Telegram 帳號",
  change_password: "保留已下載檔案，更換密碼重試解壓",
  check_space: "清理磁碟空間後恢復續跑",
  check_config: "檢查工具或設定後重試",
  reauth: "重新登入或更新授權憑證",
  reassign_node: "改派其他健康節點接手",
  manual: "人工檢視錯誤詳情",
  abort: "永久錯誤（不可自動重試）",
};

export function errorCategoryLabel(cat?: string): string {
  if (!cat) return "-";
  return ERROR_CATEGORY_LABELS[cat] ?? cat;
}

export function resumeActionLabel(action?: string): string {
  if (!action) return "-";
  return RESUME_ACTION_LABELS[action] ?? action;
}

export function taskTypeLabel(t: string): string {
  return TASK_TYPE_LABELS[t] ?? (t || "-");
}

export function phaseLabel(p: string): string {
  return PHASE_LABELS[p] ?? p;
}

export function statusLabel(s: string): string {
  return STATUS_LABELS[s] ?? (s || "-");
}

export function logLevelLabel(l: string): string {
  return LOG_LEVEL_LABELS[l] ?? l.toUpperCase();
}

export function taskConfigLabel(key: string): string {
  return TASK_CONFIG_LABELS[key] ?? key;
}

export function mediaTypeLabel(t: string): string {
  return MEDIA_TYPE_LABELS[t] ?? (t || "-");
}

export function peerTypeLabel(t: string): string {
  return PEER_TYPE_LABELS[t] ?? (t || "-");
}

export function formatPeerSource(peerType?: string, peerID?: number): string {
  const pt = (peerType || "").trim();
  if (!pt) return "-";
  if (pt === "telegraph" || pt === "external" || pt === "transfer" || pt === "local") {
    return peerTypeLabel(pt);
  }
  const label = peerTypeLabel(pt);
  return peerID ? `${label} #${peerID}` : label;
}

export function skipReasonLabel(reason: string): string {
  return SKIP_REASON_LABELS[reason] ?? reason;
}

export function ruleTypeLabel(t: string): string {
  return RULE_TYPE_LABELS[t] ?? t;
}

export function webhookKindLabel(k: string): string {
  return WEBHOOK_KIND_LABELS[k] ?? k;
}

export function webhookEventLabel(ev: string): string {
  return WEBHOOK_EVENT_LABELS[ev] ?? ev;
}

export function eventTypeLabel(t: string): string {
  return EVENT_TYPE_LABELS[t] ?? t;
}
