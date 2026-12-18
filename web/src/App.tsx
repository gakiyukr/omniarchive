import { Suspense, lazy, useCallback, useEffect, useState } from "react";
import { api } from "./api";
import { AppShell, Page } from "./components/app-shell";
import { ToastProvider, notify } from "./components/toast-provider";
import {
  PAGE_PATHS,
  PAGE_TITLES,
  navigatePath,
  parseRoute,
  subscribeRoute,
} from "./lib/router";
import ErrorBoundary from "./pages/ErrorBoundary";
import Login from "./pages/Login";

// 各功能頁面採按需懶載入，縮減首屏 JS 打包體積
const Archives = lazy(() => import("./pages/Archives"));
const Automation = lazy(() => import("./pages/Automation"));
const Dashboard = lazy(() => import("./pages/Dashboard"));
const LocalFiles = lazy(() => import("./pages/LocalFiles"));
const Logs = lazy(() => import("./pages/Logs"));
const MonitorsPage = lazy(() => import("./pages/Monitors"));
const SettingsPage = lazy(() => import("./pages/Settings"));
const TasksPage = lazy(() => import("./pages/Tasks"));
const TelegramPage = lazy(() => import("./pages/Telegram"));
const Uploads = lazy(() => import("./pages/Uploads"));

type Theme = "light" | "dark";

function initialTheme(): Theme {
  const saved = localStorage.getItem("tgarch_theme");
  if (saved === "light" || saved === "dark") return saved;
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches
    ? "dark"
    : "light";
}

function applyTheme(t: Theme) {
  const root = document.documentElement;
  root.classList.remove("light", "dark");
  root.classList.add(t);
  root.setAttribute("data-theme", t);
}

export default function App() {
  const [authed, setAuthed] = useState<boolean | null>(null); // null = 檢查中
  const [page, setPage] = useState<Page>(() => parseRoute(window.location.pathname).page);
  const [theme, setTheme] = useState<Theme>(initialTheme);

  // 同步瀏覽器網址列（支援重新整理、直接輸入子路徑、上一頁／下一頁）
  useEffect(() => {
    const syncFromURL = () => {
      const parsed = parseRoute(window.location.pathname);
      setPage(parsed.page);
      if (!parsed.matched) {
        navigatePath(PAGE_PATHS.dashboard, true);
      }
    };
    syncFromURL();
    return subscribeRoute(syncFromURL);
  }, []);

  useEffect(() => {
    document.title = `${PAGE_TITLES[page]} - tg-archive`;
  }, [page]);

  const navigate = useCallback((next: Page) => {
    setPage(next);
    navigatePath(PAGE_PATHS[next]);
  }, []);

  useEffect(() => {
    applyTheme(theme);
    localStorage.setItem("tgarch_theme", theme);
  }, [theme]);

  // 啟動時以 /api/auth/session 檢查會話有效性（HttpOnly Cookie 由瀏覽器自動攜帶）
  useEffect(() => {
    api
      .get("/api/auth/session")
      .then(() => setAuthed(true))
      .catch(() => setAuthed(false));
    const onUnauth = () => setAuthed(false);
    window.addEventListener("tgarch:unauthorized", onUnauth);
    return () => window.removeEventListener("tgarch:unauthorized", onUnauth);
  }, []);

  const logout = useCallback(async () => {
    try {
      await api.post("/api/auth/logout");
      notify.info("已登出");
    } finally {
      setAuthed(false);
    }
  }, []);

  return (
    <ToastProvider>
      {authed === null ? (
        <div className="flex min-h-screen items-center justify-center text-sm text-dim">
          檢查會話中…
        </div>
      ) : !authed ? (
        <Login onSuccess={() => setAuthed(true)} />
      ) : (
        <AppShell
          page={page}
          onNavigate={navigate}
          theme={theme}
          onToggleTheme={() => setTheme(theme === "dark" ? "light" : "dark")}
          onLogout={logout}
        >
          <ErrorBoundary key={page}>
            <Suspense
              fallback={
                <div className="py-12 text-center text-sm text-dim">
                  載入頁面中…
                </div>
              }
            >
              {page === "dashboard" && <Dashboard />}
              {page === "telegram" && <TelegramPage />}
              {page === "monitors" && <MonitorsPage />}
              {page === "tasks" && <TasksPage />}
              {page === "archives" && <Archives />}
              {page === "uploads" && <Uploads />}
              {page === "automation" && <Automation />}
              {page === "localfiles" && <LocalFiles />}
              {page === "settings" && <SettingsPage />}
              {page === "logs" && <Logs />}
            </Suspense>
          </ErrorBoundary>
        </AppShell>
      )}
    </ToastProvider>
  );
}
