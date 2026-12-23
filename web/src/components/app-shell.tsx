import { ReactNode, useEffect, useState } from "react";
import {
  Archive,
  CloudUpload,
  Cpu,
  HardDrive,
  LayoutDashboard,
  ListTodo,
  LogOut,
  Menu,
  Monitor,
  Moon,
  Plug,
  Radio,
  ScrollText,
  Send,
  Server,
  SlidersHorizontal,
  Sparkles,
  Sun,
  X,
} from "lucide-react";
import { api } from "../api";
import { PAGE_PATHS, Page, navigatePath, parseRoute, subscribeRoute } from "../lib/router";
import { cn } from "../lib/utils";

export type { Page };
export type ThemePref = "system" | "light" | "dark";

interface NavEntry {
  key: string;
  page: Page;
  path: string;
  label: string;
  icon: typeof LayoutDashboard;
  /** 精確比對子路徑（例如 /automation/parsers 與 /automation/rules 拆成兩個入口） */
  matchSub?: string;
}

interface NavGroup {
  title: string;
  items: NavEntry[];
}

export const NAV_GROUPS: NavGroup[] = [
  {
    title: "工作台",
    items: [
      { key: "dashboard", page: "dashboard", path: PAGE_PATHS.dashboard, label: "運行總覽", icon: LayoutDashboard },
      { key: "tasks", page: "tasks", path: PAGE_PATHS.tasks, label: "任務", icon: ListTodo },
      { key: "monitors", page: "monitors", path: PAGE_PATHS.monitors, label: "頻道監聽", icon: Radio },
    ],
  },
  {
    title: "資源",
    items: [
      { key: "uploads", page: "uploads", path: PAGE_PATHS.uploads, label: "遠端儲存", icon: CloudUpload },
      { key: "archives", page: "archives", path: PAGE_PATHS.archives, label: "壓縮包與密碼", icon: Archive },
      { key: "localfiles", page: "localfiles", path: PAGE_PATHS.localfiles, label: "本地檔案", icon: HardDrive },
    ],
  },
  {
    title: "連接",
    items: [
      { key: "telegram", page: "telegram", path: PAGE_PATHS.telegram, label: "Telegram", icon: Send },
      { key: "automation", page: "automation", path: "/automation/rules", label: "自動化", icon: Sparkles, matchSub: "non-parsers" },
    ],
  },
  {
    title: "管理",
    items: [
      { key: "nodes", page: "nodes", path: PAGE_PATHS.nodes, label: "子節點集群（實驗性）", icon: Server },
      { key: "settings", page: "settings", path: PAGE_PATHS.settings, label: "設定", icon: SlidersHorizontal },
      { key: "parsers", page: "automation", path: "/automation/parsers", label: "解析器", icon: Plug, matchSub: "parsers" },
      { key: "system", page: "system", path: PAGE_PATHS.system, label: "系統", icon: Cpu },
      { key: "logs", page: "logs", path: PAGE_PATHS.logs, label: "日誌", icon: ScrollText },
    ],
  },
];

