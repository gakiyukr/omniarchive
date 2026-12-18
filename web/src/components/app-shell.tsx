import { ReactNode, useEffect, useState } from "react";
import { Button } from "@heroui/react/button";
import {
  Archive,
  CloudUpload,
  HardDrive,
  LayoutDashboard,
  ListTodo,
  LogOut,
  Menu,
  Moon,
  Radio,
  ScrollText,
  Send,
  Settings,
  Sparkles,
  Sun,
  UserCheck,
  X,
} from "lucide-react";
import { api } from "../api";
import { PAGE_PATHS, Page } from "../lib/router";
import { cn } from "../lib/utils";

export type { Page };

export const NAV_ITEMS: { key: Page; label: string; icon: typeof LayoutDashboard }[] = [
  { key: "dashboard", label: "總覽", icon: LayoutDashboard },
  { key: "telegram", label: "Telegram", icon: Send },
  { key: "monitors", label: "頻道監聽", icon: Radio },
  { key: "tasks", label: "任務", icon: ListTodo },
  { key: "archives", label: "壓縮包與密碼", icon: Archive },
  { key: "uploads", label: "上傳", icon: CloudUpload },
  { key: "automation", label: "自動化與插件", icon: Sparkles },
  { key: "localfiles", label: "本地檔案", icon: HardDrive },
  { key: "settings", label: "設定", icon: Settings },
  { key: "logs", label: "日誌", icon: ScrollText },
];

export function AppShell({
  page,
  onNavigate,
  theme,
  onToggleTheme,
  onLogout,
  children,
}: {
  page: Page;
  onNavigate: (p: Page) => void;
  theme: "light" | "dark";
  onToggleTheme: () => void;
  onLogout: () => void;
  children: ReactNode;
}) {
  const [mobileOpen, setMobileOpen] = useState(false);
  const [sessionLabel, setSessionLabel] = useState("管理員");

  useEffect(() => {
    api
      .get<{ ok?: boolean; expires_at?: number }>("/api/auth/session")
      .then((s) => {
        if (s?.expires_at) {
          setSessionLabel("已驗證會話");
        }
      })
      .catch(() => {});
  }, []);

  const currentNav = NAV_ITEMS.find((n) => n.key === page);

  const sidebarContent = (
    <div className="flex h-full flex-col justify-between">
      <div>
        <div className="flex h-14 items-center justify-between border-b border-line px-4">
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
            <div className="flex h-7 w-7 items-center justify-center rounded-lg bg-btn text-xs font-bold text-btn-text">
              TG
            </div>
            <span className="text-sm font-semibold tracking-wide text-main">
              tg-archive
            </span>
          </a>
          <button
            type="button"
            onClick={() => setMobileOpen(false)}
            className="rounded-md p-1 text-dim hover:text-main lg:hidden"
            aria-label="關閉側邊欄"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <nav className="space-y-1 p-3">
          {NAV_ITEMS.map((item) => {
            const Icon = item.icon;
            const active = page === item.key;
            const href = PAGE_PATHS[item.key];
            return (
              <a
                key={item.key}
                href={href}
                onClick={(e) => {
                  // 保留 Ctrl/Cmd/Shift/中鍵原生「開新分頁」行為，一般左鍵走 SPA 無刷新導覽
                  if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                    return;
                  }
                  e.preventDefault();
                  onNavigate(item.key);
                  setMobileOpen(false);
                }}
                aria-current={active ? "page" : undefined}
                className={cn(
                  "flex w-full items-center gap-2.5 rounded-lg px-3 py-2 text-sm font-medium transition-colors",
                  active
                    ? "bg-btn text-btn-text"
                    : "text-soft hover:bg-panel2 hover:text-main",
                )}
              >
                <Icon className="h-4 w-4 shrink-0" />
                <span>{item.label}</span>
              </a>
            );
          })}
        </nav>
      </div>

      <div className="border-t border-line p-3">
        <div className="flex items-center justify-between rounded-lg bg-panel2/60 px-3 py-2 text-xs">
          <div className="flex items-center gap-2 text-soft">
            <UserCheck className="h-3.5 w-3.5 text-dim" />
            <span>{sessionLabel}</span>
          </div>
          <button
            type="button"
            onClick={onLogout}
            title="登出"
            className="rounded p-1 text-dim transition-colors hover:bg-panel2h hover:text-main"
          >
            <LogOut className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>
    </div>
  );

  return (
    <div className="flex min-h-screen bg-app text-main">
      {/* 桌面側邊欄 */}
      <aside className="hidden w-56 shrink-0 border-r border-line bg-panel lg:block">
        <div className="sticky top-0 h-screen">{sidebarContent}</div>
      </aside>

      {/* 行動裝置側邊欄遮罩 */}
      {mobileOpen && (
        <div className="fixed inset-0 z-50 flex lg:hidden">
          <div
            className="fixed inset-0 bg-black/50"
            onClick={() => setMobileOpen(false)}
          />
          <aside className="relative z-10 w-60 border-r border-line bg-panel">
            {sidebarContent}
          </aside>
        </div>
      )}

      {/* 主內容區 */}
      <div className="flex min-w-0 flex-1 flex-col">
        <header className="sticky top-0 z-30 flex h-14 items-center justify-between border-b border-line bg-panel/90 px-4 backdrop-blur lg:px-6">
          <div className="flex items-center gap-3">
            <button
              type="button"
              onClick={() => setMobileOpen(true)}
              className="rounded-md p-1.5 text-soft hover:bg-panel2 hover:text-main lg:hidden"
              aria-label="開啟導覽列"
            >
              <Menu className="h-5 w-5" />
            </button>
            <h2 className="text-sm font-medium text-main">
              {currentNav?.label ?? "控制台"}
            </h2>
          </div>

          <div className="flex items-center gap-2">
            <Button
              size="sm"
              variant="secondary"
              isIconOnly
              aria-label={theme === "dark" ? "切換淺色模式" : "切換深色模式"}
              onPress={onToggleTheme}
            >
              {theme === "dark" ? (
                <Sun className="h-4 w-4" />
              ) : (
                <Moon className="h-4 w-4" />
              )}
            </Button>
            <Button size="sm" variant="ghost" onPress={onLogout}>
              <LogOut className="h-3.5 w-3.5" />
              <span>登出</span>
            </Button>
          </div>
        </header>

        <main className="mx-auto w-full max-w-6xl flex-1 px-4 py-6 lg:px-6">
          {children}
        </main>
      </div>
    </div>
  );
}
