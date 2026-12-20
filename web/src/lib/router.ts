// 前端路徑路由器：將每個功能頁面掛載到獨立 URL 目錄，
// 確保重新整理、書籤收藏、新分頁開啟與瀏覽器上一頁／下一頁皆能停留在對應頁面。

export type Page =
  | "dashboard"
  | "telegram"
  | "monitors"
  | "tasks"
  | "archives"
  | "uploads"
  | "automation"
  | "localfiles"
  | "nodes"
  | "settings"
  | "system"
  | "logs";

export const PAGE_PATHS: Record<Page, string> = {
  dashboard: "/",
  telegram: "/telegram",
  monitors: "/monitors",
  tasks: "/tasks",
  archives: "/archives",
  uploads: "/uploads",
  automation: "/automation",
  localfiles: "/local-files",
  nodes: "/nodes",
  settings: "/settings",
  system: "/system",
  logs: "/logs",
};

export const PAGE_TITLES: Record<Page, string> = {
  dashboard: "運行總覽",
  telegram: "Telegram",
  monitors: "頻道監聽",
  tasks: "任務",
  archives: "壓縮包與密碼",
  uploads: "遠端儲存",
  automation: "自動化與插件",
  localfiles: "本地檔案",
  nodes: "子節點集群（實驗性）",
  settings: "設定",
  system: "系統",
  logs: "日誌",
};

export interface ParsedRoute {
  page: Page;
  /** 主目錄之後的子路徑（不含開頭與結尾斜線，例如 /automation/parsers -> "parsers"） */
  subPath: string;
  /** 是否命中已知路由 */
  matched: boolean;
}

const SEGMENT_TO_PAGE: Record<string, Page> = {
  "": "dashboard",
  dashboard: "dashboard",
  telegram: "telegram",
  monitors: "monitors",
  tasks: "tasks",
  archives: "archives",
  uploads: "uploads",
  automation: "automation",
  "local-files": "localfiles",
  localfiles: "localfiles",
  nodes: "nodes",
  settings: "settings",
  system: "system",
  logs: "logs",
};

export function parseRoute(pathname: string): ParsedRoute {
  const trimmed = pathname.replace(/^\/+|\/+$/g, "");
  if (!trimmed) {
    return { page: "dashboard", subPath: "", matched: true };
  }
  const slashIdx = trimmed.indexOf("/");
  const first = (slashIdx >= 0 ? trimmed.slice(0, slashIdx) : trimmed).toLowerCase();
  const rest = slashIdx >= 0 ? trimmed.slice(slashIdx + 1) : "";
  const page = SEGMENT_TO_PAGE[first];
  if (!page) {
    return { page: "dashboard", subPath: "", matched: false };
  }
  return { page, subPath: rest, matched: true };
}

const ROUTE_EVENT = "tgarch:route";

export function navigatePath(path: string, replace = false) {
  const normalized = path.startsWith("/") ? path : `/${path}`;
  if (window.location.pathname !== normalized) {
    if (replace) {
      window.history.replaceState(null, "", normalized);
    } else {
      window.history.pushState(null, "", normalized);
    }
    window.dispatchEvent(new Event(ROUTE_EVENT));
  }
}

export function subscribeRoute(listener: () => void): () => void {
  window.addEventListener("popstate", listener);
  window.addEventListener(ROUTE_EVENT, listener);
  return () => {
    window.removeEventListener("popstate", listener);
    window.removeEventListener(ROUTE_EVENT, listener);
  };
}