export function AppShell({
  page,
  onNavigate,
  themePref,
  onChangeTheme,
  onLogout,
  emergencySession = false,
  children,
}: {
  page: Page;
  onNavigate: (p: Page) => void;
  themePref: ThemePref;
  onChangeTheme: (next: ThemePref) => void;
  onLogout: () => void;
  emergencySession?: boolean;
  children: ReactNode;
}) {
  const [mobileOpen, setMobileOpen] = useState(false);
  const [connected, setConnected] = useState(true);
  const [currentSub, setCurrentSub] = useState(
    () => parseRoute(window.location.pathname).subPath.split("/")[0]?.toLowerCase() ?? "",
  );

  useEffect(() => {
    const syncSub = () => {
      setCurrentSub(parseRoute(window.location.pathname).subPath.split("/")[0]?.toLowerCase() ?? "");
    };
    syncSub();
    return subscribeRoute(syncSub);
  }, []);

  useEffect(() => {
    api
      .get<{ ok?: boolean }>("/api/auth/session")
      .then(() => setConnected(true))
      .catch(() => setConnected(false));
  }, []);

  const isActiveEntry = (item: NavEntry): boolean => {
    if (item.page !== page) return false;
    if (item.matchSub === "parsers") return currentSub === "parsers";
    if (item.matchSub === "non-parsers") return currentSub !== "parsers";
    return true;
  };

  const currentLabel =
    NAV_GROUPS.flatMap((g) => g.items).find((item) => isActiveEntry(item))?.label ??
    "omniarchive";

  const sidebarContent = (
    <div className="flex h-full flex-col justify-between bg-panel text-main select-none">
      <div className="flex min-h-0 flex-1 flex-col">
        {/* 頂部品牌識別 */}
        <div className="flex h-16 shrink-0 items-center justify-between px-4">
          <a
            href={PAGE_PATHS.dashboard}
            onClick={(e) => {
              if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                return;
              }
              e.preventDefault();
              onNavigate("dashboard");
              setMobileOpen(false);
            }}
            className="flex items-center gap-2.5"
          >
            <div className="flex h-8 w-8 items-center justify-center rounded-lg bg-btn text-xs font-bold tracking-tight text-btn-text shadow-xs">
              OA
            </div>
            <span className="text-sm font-semibold tracking-wide text-main">
              OmniArchive
            </span>
          </a>
          <button
            type="button"
            onClick={() => setMobileOpen(false)}
            className="rounded-md p-1 text-dim hover:bg-panel2 hover:text-main lg:hidden"
            aria-label="關閉側邊欄"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* 分組導覽 */}
        <nav className="flex-1 space-y-5 overflow-y-auto px-3 pb-4 pt-1">
          {NAV_GROUPS.map((group) => (
            <div key={group.title} className="space-y-1">
              <div className="px-3 pb-1 text-[11px] font-medium tracking-wider text-dim">
                {group.title}
              </div>
              {group.items.map((item) => {
                const Icon = item.icon;
                const active = isActiveEntry(item);
                return (
                  <a
                    key={item.key}
                    href={item.path}
                    onClick={(e) => {
                      if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                        return;
                      }
                      e.preventDefault();
                      if (item.matchSub) {
                        navigatePath(item.path);
                      } else {
                        onNavigate(item.page);
                      }
                      setMobileOpen(false);
                    }}
                    aria-current={active ? "page" : undefined}
                    className={cn(
                      "flex w-full items-center gap-2.5 rounded-lg px-3 py-2 text-[13px] font-medium transition-all",
                      active
                        ? "bg-btn text-btn-text shadow-xs"
                        : "text-soft hover:bg-panel2 hover:text-main",
                    )}
                  >
                    <Icon
                      className={cn(
                        "h-4 w-4 shrink-0",
                        active ? "text-btn-text" : "text-dim",
                      )}
                    />
                    <span className="truncate">{item.label}</span>
                  </a>
                );
              })}
            </div>
          ))}
        </nav>
      </div>

      {/* 底部系統狀態、三態外觀與登出 */}
      <div className="shrink-0 space-y-3 border-t border-line px-4 py-3.5 text-xs">
        <div className="flex items-center gap-2 text-soft">
          <span
            className={cn(
              "h-2 w-2 rounded-full",
              connected ? "bg-emerald-500" : "bg-amber-500",
            )}
          />
          <span>{connected ? "管理介面已連接" : "會話驗證中"}</span>
        </div>

        <div className="flex items-center justify-between gap-2">
          <span className="text-soft">外觀</span>
          <div className="inline-flex items-center rounded-lg border border-line bg-panel2/80 p-0.5">
            {(
              [
                { value: "system", label: "跟隨系統", icon: Monitor },
                { value: "light", label: "淺色模式", icon: Sun },
                { value: "dark", label: "深色模式", icon: Moon },
              ] as { value: ThemePref; label: string; icon: typeof Sun }[]
            ).map((opt) => {
              const Icon = opt.icon;
              const active = themePref === opt.value;
              return (
                <button
                  key={opt.value}
                  type="button"
                  title={opt.label}
                  aria-label={opt.label}
                  onClick={() => onChangeTheme(opt.value)}
                  className={cn(
                    "inline-flex h-6 w-7 cursor-pointer items-center justify-center rounded-md transition-colors",
                    active
                      ? "bg-panel text-main shadow-xs ring-1 ring-black/5 dark:ring-white/10"
                      : "text-dim hover:text-main",
                  )}
                >
                  <Icon className="h-3.5 w-3.5" />
                </button>
              );
            })}
          </div>
        </div>

        <button
          type="button"
          onClick={onLogout}
          className="flex w-full cursor-pointer items-center justify-center gap-1.5 rounded-lg border border-line bg-panel2/50 py-1.5 text-xs text-soft transition-colors hover:bg-panel2 hover:text-main"
        >
          <LogOut className="h-3.5 w-3.5" />
          <span>登出管理介面</span>
        </button>
      </div>
    </div>
  );

  return (
    <div className="flex min-h-screen bg-app text-main">
      {/* 桌面固定側邊欄（隨淺／深色主題自適應） */}
      <aside className="hidden w-56 shrink-0 border-r border-line bg-panel lg:block">
        <div className="sticky top-0 h-screen">{sidebarContent}</div>
      </aside>

      {/* 行動裝置側邊欄抽屜 */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div
            className="fixed inset-0 bg-black/60 backdrop-blur-[1px]"
            onClick={() => setMobileOpen(false)}
          />
          <aside className="relative z-10 w-60 shadow-2xl">
            {sidebarContent}
          </aside>
        </div>
      )}

      {/* 主內容區 */}
      <div className="flex min-w-0 flex-1 flex-col">
        {/* 行動裝置頂欄（桌面版隱藏以提供 SaveAny-Bot 式的寬敞視野） */}
        <header className="sticky top-0 z-30 flex h-13 items-center justify-between border-b border-line bg-panel/95 px-4 backdrop-blur lg:hidden">
          <div className="flex items-center gap-2.5">
            <button
              type="button"
              onClick={() => setMobileOpen(true)}
              className="rounded-md p-1.5 text-soft hover:bg-panel2 hover:text-main"
              aria-label="開啟導覽列"
            >
              <Menu className="h-5 w-5" />
            </button>
            <h2 className="text-sm font-semibold text-main">{currentLabel}</h2>
          </div>
        </header>

        {emergencySession && (
          <div className="border-b border-amber-500/40 bg-amber-500/10 px-5 py-2.5 text-center text-xs text-amber-800 dark:text-amber-200 lg:px-10">
            目前為 CLI 應急登入工作階段，修復 SSO 後建議登出並改回 SSO 登入。
          </div>
        )}
        <main className="mx-auto w-full max-w-6xl flex-1 px-5 py-7 lg:px-10 lg:py-8">
          {children}
        </main>
      </div>
    </div>
  );
}
