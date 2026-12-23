import { Suspense, lazy, useCallback, useEffect, useState } from "react";
import { api } from "./api";
import { AppShell, Page, ThemePref } from "./components/app-shell";
import { ToastProvider, notify } from "./components/toast-provider";
import {
  PAGE_PATHS,
  PAGE_TITLES,
  navigatePath,
  parseRoute,
  subscribeRoute,
} from "./lib/router";
import ErrorBoundary from "./pages/ErrorBoundary";
import Emergency from "./pages/Emergency";
import Login from "./pages/Login";
import Setup from "./pages/Setup";

// 各功能頁面採按需懶載入，縮減首屏 JS 打包體積
const Archives = lazy(() => import("./pages/Archives"));
const Automation = lazy(() => import("./pages/Automation"));
const Dashboard = lazy(() => import("./pages/Dashboard"));
const LocalFiles = lazy(() => import("./pages/LocalFiles"));
const Logs = lazy(() => import("./pages/Logs"));
const MonitorsPage = lazy(() => import("./pages/Monitors"));
const NodesPage = lazy(() => import("./pages/Nodes"));
const SettingsPage = lazy(() => import("./pages/Settings"));
const SystemPage = lazy(() => import("./pages/System"));
const TasksPage = lazy(() => import("./pages/Tasks"));
const TelegramPage = lazy(() => import("./pages/Telegram"));
const Uploads = lazy(() => import("./pages/Uploads"));

function initialThemePref(): ThemePref {
  const saved = localStorage.getItem("tgarch_theme");
  if (saved === "light" || saved === "dark" || saved === "system") return saved;
  return "system";
}

function resolveTheme(pref: ThemePref): "light" | "dark" {
  if (pref === "light" || pref === "dark") return pref;
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches
    ? "dark"
    : "light";
}

function applyTheme(pref: ThemePref) {
  const resolved = resolveTheme(pref);
  const root = document.documentElement;
  root.classList.remove("light", "dark");
  root.classList.add(resolved);
  root.setAttribute("data-theme", resolved);
}

export default function App() {
  const [authed, setAuthed] = useState<boolean | null>(null); // null = 檢查中
  // null = 檢查中；false = 尚未初始化（顯示 OOBE）；true = 已完成初始化
  const [initialized, setInitialized] = useState<boolean | null>(null);
  const [sessionAuthMethod, setSessionAuthMethod] = useState("");
  const [page, setPage] = useState<Page>(() => parseRoute(window.location.pathname).page);
  const [themePref, setThemePref] = useState<ThemePref>(initialThemePref);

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
    document.title = `${PAGE_TITLES[page]} - OmniArchive`;
  }, [page]);

  const navigate = useCallback((next: Page) => {
    setPage(next);
    navigatePath(PAGE_PATHS[next]);
  }, []);

  useEffect(() => {
    applyTheme(themePref);
    localStorage.setItem("tgarch_theme", themePref);
    if (themePref !== "system" || !window.matchMedia) return;
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = () => applyTheme("system");
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, [themePref]);

  // 啟動時先確認是否已完成初始化（OOBE）：未初始化時任何請求都會 401，
  // 必須先讓使用者設定管理員帳號，否則會看到一個永遠登不進去的登入頁。
  // OIDC 已啟用時跳過 OOBE：SSO 登入成功即為管理員，本地憑證僅作救援用途。
  useEffect(() => {
    api
      .get<{ initialized?: boolean; oidc_enabled?: boolean }>("/api/setup/status")
      .then((st) => {
        setInitialized(st.initialized !== false || Boolean(st.oidc_enabled));
      })
      // 舊版後端沒有此端點時視為已初始化，維持原本登入流程
      .catch(() => setInitialized(true));
  }, []);

  // 啟動時以 /api/auth/session 檢查會話有效性（HttpOnly Cookie 由瀏覽器自動攜帶）。
  // 依賴 initialized：初始化狀態確定前 authed 必須保持 null，否則會誤顯示登入頁。
  useEffect(() => {
    if (initialized !== true) return;
    api
      .get<{ auth_method?: string }>("/api/auth/session")
      .then((info) => {
        setSessionAuthMethod(info?.auth_method ?? "");
        setAuthed(true);
      })
      .catch(() => {
        setSessionAuthMethod("");
        setAuthed(false);
      });
    const onUnauth = () => setAuthed(false);
    window.addEventListener("tgarch:unauthorized", onUnauth);
    return () => window.removeEventListener("tgarch:unauthorized", onUnauth);
  }, [initialized]);

  const logout = useCallback(async () => {
    try {
      await api.post("/api/auth/logout");
      notify.info("已登出");
    } catch {
      // 會話已過期或離線時仍清除本地登入態
    } finally {
      setSessionAuthMethod("");
      setAuthed(false);
    }
  }, []);

  // 應急登入頁由 CLI 一次性連結開啟（/emergency#<token>）：
  // 不依賴 OOBE / 會話狀態，直接渲染。
  const isEmergencyPath = window.location.pathname.replace(/\/+$/, "") === "/emergency";

  return (
    <ToastProvider>
      {isEmergencyPath ? (
        <Emergency />
      ) : initialized === null ? (
        <div className="flex min-h-screen items-center justify-center text-sm text-dim">
          檢查初始化狀態…
        </div>
      ) : !initialized ? (
        <Setup
          onSuccess={() => {
            setInitialized(true);
            setAuthed(false);
          }}
        />
      ) : authed === null ? (
        <div className="flex min-h-screen items-center justify-center text-sm text-dim">
          檢查會話中…
        </div>
      ) : !authed ? (
        <Login onSuccess={() => setAuthed(true)} />
      ) : (
        <AppShell
          page={page}
          onNavigate={navigate}
          themePref={themePref}
          onChangeTheme={setThemePref}
          onLogout={logout}
          emergencySession={sessionAuthMethod === "emergency"}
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
              {page === "nodes" && <NodesPage />}
              {page === "settings" && <SettingsPage />}
              {page === "system" && <SystemPage />}
              {page === "logs" && <Logs />}
            </Suspense>
          </ErrorBoundary>
        </AppShell>
      )}
    </ToastProvider>
  );
}
