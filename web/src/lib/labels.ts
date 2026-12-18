// 統一介面顯示標籤：將後端英文枚舉值轉為繁體中文，避免畫面殘留英文狀態碼。

export const TASK_TYPE_LABELS: Record<string, string> = {
  media_download: "媒體下載",
  archive: "壓縮包",
  telegraph: "Telegraph 圖集",
  upload: "補上傳",
  transfer: "跨雲互傳",
  ytdlp: "yt-dlp 音視頻",
  direct_link: "HTTP 直鏈",
  aria2: "Aria2 下載",
  mediafire: "MediaFire 下載",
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
};

export const LOG_LEVEL_LABELS: Record<string, string> = {
  info: "資訊",
  warn: "警告",
  error: "錯誤",
};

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
