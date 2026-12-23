import { useCallback, useEffect, useRef, useState } from "react";
import { Activity, Copy, DownloadCloud, Pencil, Plus, RefreshCw, Trash2, XCircle } from "lucide-react";
import { api, humanBytes } from "../api";
import { StatusChip } from "../components/chip";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import {
  ExternalProxyEntry,
  parseProxiesFromSettings,
  redactProxyURL,
} from "../components/ProxyModeField";
import { notify } from "../components/toast-provider";
import { ToolInstallCard } from "../components/ToolInstallCard";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import { Textarea } from "../components/ui/textarea";
import { navigatePath, parseRoute, subscribeRoute } from "../lib/router";
import { cn } from "../lib/utils";

interface SettingsView {
  upload: { rclone_path?: string; config_mode: string; transfers: number; bwlimit: string };
  extract: { sevenzip_path: string; max_extract_size: number; max_file_count: number };
  limits: {
    download_workers: number;
    min_free_space_mb: number;
    events_retention_days: number;
  };
  telegram: { credentials_set: boolean };
  archive: {
    save_metadata: boolean;
    filename_template: string;
    conflict_policy: string;
  };
  relay: {
    channel_id: string;
    min_size_mb: number;
    keep_messages: boolean;
  };
  external: {
    ytdlp_path: string;
    ytdlp_proxies: string;
    aria2_rpc_url: string;
    aria2_has_secret: boolean;
    proxies?: ExternalProxyEntry[];
    proxy: string;
    proxy_download: boolean;
    mediafire_proxy?: string;
    mediafire_proxy_download?: boolean;
    mediafire_engine?: string;
    mediafire_chrome_mode?: string;
    mediafire_chrome_path?: string;
    mediafire_browser_timeout_sec?: number;
    mediafire_chrome_headless?: boolean;
  };
  /** 管理員帳號狀態：使用者名稱與是否已初始化，不含密碼或雜湊。 */
  auth?: {
    username?: string;
    initialized?: boolean;
    local_login_enabled?: boolean;
    /** OIDC SSO 設定狀態；client_secret 僅回報是否已設定。 */
    oidc?: {
      enabled: boolean;
      issuer: string;
      client_id: string;
      client_secret_set: boolean;
      redirect_url: string;
      scopes: string[];
      username_claim: string;
      allowed_emails: string[];
      local_login_enabled: boolean;
      local_login_locked: boolean;
    };
  };
}

type SectionKey =
  | "core"
  | "archive"
  | "rclone"
  | "extract"
  | "proxy"
  | "mediafire"
  | "aria2"
  | "ytdlp"
  | "telegram"
  | "security";

const SECTIONS: { key: SectionKey; label: string }[] = [
  { key: "core", label: "核心" },
  { key: "archive", label: "歸檔與元資料" },
  { key: "rclone", label: "上傳（rclone）" },
  { key: "extract", label: "解壓（7zz）" },
  { key: "proxy", label: "外部下載代理" },
  { key: "mediafire", label: "MediaFire" },
  { key: "aria2", label: "Aria2 Next" },
  { key: "ytdlp", label: "yt-dlp" },
  { key: "telegram", label: "Telegram 憑證" },
  { key: "security", label: "帳戶安全" },
];

function sectionFromURL(): SectionKey {
  const seg = parseRoute(window.location.pathname).subPath.split("/")[0]?.toLowerCase();
  return seg && SECTIONS.some((s) => s.key === seg) ? (seg as SectionKey) : "core";
}

interface ProxyTestResult {
  ok: boolean;
  latency_ms: number;
  ip?: string;
  asn?: number;
  asn_organization?: string;
  isp?: string;
  country?: string;
  country_code?: string;
  region?: string;
  city?: string;
  error?: string;
  error_code?: string;
}

// OIDC 連線測試結果：discovery、JWKS 與 client 認證各自驗證到哪一步。
interface OIDCTestResult {
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  jwks_keys: number;
  client_credentials_ok: boolean;
  note?: string;
}

// 「測試 Chrome」的結果：啟動得到的版本，以及瀏覽器實際的網路出口。
interface BrowserTestResult {
  ok: boolean;
  path: string;
  version: string;
  exit?: { ip: string; asn_organization?: string; country?: string; country_code?: string };
  error?: string;
  error_code?: string;
  elapsed_ms: number;
}

interface ChromeInstallState {
  status: "idle" | "running" | "completed" | "failed" | "cancelled";
  phase?: string;
  variant?: string;
  version?: string;
  downloaded_bytes: number;
  total_bytes: number;
  percent: number;
  installed_path?: string;
  binary_version?: string;
  message?: string;
  error?: string;
  missing_libs?: string[];
  dep_hint?: string;
  started_at?: number;
  finished_at?: number;
}

interface ChromeStatusView {
  platform: string;
  supported: boolean;
  configured_path: string;
  effective_path: string;
  available: boolean;
  managed_path?: string;
  managed_version?: string;
  managed_variant?: string;
  missing_libs?: string[];
  dep_hint?: string;
  install: ChromeInstallState;
}

const CHROME_INSTALL_PHASE_LABELS: Record<string, string> = {
  metadata: "查詢官方最新版本",
  downloading: "下載官方安裝包",
  extracting: "解壓並設定執行權限",
  verifying: "檢查執行檔與系統依賴",
  configuring: "寫入 Chrome 路徑與引擎設定",
  done: "安裝完成",
};

// 代理選單中「不使用代理」的識別值；送請求時轉為空字串（後端以空值代表直連）。
const BROWSER_TEST_DIRECT = "__direct__";

function BrowserTestSummary({ result }: { result: BrowserTestResult }) {
  if (!result.ok) {
    return (
      <div className="space-y-1 rounded-lg border border-red-500/30 bg-red-500/5 px-3 py-2 text-xs leading-relaxed text-red-500">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="font-medium">測試失敗</span>
          {result.error_code && <ErrorCodeBadge code={result.error_code} compact />}
        </div>
        <div className="break-words">{result.error || "無法啟動 Chrome"}</div>
        {result.path && (
          <span className="block break-all text-[11px] text-dim">嘗試的執行檔：{result.path}</span>
        )}
      </div>
    );
  }
  const location = [result.exit?.country_code || result.exit?.country].filter(Boolean).join("");
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-3 py-2 text-xs">
      <span className="inline-flex items-center gap-1.5 font-medium text-emerald-600 dark:text-emerald-400">
        <span className="h-2 w-2 rounded-full bg-emerald-500" />
        Chrome 可用 · {result.version} · {result.elapsed_ms} ms
      </span>
      {result.exit?.ip && (
        <span className="text-soft">
          出口 IP：
          <code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-main">{result.exit.ip}</code>
        </span>
      )}
      {result.exit?.asn_organization && (
        <span className="text-soft">
          ASN：<code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-main">{result.exit.asn_organization}</code>
        </span>
      )}
      {location && <span className="text-dim">{location}</span>}
    </div>
  );
}

function ProxyTestSummary({
  result,
  label,
}: {
  result: ProxyTestResult;
  label?: string;
}) {
  if (!result.ok) {
    return (
      <div className="flex flex-wrap items-center gap-2 rounded-lg border border-red-500/30 bg-red-500/5 px-3 py-2 text-xs text-red-500">
        {label && <span className="font-medium">{label}：</span>}
        {result.error_code && <ErrorCodeBadge code={result.error_code} compact />}
        <span>測試失敗（{result.latency_ms} ms）— {result.error || "無法連線"}</span>
      </div>
    );
  }
  const locationParts = [result.country_code || result.country, result.city]
    .filter(Boolean)
    .join(" · ");
  const asnText = result.asn
    ? `AS${result.asn}${result.asn_organization ? ` · ${result.asn_organization}` : ""}`
    : result.asn_organization || result.isp || "";

  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-3 py-2 text-xs">
      <span className="inline-flex items-center gap-1.5 font-medium text-emerald-600 dark:text-emerald-400">
        <span className="h-2 w-2 rounded-full bg-emerald-500" />
        {label ? `${label} · ` : ""}
        {result.latency_ms} ms
      </span>
      {result.ip && (
        <span className="text-soft">
          IP：<code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-main">{result.ip}</code>
        </span>
      )}
      {asnText && (
        <span className="text-soft">
          ASN：<code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-main">{asnText}</code>
        </span>
      )}
      {locationParts && <span className="text-dim">{locationParts}</span>}
    </div>
  );
}

function SettingField({
  label,
  hint,
  spanFull = false,
  children,
}: {
  label: string;
  hint?: string;
  spanFull?: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className={cn("min-w-0 space-y-1.5", spanFull && "md:col-span-2")}>
      <label className="block text-xs font-medium text-main">{label}</label>
      {children}
      {hint && <p className="text-[11px] leading-relaxed text-dim">{hint}</p>}
    </div>
  );
}

// 仿 SaveAny-Bot 雙欄設定頁：左側分組導覽 + 右側卡片雙欄表單 + 統一受控草稿與「保存」按鈕。
export default function SettingsPage() {
  const [section, setSection] = useState<SectionKey>(sectionFromURL);
  const [settings, setSettings] = useState<SettingsView | null>(null);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  // 全數改為受控草稿 State，杜絕失焦保存失敗或後端正規化後輸入框不同步
  const [draft, setDraft] = useState({
    download_workers: "3",
    min_free_space_mb: "1024",
    events_retention_days: "30",
    relay_channel_id: "",
    relay_min_size_mb: "50",
    relay_keep_messages: false,

    save_metadata: false,
    filename_template: "",
    conflict_policy: "rename",

    rclone_path: "rclone",
    config_mode: "user_config",
    transfers: "4",
    bwlimit: "",

    sevenzip_path: "7zz",
    max_extract_size: "10737418240",
    max_file_count: "10000",

    aria2_rpc_url: "",
    aria2_secret: "",

    ytdlp_path: "yt-dlp",
    ytdlp_proxies: "",

    mediafire_engine: "chrome",
    mediafire_chrome_mode: "browser",
    mediafire_chrome_path: "",
    mediafire_browser_timeout_sec: "90",
    mediafire_chrome_headless: false,
  });

  // MediaFire「測試 Chrome」：以目前的 Chrome 路徑與所選代理實際啟動瀏覽器並查詢出口
  const [testingBrowser, setTestingBrowser] = useState(false);
  const [browserTestProxyID, setBrowserTestProxyID] = useState(BROWSER_TEST_DIRECT);
  const [browserTestResult, setBrowserTestResult] = useState<BrowserTestResult | null>(null);
  // MediaFire「一鍵安裝並配置 Chrome 模組」狀態與參數
  const [browserStatus, setBrowserStatus] = useState<ChromeStatusView | null>(null);
  const [installVariant, setInstallVariant] = useState<"chrome" | "chrome-headless-shell">("chrome");
  const [installProxyID, setInstallProxyID] = useState(BROWSER_TEST_DIRECT);
  const [installBusy, setInstallBusy] = useState(false);
  const prevInstallStatusRef = useRef<string>("idle");

  // 多外部下載代理清單管理（即時透過 PUT /api/settings 保存 external.proxies）
  const [externalProxies, setExternalProxies] = useState<ExternalProxyEntry[]>([]);
  const [editingProxyID, setEditingProxyID] = useState<string | null>(null);
  const [proxyFormName, setProxyFormName] = useState("");
  const [proxyFormURL, setProxyFormURL] = useState("");
  // 代理 ip.sb 檢測狀態（key: "__direct__" | "__draft__" | entry.id）
  const [testingProxyKey, setTestingProxyKey] = useState<string | null>(null);
  const [proxyTestResults, setProxyTestResults] = useState<Record<string, ProxyTestResult>>({});

  // 帳戶安全：修改管理員密碼。密碼欄位刻意不進 draft（不參與通用保存流程），
  // 提交後立即清空，避免留在表單狀態裡。
  const [currentPassword, setCurrentPassword] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [changingPassword, setChangingPassword] = useState(false);

  // OIDC SSO：獨立表單與端點（保存前由後端強制連線測試），不進通用 draft。
  const [oidcForm, setOidcForm] = useState({
    enabled: false,
    issuer: "",
    client_id: "",
    client_secret: "",
    redirect_url: "",
    scopes: "openid, profile, email",
    username_claim: "preferred_username",
    allowed_emails: "",
    local_login_enabled: false,
  });
  const [oidcTesting, setOidcTesting] = useState(false);
  const [oidcSaving, setOidcSaving] = useState(false);
  const [oidcTestResult, setOidcTestResult] = useState<OIDCTestResult | null>(null);
  // 目前登入方式（auth_method/email）供「帳戶安全」頁顯示
  const [sessionInfo, setSessionInfo] = useState<{
    auth_method?: string;
    email?: string;
  } | null>(null);

  useEffect(() => {
    return subscribeRoute(() => setSection(sectionFromURL()));
  }, []);

  const hydrate = (s: SettingsView) => {
    setSettings(s);
    setDraft({
      download_workers: String(s.limits.download_workers),
      min_free_space_mb: String(s.limits.min_free_space_mb),
      events_retention_days: String(s.limits.events_retention_days),
      relay_channel_id: s.relay?.channel_id ?? "",
      relay_min_size_mb: String(s.relay?.min_size_mb ?? 50),
      relay_keep_messages: Boolean(s.relay?.keep_messages),

      save_metadata: Boolean(s.archive?.save_metadata),
      filename_template: s.archive?.filename_template ?? "",
      conflict_policy: s.archive?.conflict_policy || "rename",

      rclone_path: s.upload.rclone_path ?? "rclone",
      config_mode: s.upload.config_mode || "user_config",
      transfers: String(s.upload.transfers),
      bwlimit: s.upload.bwlimit ?? "",

      sevenzip_path: s.extract.sevenzip_path ?? "",
      max_extract_size: String(s.extract.max_extract_size),
      max_file_count: String(s.extract.max_file_count),

      aria2_rpc_url: s.external?.aria2_rpc_url ?? "",
      aria2_secret: "",

      ytdlp_path: s.external?.ytdlp_path ?? "yt-dlp",
      ytdlp_proxies: s.external?.ytdlp_proxies ?? "",

      mediafire_engine: s.external?.mediafire_engine || "chrome",
      mediafire_chrome_mode: s.external?.mediafire_chrome_mode || "browser",
      mediafire_chrome_path: s.external?.mediafire_chrome_path ?? "",
      mediafire_browser_timeout_sec: String(s.external?.mediafire_browser_timeout_sec ?? 90),
      mediafire_chrome_headless: s.external?.mediafire_chrome_headless ?? false,
    });
    setExternalProxies(parseProxiesFromSettings(s));
    // OIDC 表單：secret 不回顯，留空代表沿用既有值
    const oidc = s.auth?.oidc;
    setOidcForm({
      enabled: Boolean(oidc?.enabled),
      issuer: oidc?.issuer ?? "",
      client_id: oidc?.client_id ?? "",
      client_secret: "",
      redirect_url: oidc?.redirect_url ?? "",
      scopes: (oidc?.scopes?.length ? oidc.scopes : ["openid", "profile", "email"]).join(", "),
      username_claim: oidc?.username_claim || "preferred_username",
      allowed_emails: (oidc?.allowed_emails ?? []).join(", "),
      local_login_enabled: Boolean(s.auth?.local_login_enabled),
    });
    setOidcTestResult(null);
  };

  const loadSettings = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const s = await api.get<SettingsView>("/api/settings");
      hydrate(s);
    } catch (e: any) {
      setError(e.message || "讀取設定失敗");
      notify.error(e.message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadSettings();
  }, [loadSettings]);

  const loadBrowserStatus = useCallback(async () => {
    try {
      const st = await api.get<ChromeStatusView>("/api/settings/browser/status");
      setBrowserStatus(st);
      const prev = prevInstallStatusRef.current;
      const cur = st.install?.status ?? "idle";
      prevInstallStatusRef.current = cur;
      if (prev === "running" && cur === "completed") {
        notify.success(st.install.message || "Chrome 模組已完成安裝並自動配置");
        loadSettings();
      } else if (prev === "running" && cur === "failed") {
        notify.error(st.install.error || "Chrome 模組安裝失敗");
      } else if (prev === "running" && cur === "cancelled") {
        notify.info("已取消 Chrome 模組安裝");
      }
    } catch {
      // 忽略單次輪詢錯誤
    }
  }, [loadSettings]);

  useEffect(() => {
    if (section !== "mediafire") return;
    loadBrowserStatus();
  }, [section, loadBrowserStatus]);

  useEffect(() => {
    if (section !== "mediafire" || browserStatus?.install?.status !== "running") return;
    const timer = window.setInterval(loadBrowserStatus, 1000);
    return () => window.clearInterval(timer);
  }, [section, browserStatus?.install?.status, loadBrowserStatus]);

  const startBrowserInstall = async () => {
    setInstallBusy(true);
    try {
      await api.post("/api/settings/browser/install", {
        variant: installVariant,
        proxy_id: installProxyID === BROWSER_TEST_DIRECT ? "" : installProxyID,
        auto_configure: true,
      });
      prevInstallStatusRef.current = "running";
      notify.info("已開始背景下載並安裝 Chrome 模組");
      await loadBrowserStatus();
    } catch (e: any) {
      notify.error(e.message || "啟動 Chrome 安裝失敗");
    } finally {
      setInstallBusy(false);
    }
  };

  const cancelBrowserInstall = async () => {
    try {
      await api.post("/api/settings/browser/install/cancel", {});
      await loadBrowserStatus();
    } catch (e: any) {
      notify.error(e.message || "取消安裝失敗");
    }
  };

  const removeManagedBrowser = async () => {
    setInstallBusy(true);
    try {
      const st = await api.del<ChromeStatusView>("/api/settings/browser/managed");
      setBrowserStatus(st);
      notify.success("已移除程式託管的 Chrome 模組");
      await loadSettings();
    } catch (e: any) {
      notify.error(e.message || "移除託管 Chrome 失敗");
    } finally {
      setInstallBusy(false);
    }
  };

  const switchSection = (next: SectionKey) => {
    setSection(next);
    navigatePath(`/settings/${next}`);
  };

  const parseIntStrict = (raw: string, label: string): number | null => {
    const trimmed = raw.trim();
    if (trimmed === "" || !/^-?\d+$/.test(trimmed)) {
      notify.error(`「${label}」必須為有效整數`);
      return null;
    }
    return Number(trimmed);
  };

  const saveCurrentSection = async () => {
    const payload: Record<string, unknown> = {};
    switch (section) {
      case "core": {
        const workers = parseIntStrict(draft.download_workers, "任務併發數");
        const minSpace = parseIntStrict(draft.min_free_space_mb, "最低磁碟空間");
        const retention = parseIntStrict(draft.events_retention_days, "事件保留天數");
        const relayMin = parseIntStrict(draft.relay_min_size_mb, "Relay 最小檔案大小");
        if (workers === null || minSpace === null || retention === null || relayMin === null) {
          return;
        }
        payload["limits.download_workers"] = workers;
        payload["limits.min_free_space_mb"] = minSpace;
        payload["limits.events_retention_days"] = retention;
        payload["relay.channel_id"] = draft.relay_channel_id.trim();
        payload["relay.min_size_mb"] = relayMin;
        payload["relay.keep_messages"] = String(draft.relay_keep_messages);
        break;
      }
      case "archive": {
        payload["archive.save_metadata"] = String(draft.save_metadata);
        payload["archive.filename_template"] = draft.filename_template.trim();
        payload["archive.conflict_policy"] = draft.conflict_policy;
        break;
      }
      case "rclone": {
        const transfers = parseIntStrict(draft.transfers, "並傳檔案數");
        if (transfers === null) return;
        payload["upload.rclone_path"] = draft.rclone_path.trim();
        payload["upload.config_mode"] = draft.config_mode;
        payload["upload.transfers"] = transfers;
        payload["upload.bwlimit"] = draft.bwlimit.trim();
        break;
      }
      case "extract": {
        const maxBytes = parseIntStrict(draft.max_extract_size, "解壓總大小上限");
        const maxFiles = parseIntStrict(draft.max_file_count, "檔案數上限");
        if (maxBytes === null || maxFiles === null) return;
        payload["extract.sevenzip_path"] = draft.sevenzip_path.trim();
        payload["extract.max_extract_size"] = maxBytes;
        payload["extract.max_file_count"] = maxFiles;
        break;
      }
      case "aria2": {
        payload["aria2.rpc_url"] = draft.aria2_rpc_url.trim();
        if (draft.aria2_secret.trim() !== "") {
          payload["aria2.secret"] = draft.aria2_secret.trim();
        }
        break;
      }
      case "ytdlp": {
        payload["ytdlp.path"] = draft.ytdlp_path.trim();
        payload["ytdlp.proxies"] = draft.ytdlp_proxies;
        break;
      }
      case "mediafire": {
        const timeout = parseIntStrict(draft.mediafire_browser_timeout_sec, "頁面就緒逾時");
        if (timeout === null) return;
        payload["mediafire.engine"] = draft.mediafire_engine;
        payload["mediafire.chrome_path"] = draft.mediafire_chrome_path.trim();
        payload["mediafire.browser_timeout_sec"] = timeout;
        payload["mediafire.chrome_headless"] = draft.mediafire_chrome_headless;
        break;
      }
      default:
        return;
    }

    setSaving(true);
    try {
      const fresh = await api.put<SettingsView>("/api/settings", payload);
      hydrate(fresh);
      notify.success("設定已保存");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  const clearAria2Secret = async () => {
    setSaving(true);
    try {
      const fresh = await api.put<SettingsView>("/api/settings", { "aria2.secret": "" });
      hydrate(fresh);
      notify.success("已清除 Aria2 RPC Secret");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  // 解析逗號（或換行）分隔的清單，去除空白與空項。
  const splitList = (raw: string): string[] =>
    raw
      .split(/[,\n]/)
      .map((v) => v.trim())
      .filter(Boolean);

  // OIDC 設定請求：secret 留空代表沿用目前生效值。
  const oidcPayload = () => ({
    enabled: oidcForm.enabled,
    issuer: oidcForm.issuer.trim(),
    client_id: oidcForm.client_id.trim(),
    client_secret: oidcForm.client_secret,
    redirect_url: oidcForm.redirect_url.trim(),
    scopes: splitList(oidcForm.scopes),
    username_claim: oidcForm.username_claim.trim(),
    allowed_emails: splitList(oidcForm.allowed_emails),
    local_login_enabled: oidcForm.local_login_enabled,
  });

  const testOIDC = async () => {
    setOidcTesting(true);
    setOidcTestResult(null);
    try {
      const res = await api.post<{ ok: boolean; result: OIDCTestResult }>(
        "/api/settings/oidc/test",
        oidcPayload(),
      );
      setOidcTestResult(res.result);
      notify.success("OIDC 連線測試通過");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setOidcTesting(false);
    }
  };

  const saveOIDC = async () => {
    setOidcSaving(true);
    setOidcTestResult(null);
    try {
      await api.put("/api/settings/oidc", oidcPayload());
      notify.success("OIDC 設定已保存");
      await loadSettings();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setOidcSaving(false);
    }
  };

  // 讀取目前會話的登入方式（本地密碼或 SSO email）
  useEffect(() => {
    api
      .get<{ auth_method?: string; email?: string }>("/api/auth/session")
      .then(setSessionInfo)
      .catch(() => setSessionInfo(null));
  }, []);

  const persistExternalProxies = async (
    nextList: ExternalProxyEntry[],
    successMsg: string,
  ): Promise<boolean> => {
    setSaving(true);
    try {
      const fresh = await api.put<SettingsView>("/api/settings", {
        "external.proxies": nextList,
      });
      hydrate(fresh);
      notify.success(successMsg);
      return true;
    } catch (e: any) {
      notify.error(e.message);
      return false;
    } finally {
      setSaving(false);
    }
  };

  const submitProxyForm = async () => {
    const name = proxyFormName.trim();
    const url = proxyFormURL.trim();
    if (!name) {
      notify.error("請輸入代理名稱（例如：日本住宅節點）");
      return;
    }
    if (!url) {
      notify.error("請輸入代理位址");
      return;
    }
    let nextList: ExternalProxyEntry[];
    if (editingProxyID) {
      nextList = externalProxies.map((it) =>
        it.id === editingProxyID ? { ...it, name, url } : it,
      );
    } else {
      nextList = [...externalProxies, { id: "", name, url }];
    }
    const ok = await persistExternalProxies(
      nextList,
      editingProxyID ? "已更新外部代理" : "已新增外部代理",
    );
    if (ok) {
      setEditingProxyID(null);
      setProxyFormName("");
      setProxyFormURL("");
    }
  };

  const startEditProxy = (entry: ExternalProxyEntry) => {
    setEditingProxyID(entry.id);
    setProxyFormName(entry.name);
    setProxyFormURL(entry.url);
  };

  const cancelEditProxy = () => {
    setEditingProxyID(null);
    setProxyFormName("");
    setProxyFormURL("");
  };

  const removeProxy = async (entry: ExternalProxyEntry) => {
    const nextList = externalProxies.filter((it) => it.id !== entry.id);
    const ok = await persistExternalProxies(nextList, `已刪除代理「${entry.name}」`);
    if (ok) {
      setProxyTestResults((prev) => {
        const next = { ...prev };
        delete next[entry.id];
        return next;
      });
      if (editingProxyID === entry.id) {
        cancelEditProxy();
      }
    }
  };

  const runProxyTest = async (
    key: string,
    payload: { id?: string; url?: string },
    label: string,
  ) => {
    setTestingProxyKey(key);
    try {
      const res = await api.post<ProxyTestResult>("/api/settings/proxy/test", payload);
      setProxyTestResults((prev) => ({ ...prev, [key]: res }));
      if (res.ok) {
        notify.success(
          `${label} 連通成功：${res.ip}${res.asn ? ` (AS${res.asn})` : ""} · ${res.latency_ms} ms`,
        );
      } else {
        notify.error(`${label} 測試失敗：${res.error || "無法連線"}`);
      }
    } catch (e: any) {
      const errMsg = e.message || "測試請求失敗";
      setProxyTestResults((prev) => ({
        ...prev,
        [key]: { ok: false, latency_ms: 0, error: errMsg },
      }));
      notify.error(`${label} 測試失敗：${errMsg}`);
    } finally {
      setTestingProxyKey(null);
    }
  };

  // 以表單目前的 Chrome 路徑與所選代理實際啟動瀏覽器：Chrome 能啟動不代表能連外，
  // 代理設定或帳密認證的問題只有真正發出請求時才會顯現。
  const runBrowserTest = async () => {
    setTestingBrowser(true);
    try {
      const res = await api.post<BrowserTestResult>("/api/settings/browser/test", {
        path: draft.mediafire_chrome_path.trim(),
        proxy_id: browserTestProxyID === BROWSER_TEST_DIRECT ? "" : browserTestProxyID,
      });
      setBrowserTestResult(res);
      if (res.ok) {
        notify.success(
          `Chrome 可用：${res.version}${res.exit?.ip ? ` · 出口 ${res.exit.ip}` : ""} · ${res.elapsed_ms} ms`,
        );
      } else {
        notify.error(`Chrome 測試失敗：${res.error || "未知錯誤"}`);
      }
    } catch (e: any) {
      const errMsg = e.message || "測試請求失敗";
      setBrowserTestResult({ ok: false, path: draft.mediafire_chrome_path.trim(), version: "", error: errMsg, elapsed_ms: 0 });
      notify.error(`Chrome 測試失敗：${errMsg}`);
    } finally {
      setTestingBrowser(false);
    }
  };

  // changePassword 獨立於通用保存流程：需要驗證當前密碼，且成功後會撤銷其他會話。
  const changePassword = async () => {
    if (!currentPassword) {
      notify.error("請輸入當前密碼");
      return;
    }
    if (newPassword.length < 8) {
      notify.error("新密碼長度至少 8 個字元");
      return;
    }
    if (newPassword !== confirmPassword) {
      notify.error("兩次輸入的新密碼不一致");
      return;
    }
    setChangingPassword(true);
    try {
      const res = await api.put<{ ok: boolean; revoked_sessions?: number }>("/api/auth/password", {
        current_password: currentPassword,
        new_password: newPassword,
      });
      const revoked = res?.revoked_sessions ?? 0;
      notify.success(
        revoked > 0
          ? `密碼已更新；已登出其他 ${revoked} 個裝置`
          : "密碼已更新",
      );
      setCurrentPassword("");
      setNewPassword("");
      setConfirmPassword("");
      await loadSettings();
    } catch (e: any) {
      notify.error(e.message || "修改密碼失敗");
    } finally {
      setChangingPassword(false);
    }
  };

  const currentSectionMeta = SECTIONS.find((s) => s.key === section)!;

  return (
    <div className="space-y-6">
      {/* 頁面大標題 + 右上角重新載入 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight text-main">設定</h1>
        <Button size="sm" variant="secondary" isDisabled={loading} onPress={loadSettings}>
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          <span>重新載入</span>
        </Button>
      </div>

      {error && !settings ? (
        <Card>
          <Card.Content className="py-8 text-center text-sm text-red-500">
            {error}
          </Card.Content>
        </Card>
      ) : !settings ? (
        <p className="text-sm text-dim">載入設定中…</p>
      ) : (
        <div className="flex flex-col gap-6 md:flex-row md:items-start">
          {/* 左側固定子分頁清單（仿 SaveAny-Bot 設定頁） */}
          <aside className="flex shrink-0 gap-1 overflow-x-auto pb-1 md:w-44 md:flex-col md:overflow-visible md:pb-0">
            {SECTIONS.map((item) => {
              const active = section === item.key;
              return (
                <a
                  key={item.key}
                  href={`/settings/${item.key}`}
                  onClick={(e) => {
                    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                      return;
                    }
                    e.preventDefault();
                    switchSection(item.key);
                  }}
                  className={cn(
                    "whitespace-nowrap rounded-lg px-3 py-2 text-sm transition-colors",
                    active
                      ? "border border-line bg-panel font-medium text-main shadow-2xs"
                      : "text-soft hover:bg-panel2/70 hover:text-main",
                  )}
                >
                  {item.label}
                </a>
              );
            })}
          </aside>

          {/* 右側單一大卡片內容區 */}
          <Card className="min-w-0 flex-1">
            <Card.Header className="border-b border-line/70 pb-4">
              <Card.Title className="text-base font-semibold">
                {currentSectionMeta.label}
              </Card.Title>
            </Card.Header>

            <Card.Content className="pt-5">
              {section === "core" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField label="任務併發數">
                    <Input
                      type="number"
                      value={draft.download_workers}
                      onChange={(e) =>
                        setDraft({ ...draft, download_workers: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField label="最低磁碟可用空間（MB）">
                    <Input
                      type="number"
                      value={draft.min_free_space_mb}
                      onChange={(e) =>
                        setDraft({ ...draft, min_free_space_mb: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField label="事件日誌保留天數">
                    <Input
                      type="number"
                      value={draft.events_retention_days}
                      onChange={(e) =>
                        setDraft({ ...draft, events_retention_days: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField label="Relay 最小檔案大小（MB）">
                    <Input
                      type="number"
                      value={draft.relay_min_size_mb}
                      onChange={(e) =>
                        setDraft({ ...draft, relay_min_size_mb: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField label="中轉頻道 ID（Relay Channel）" spanFull>
                    <Input
                      value={draft.relay_channel_id}
                      onChange={(e) =>
                        setDraft({ ...draft, relay_channel_id: e.target.value })
                      }
                      placeholder="-1001234567890"
                    />
                  </SettingField>

                  <div className="md:col-span-2">
                    <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                      <Checkbox
                        checked={draft.relay_keep_messages}
                        onCheckedChange={(c) =>
                          setDraft({ ...draft, relay_keep_messages: c })
                        }
                      />
                      <span>下載完成後保留中轉頻道內的轉發訊息（預設自動清理）</span>
                    </label>
                  </div>
                </div>
              )}

              {section === "archive" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField label="同名檔案衝突策略">
                    <CustomSelect
                      value={draft.conflict_policy}
                      onValueChange={(v) => setDraft({ ...draft, conflict_policy: v })}
                      options={[
                        { value: "rename", label: "自動重命名（_1 / _2 保留雙方）" },
                        { value: "overwrite", label: "覆蓋既有檔案" },
                        { value: "skip", label: "跳過已存在檔案" },
                      ]}
                    />
                  </SettingField>

                  <SettingField
                    label="全域檔名模板"
                    hint="支援 {date}、{time}、{msg_id}、{name}、{ext}、{caption}"
                  >
                    <Input
                      value={draft.filename_template}
                      onChange={(e) =>
                        setDraft({ ...draft, filename_template: e.target.value })
                      }
                      placeholder="{date}_{msg_id}_{name}{ext}"
                    />
                  </SettingField>

                  <div className="md:col-span-2">
                    <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                      <Checkbox
                        checked={draft.save_metadata}
                        onCheckedChange={(c) => setDraft({ ...draft, save_metadata: c })}
                      />
                      <span>預設輸出元資料 Sidecar（.meta.json，含來源訊息、原帖連結與 #標籤）並同步上傳</span>
                    </label>
                  </div>
                </div>
              )}

              {section === "rclone" && (
                <div className="space-y-5">
                  <ToolInstallCard
                    tool="rclone"
                    title="rclone 模組"
                    proxies={externalProxies}
                    disabled={saving}
                    onSettingsChanged={loadSettings}
                  />
                  <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                    <SettingField label="rclone 執行檔路徑" spanFull>
                      <Input
                        value={draft.rclone_path}
                        onChange={(e) => setDraft({ ...draft, rclone_path: e.target.value })}
                        placeholder="rclone"
                      />
                    </SettingField>

                    <SettingField label="rclone 配置模式">
                      <CustomSelect
                        value={draft.config_mode}
                        onValueChange={(v) => setDraft({ ...draft, config_mode: v })}
                        options={[
                          { value: "user_config", label: "系統使用者配置" },
                          { value: "isolated", label: "獨立隔離配置" },
                        ]}
                      />
                    </SettingField>

                    <SettingField label="基準並傳檔案數">
                      <Input
                        type="number"
                        value={draft.transfers}
                        onChange={(e) => setDraft({ ...draft, transfers: e.target.value })}
                      />
                    </SettingField>

                    <SettingField
                      label="上傳限速（bwlimit）"
                      hint="支援 rclone 速率語法（如 10M、500K）"
                      spanFull
                    >
                      <Input
                        value={draft.bwlimit}
                        onChange={(e) => setDraft({ ...draft, bwlimit: e.target.value })}
                        placeholder="例如 10M（留空不限速）"
                      />
                    </SettingField>
                  </div>
                </div>
              )}

              {section === "extract" && (
                <div className="space-y-5">
                  <ToolInstallCard
                    tool="7z"
                    title="7-Zip（7zz）模組"
                    proxies={externalProxies}
                    disabled={saving}
                    onSettingsChanged={loadSettings}
                  />
                  <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                    <SettingField label="7zz 執行檔路徑" spanFull>
                      <Input
                        value={draft.sevenzip_path}
                        onChange={(e) =>
                          setDraft({ ...draft, sevenzip_path: e.target.value })
                        }
                      />
                    </SettingField>

                    <SettingField label="解壓總大小上限（bytes）">
                      <Input
                        type="number"
                        value={draft.max_extract_size}
                        onChange={(e) =>
                          setDraft({ ...draft, max_extract_size: e.target.value })
                        }
                      />
                    </SettingField>

                    <SettingField label="單包檔案數上限">
                      <Input
                        type="number"
                        value={draft.max_file_count}
                        onChange={(e) =>
                          setDraft({ ...draft, max_file_count: e.target.value })
                        }
                      />
                    </SettingField>
                  </div>
                </div>
              )}

              {section === "aria2" && (
                <div className="space-y-5">
                  <ToolInstallCard
                    tool="aria2"
                    title="Aria2 Next 模組"
                    proxies={externalProxies}
                    disabled={saving}
                    onSettingsChanged={loadSettings}
                  />
                  <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                    <SettingField label="Aria2 Next JSON-RPC 位址" spanFull>
                      <Input
                        value={draft.aria2_rpc_url}
                        onChange={(e) =>
                          setDraft({ ...draft, aria2_rpc_url: e.target.value })
                        }
                        placeholder="http://127.0.0.1:6800/jsonrpc"
                      />
                    </SettingField>

                    <SettingField label="Aria2 Next RPC Secret" spanFull>
                      <div className="flex flex-wrap items-center gap-2">
                        <Input
                          type="password"
                          className="flex-1"
                          value={draft.aria2_secret}
                          onChange={(e) =>
                            setDraft({ ...draft, aria2_secret: e.target.value })
                          }
                          placeholder={
                            settings.external?.aria2_has_secret
                              ? "••••••••（已設定，留空保持不變）"
                              : "選填"
                          }
                        />
                        {settings.external?.aria2_has_secret && (
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={saving}
                            onPress={clearAria2Secret}
                          >
                            清除密鑰
                          </Button>
                        )}
                      </div>
                    </SettingField>
                  </div>
                </div>
              )}

              {section === "ytdlp" && (
                <div className="space-y-5">
                  <ToolInstallCard
                    tool="ytdlp"
                    title="yt-dlp 模組"
                    proxies={externalProxies}
                    disabled={saving}
                    onSettingsChanged={loadSettings}
                  />
                  <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                    <SettingField label="yt-dlp 執行檔路徑" spanFull>
                      <Input
                        value={draft.ytdlp_path}
                        onChange={(e) => setDraft({ ...draft, ytdlp_path: e.target.value })}
                        placeholder="yt-dlp"
                      />
                    </SettingField>

                    <SettingField label="代理輪換清單（每行一個）" spanFull>
                      <Textarea
                        rows={4}
                        className="font-mono text-xs"
                        value={draft.ytdlp_proxies}
                        onChange={(e) =>
                          setDraft({ ...draft, ytdlp_proxies: e.target.value })
                        }
                        placeholder={"http://127.0.0.1:7890\nsocks5://127.0.0.1:1080"}
                      />
                    </SettingField>
                  </div>
                </div>
              )}

              {section === "mediafire" && (
                <div className="space-y-5">
                  {/* 一鍵安裝並配置 Chrome 模組卡片 */}
                  <div className="space-y-3.5 rounded-xl border border-line bg-panel2/30 p-4">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-sm font-semibold text-main">
                          一鍵安裝並配置 Chrome 模組
                        </span>
                        {browserStatus && (
                          <StatusChip
                            status={
                              browserStatus.available &&
                              !(browserStatus.missing_libs && browserStatus.missing_libs.length > 0)
                                ? "enabled"
                                : browserStatus.available
                                  ? "paused"
                                  : "disabled"
                            }
                            label={
                              browserStatus.available &&
                              !(browserStatus.missing_libs && browserStatus.missing_libs.length > 0)
                                ? "已就緒"
                                : browserStatus.available
                                  ? "缺少系統共享庫"
                                  : "未安裝"
                            }
                          />
                        )}
                        {browserStatus?.platform && (
                          <span className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[10px] text-soft">
                            {browserStatus.platform}
                          </span>
                        )}
                      </div>
                      <div className="flex items-center gap-1.5">
                        <Button
                          size="sm"
                          variant="secondary"
                          isDisabled={installBusy}
                          onPress={loadBrowserStatus}
                        >
                          <RefreshCw className="h-3.5 w-3.5" />
                          <span>重新檢測</span>
                        </Button>
                        {browserStatus?.managed_path &&
                          browserStatus.install.status !== "running" && (
                            <Button
                              size="sm"
                              variant="secondary"
                              isDisabled={installBusy}
                              onPress={removeManagedBrowser}
                            >
                              <Trash2 className="h-3.5 w-3.5 text-red-500" />
                              <span className="text-red-500">移除託管版</span>
                            </Button>
                          )}
                      </div>
                    </div>

                    {browserStatus && (
                      <div className="space-y-1 text-xs text-soft">
                        {browserStatus.effective_path ? (
                          <p className="truncate">
                            目前生效路徑：
                            <code className="rounded bg-panel px-1.5 py-0.5 font-mono text-[11px] text-main">
                              {browserStatus.effective_path}
                            </code>
                          </p>
                        ) : (
                          <p className="text-dim">
                            目前系統尚未偵測到可用的 Chrome／Chromium 執行檔。
                          </p>
                        )}
                        {browserStatus.managed_version && (
                          <p className="text-dim">
                            程式託管版本：{browserStatus.managed_variant || "chrome"}{" "}
                            <span className="font-mono">v{browserStatus.managed_version}</span>
                          </p>
                        )}
                      </div>
                    )}

                    <div className="grid gap-3 md:grid-cols-3 md:items-end">
                      <div className="space-y-1.5">
                        <label className="block text-xs font-medium text-main">
                          安裝版本
                        </label>
                        <CustomSelect
                          value={installVariant}
                          onValueChange={(v) =>
                            setInstallVariant(
                              v === "chrome-headless-shell"
                                ? "chrome-headless-shell"
                                : "chrome",
                            )
                          }
                          disabled={browserStatus?.install.status === "running"}
                          options={[
                            { value: "chrome", label: "Google Chrome（完整版・推薦）" },
                            {
                              value: "chrome-headless-shell",
                              label: "Chrome Headless Shell（輕量無頭版）",
                            },
                          ]}
                        />
                      </div>

                      <div className="space-y-1.5">
                        <label className="block text-xs font-medium text-main">
                          下載來源代理（選填）
                        </label>
                        <CustomSelect
                          value={installProxyID}
                          onValueChange={setInstallProxyID}
                          disabled={browserStatus?.install.status === "running"}
                          options={[
                            { value: BROWSER_TEST_DIRECT, label: "不使用代理（直連）" },
                            ...externalProxies.map((p) => ({ value: p.id, label: p.name })),
                          ]}
                        />
                      </div>

                      <div className="flex items-center gap-2">
                        {browserStatus?.install.status === "running" ? (
                          <Button
                            size="sm"
                            variant="danger"
                            className="w-full"
                            onPress={cancelBrowserInstall}
                          >
                            <XCircle className="h-3.5 w-3.5" />
                            <span>取消安裝</span>
                          </Button>
                        ) : (
                          <Button
                            size="sm"
                            variant="primary"
                            className="w-full"
                            isDisabled={
                              installBusy ||
                              saving ||
                              (browserStatus !== null && !browserStatus.supported)
                            }
                            onPress={startBrowserInstall}
                          >
                            <DownloadCloud className="h-3.5 w-3.5" />
                            <span>
                              {browserStatus?.managed_path
                                ? "更新並重新配置 Chrome"
                                : "一鍵安裝並自動配置"}
                            </span>
                          </Button>
                        )}
                      </div>
                    </div>

                    {/* 即時安裝進度條 */}
                    {browserStatus?.install.status === "running" && (
                      <div className="space-y-1.5 rounded-lg border border-sky-500/30 bg-sky-500/5 px-3 py-2.5 text-xs">
                        <div className="flex flex-wrap items-center justify-between gap-2 text-main">
                          <span className="font-medium">
                            {CHROME_INSTALL_PHASE_LABELS[browserStatus.install.phase || ""] ||
                              "安裝中"}
                            {browserStatus.install.version
                              ? ` · v${browserStatus.install.version}`
                              : ""}
                          </span>
                          <span className="font-mono text-soft">
                            {browserStatus.install.total_bytes > 0
                              ? `${humanBytes(browserStatus.install.downloaded_bytes)} / ${humanBytes(browserStatus.install.total_bytes)} (${browserStatus.install.percent}%)`
                              : browserStatus.install.downloaded_bytes > 0
                                ? humanBytes(browserStatus.install.downloaded_bytes)
                                : "準備中…"}
                          </span>
                        </div>
                        <div className="h-1.5 w-full overflow-hidden rounded-full bg-panel2">
                          <div
                            className="h-full rounded-full bg-sky-500 transition-all duration-300"
                            style={{
                              width: `${Math.max(4, browserStatus.install.percent || 0)}%`,
                            }}
                          />
                        </div>
                        {browserStatus.install.message && (
                          <p className="text-[11px] text-dim">{browserStatus.install.message}</p>
                        )}
                      </div>
                    )}

                    {/* 安裝結果提示（成功／失敗／取消） */}
                    {browserStatus?.install.status === "completed" && (
                      <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-3 py-2 text-xs text-emerald-700 dark:text-emerald-400">
                        <p className="font-medium">{browserStatus.install.message}</p>
                        {browserStatus.install.installed_path && (
                          <p className="mt-1 truncate font-mono text-[11px] text-soft">
                            已自動寫入路徑：{browserStatus.install.installed_path}
                            {browserStatus.install.binary_version
                              ? `（${browserStatus.install.binary_version}）`
                              : ""}
                          </p>
                        )}
                      </div>
                    )}

                    {browserStatus?.install.status === "failed" && (
                      <div className="rounded-lg border border-red-500/30 bg-red-500/5 px-3 py-2 text-xs text-red-500">
                        安裝失敗：{browserStatus.install.error || "未知錯誤"}
                      </div>
                    )}

                    {/* 缺少 Linux 共享庫提示與一鍵複製補裝指令 */}
                    {((browserStatus?.missing_libs && browserStatus.missing_libs.length > 0) ||
                      (browserStatus?.install.missing_libs &&
                        browserStatus.install.missing_libs.length > 0)) && (
                      <div className="space-y-2 rounded-lg border border-amber-500/40 bg-amber-500/5 px-3 py-2.5 text-xs">
                        <p className="font-medium text-amber-600 dark:text-amber-400">
                          偵測到系統缺少共享函式庫（
                          {(
                            browserStatus?.missing_libs ||
                            browserStatus?.install.missing_libs ||
                            []
                          )
                            .slice(0, 6)
                            .join("、")}
                          {(browserStatus?.missing_libs || browserStatus?.install.missing_libs || [])
                            .length > 6
                            ? " 等"
                            : ""}
                          ），請在伺服器終端執行以下指令補裝後再按下方「測試 Chrome」：
                        </p>
                        {(browserStatus?.dep_hint || browserStatus?.install.dep_hint) && (
                          <div className="flex items-start gap-2">
                            <code className="block flex-1 break-all rounded bg-panel px-2 py-1.5 font-mono text-[11px] text-main">
                              {browserStatus?.dep_hint || browserStatus?.install.dep_hint}
                            </code>
                            <Button
                              size="sm"
                              variant="secondary"
                              onPress={() => {
                                const cmd =
                                  browserStatus?.dep_hint || browserStatus?.install.dep_hint || "";
                                navigator.clipboard?.writeText(cmd);
                                notify.success("已複製補裝指令");
                              }}
                            >
                              <Copy className="h-3.5 w-3.5" />
                              <span>複製</span>
                            </Button>
                          </div>
                        )}
                      </div>
                    )}
                  </div>

                  <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                    <SettingField label="預設下載引擎">
                      <CustomSelect
                        value={draft.mediafire_engine}
                        onValueChange={(v) => setDraft({ ...draft, mediafire_engine: v })}
                        options={[
                          { value: "chrome", label: "Chrome（遇到驗證也能下載）" },
                          { value: "auto", label: "自動（HTTP 失敗才改用 Chrome）" },
                          { value: "http", label: "僅 HTTP（不使用瀏覽器）" },
                        ]}
                      />
                    </SettingField>

                    <SettingField label="頁面就緒逾時（秒）">
                      <Input
                        type="number"
                        value={draft.mediafire_browser_timeout_sec}
                        onChange={(e) =>
                          setDraft({ ...draft, mediafire_browser_timeout_sec: e.target.value })
                        }
                      />
                    </SettingField>

                    <div className="md:col-span-2 space-y-1.5">
                      <label className="flex items-start gap-2.5 text-xs leading-relaxed text-soft">
                        <Checkbox
                          checked={draft.mediafire_chrome_headless}
                          onCheckedChange={(c) =>
                            setDraft({ ...draft, mediafire_chrome_headless: c === true })
                          }
                        />
                        <span>以無頭模式啟動 Chrome（預設關閉）</span>
                      </label>
                    </div>

                    <div className="md:col-span-2">
                      <SettingField label="Chrome 執行檔路徑">
                        <Input
                          value={draft.mediafire_chrome_path}
                          onChange={(e) => setDraft({ ...draft, mediafire_chrome_path: e.target.value })}
                          placeholder="/usr/bin/chromium"
                        />
                      </SettingField>
                    </div>
                  </div>

                  <div className="space-y-3 rounded-xl border border-line bg-panel2/30 p-4">
                    <div className="flex flex-wrap items-end gap-3">
                      <div className="min-w-0 flex-1 space-y-1.5">
                        <label className="block text-xs font-medium text-main">測試 Chrome（此次使用的代理）</label>
                        <CustomSelect
                          value={browserTestProxyID}
                          onValueChange={setBrowserTestProxyID}
                          options={[
                            { value: BROWSER_TEST_DIRECT, label: "不使用代理（直連）" },
                            ...externalProxies.map((p) => ({ value: p.id, label: p.name })),
                          ]}
                        />
                      </div>
                      <Button
                        size="sm"
                        variant="secondary"
                        isDisabled={testingBrowser || saving}
                        onPress={runBrowserTest}
                      >
                        <RefreshCw className={`h-3.5 w-3.5 ${testingBrowser ? "animate-spin" : ""}`} />
                        <span>{testingBrowser ? "測試中…" : "測試 Chrome"}</span>
                      </Button>
                    </div>
                    {browserTestResult && <BrowserTestSummary result={browserTestResult} />}
                  </div>
                </div>
              )}

              {section === "proxy" && (
                <div className="space-y-5">
                  {/* 新增 / 編輯代理表單 */}
                  <div className="space-y-3 rounded-xl border border-line bg-panel2/30 p-4">
                    <div className="flex items-center justify-between gap-2">
                      <p className="text-xs font-semibold text-main">
                        {editingProxyID ? "編輯外部代理" : "新增外部代理"}
                      </p>
                      {editingProxyID && (
                        <button
                          type="button"
                          onClick={cancelEditProxy}
                          className="text-xs text-dim hover:text-main"
                        >
                          取消編輯
                        </button>
                      )}
                    </div>
                    <div className="grid gap-3 md:grid-cols-3">
                      <SettingField label="代理名稱">
                        <Input
                          value={proxyFormName}
                          onChange={(e) => setProxyFormName(e.target.value)}
                          placeholder="例如：日本住宅節點"
                        />
                      </SettingField>
                      <SettingField
                        label="代理位址（支援 http / https / socks5 / socks5h）"
                        spanFull
                      >
                        <div className="flex flex-wrap gap-2">
                          <Input
                            className="flex-1 font-mono text-xs"
                            value={proxyFormURL}
                            onChange={(e) => setProxyFormURL(e.target.value)}
                            placeholder="socks5://127.0.0.1:1080 或 http://user:pass@host:port"
                            onKeyDown={(e) => {
                              if (e.key === "Enter" && !saving) {
                                e.preventDefault();
                                submitProxyForm();
                              }
                            }}
                          />
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={
                              testingProxyKey !== null || !proxyFormURL.trim()
                            }
                            onPress={() =>
                              runProxyTest(
                                "__draft__",
                                { url: proxyFormURL.trim() },
                                proxyFormName.trim() || "待新增代理",
                              )
                            }
                          >
                            <Activity
                              className={`h-3.5 w-3.5 ${
                                testingProxyKey === "__draft__" ? "animate-pulse" : ""
                              }`}
                            />
                            <span>
                              {testingProxyKey === "__draft__" ? "測試中…" : "測試代理"}
                            </span>
                          </Button>
                          <Button
                            size="sm"
                            variant="primary"
                            isDisabled={saving}
                            onPress={submitProxyForm}
                          >
                            <Plus className="h-3.5 w-3.5" />
                            <span>
                              {saving
                                ? "保存中…"
                                : editingProxyID
                                  ? "更新代理"
                                  : "新增代理"}
                            </span>
                          </Button>
                        </div>
                      </SettingField>
                    </div>
                    {proxyTestResults.__draft__ && (
                      <ProxyTestSummary result={proxyTestResults.__draft__} />
                    )}
                  </div>

                  {/* 已配置的代理清單 */}
                  <div className="space-y-2.5">
                    <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-dim">
                      <span>已配置的外部代理（共 {externalProxies.length} 個）· 透過 api.ip.sb 檢測出口 IP 與 ASN</span>
                      <Button
                        size="sm"
                        variant="secondary"
                        isDisabled={testingProxyKey !== null}
                        onPress={() =>
                          runProxyTest("__direct__", { url: "" }, "伺服器本機直連")
                        }
                      >
                        <Activity
                          className={`h-3.5 w-3.5 ${
                            testingProxyKey === "__direct__" ? "animate-pulse" : ""
                          }`}
                        />
                        <span>
                          {testingProxyKey === "__direct__"
                            ? "檢測本機中…"
                            : "測試本機直連 IP"}
                        </span>
                      </Button>
                    </div>
                    {proxyTestResults.__direct__ && (
                      <ProxyTestSummary
                        label="伺服器本機直連"
                        result={proxyTestResults.__direct__}
                      />
                    )}
                    {externalProxies.length === 0 ? (
                      <div className="rounded-xl border border-dashed border-line py-8 text-center text-xs text-dim">
                        尚未新增任何外部下載代理；目前所有外部任務將使用伺服器本機直連。
                      </div>
                    ) : (
                      <div className="space-y-2">
                        {externalProxies.map((entry) => {
                          const scheme = (entry.url.split("://")[0] || "proxy").toUpperCase();
                          const isEditing = editingProxyID === entry.id;
                          const testRes = proxyTestResults[entry.id];
                          const isTesting = testingProxyKey === entry.id;
                          return (
                            <div
                              key={entry.id}
                              className={cn(
                                "space-y-2 rounded-xl border px-3.5 py-2.5 transition-colors",
                                isEditing
                                  ? "border-main/50 bg-panel2/60"
                                  : "border-line bg-panel hover:bg-panel2/30",
                              )}
                            >
                              <div className="flex flex-wrap items-center justify-between gap-3">
                                <div className="min-w-0 flex-1 space-y-0.5">
                                  <div className="flex flex-wrap items-center gap-2">
                                    <span className="text-sm font-medium text-main">
                                      {entry.name}
                                    </span>
                                    <span className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[10px] font-medium text-soft">
                                      {scheme}
                                    </span>
                                  </div>
                                  <p className="truncate font-mono text-xs text-dim">
                                    {redactProxyURL(entry.url)}
                                  </p>
                                </div>
                                <div className="flex shrink-0 items-center gap-1.5">
                                  <Button
                                    size="sm"
                                    variant="secondary"
                                    isDisabled={testingProxyKey !== null}
                                    onPress={() =>
                                      runProxyTest(entry.id, { id: entry.id }, entry.name)
                                    }
                                  >
                                    <Activity
                                      className={`h-3.5 w-3.5 ${
                                        isTesting ? "animate-pulse" : ""
                                      }`}
                                    />
                                    <span>{isTesting ? "測試中…" : "測試"}</span>
                                  </Button>
                                  <Button
                                    size="sm"
                                    variant="secondary"
                                    isDisabled={saving}
                                    onPress={() => startEditProxy(entry)}
                                  >
                                    <Pencil className="h-3.5 w-3.5" />
                                    <span>編輯</span>
                                  </Button>
                                  <Button
                                    size="sm"
                                    variant="secondary"
                                    isDisabled={saving}
                                    onPress={() => removeProxy(entry)}
                                  >
                                    <Trash2 className="h-3.5 w-3.5 text-red-500" />
                                    <span className="text-red-500">刪除</span>
                                  </Button>
                                </div>
                              </div>
                              {testRes && <ProxyTestSummary result={testRes} />}
                            </div>
                          );
                        })}
                      </div>
                    )}
                  </div>
                </div>
              )}

              {section === "telegram" && (
                <div className="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-line bg-panel2/40 p-4">
                  <div className="space-y-1">
                    <div className="flex items-center gap-2">
                      <span className="text-sm font-medium text-main">
                        全域 Telegram API 憑證（API ID / API Hash）
                      </span>
                      <StatusChip
                        status={settings.telegram.credentials_set ? "enabled" : "disabled"}
                        label={settings.telegram.credentials_set ? "已設定" : "未設定"}
                      />
                    </div>
                  </div>
                  <Button
                    size="sm"
                    variant="secondary"
                    onPress={() => navigatePath("/telegram")}
                  >
                    前往 Telegram 頁
                  </Button>
                </div>
              )}

              {section === "security" && (
                <div className="space-y-5">
                  <div className="flex flex-wrap items-center gap-2 rounded-xl border border-line bg-panel2/40 px-4 py-3">
                    <span className="text-sm font-medium text-main">管理員帳號</span>
                    <span className="font-mono text-xs text-soft">{settings.auth?.username || "—"}</span>
                    <StatusChip
                      status={settings.auth?.initialized ? "enabled" : "disabled"}
                      label={settings.auth?.initialized ? "已初始化" : "未初始化"}
                    />
                    <span className="ml-auto text-xs text-dim">目前登入方式</span>
                    <StatusChip
                      status={sessionInfo?.auth_method === "oidc" ? "enabled" : "disabled"}
                      label={
                        sessionInfo?.auth_method === "oidc"
                          ? `SSO（${sessionInfo.email || "已驗證"}）`
                          : "本地密碼"
                      }
                    />
                  </div>

                  <div className="grid max-w-xl gap-4">
                    <SettingField label="當前密碼">
                      <Input
                        type="password"
                        value={currentPassword}
                        onChange={(e) => setCurrentPassword(e.target.value)}
                        placeholder="輸入目前的管理員密碼"
                        autoComplete="current-password"
                      />
                    </SettingField>
                    <SettingField label="新密碼" hint="至少 8 個字元；不可與當前密碼相同。">
                      <Input
                        type="password"
                        value={newPassword}
                        onChange={(e) => setNewPassword(e.target.value)}
                        placeholder="8–128 個字元"
                        autoComplete="new-password"
                      />
                    </SettingField>
                    <SettingField label="確認新密碼">
                      <Input
                        type="password"
                        value={confirmPassword}
                        onChange={(e) => setConfirmPassword(e.target.value)}
                        placeholder="再次輸入新密碼"
                        autoComplete="new-password"
                      />
                    </SettingField>
                  </div>

                  <p className="max-w-xl text-[11px] leading-relaxed text-dim">
                    {"密碼以 PBKDF2-SHA256 加鹽雜湊存於 settings 表，資料庫外洩也無法還原；修改成功後會立即撤銷其他裝置的登入，僅保留當前會話。若忘記密碼，可在伺服器執行 omniarchive admin reset-password。"}
                  </p>

                  <div className="flex justify-end">
                    <Button
                      variant="primary"
                      size="sm"
                      isDisabled={changingPassword}
                      onPress={changePassword}
                    >
                      {changingPassword ? "更新中…" : "更新密碼"}
                    </Button>
                  </div>

                  {/* OIDC SSO：保存前由後端強制做連線測試（discovery + JWKS + client 認證） */}
                  <div className="space-y-4 rounded-xl border border-line bg-panel2/40 p-4">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div>
                        <p className="text-sm font-medium text-main">單一登入（OIDC SSO）</p>
                        <p className="mt-1 max-w-xl text-[11px] leading-relaxed text-dim">
                          {"支援 Authentik、Keycloak、Authelia、Google 等標準 OIDC Provider。保存時會先驗證 discovery、JWKS 與 client 憑證；完整登入流程需實際以瀏覽器登入一次。Redirect URL 必須已在 IdP 端註冊。"}
                        </p>
                      </div>
                      <StatusChip
                        status={oidcForm.enabled ? "enabled" : "disabled"}
                        label={oidcForm.enabled ? "已啟用" : "未啟用"}
                      />
                    </div>

                    <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                      <Checkbox
                        checked={oidcForm.enabled}
                        onCheckedChange={(c) =>
                          setOidcForm({
                            ...oidcForm,
                            enabled: c,
                            // 從「未啟用」（本地登入被強制開啟）切到啟用時，
                            // 預設關閉本地登入；使用者可再手動勾回作為救援入口。
                            local_login_enabled:
                              c && settings.auth?.oidc?.local_login_locked
                                ? false
                                : oidcForm.local_login_enabled,
                          })
                        }
                      />
                      <span>啟用 OIDC SSO 登入</span>
                    </label>

                    <div className="grid max-w-3xl gap-4 md:grid-cols-2">
                      <SettingField label="Issuer" hint="可填 Issuer URL，或完整 discovery 網址（結尾 /.well-known/openid-configuration）；尾斜線差異會自動嘗試。">
                        <Input
                          value={oidcForm.issuer}
                          onChange={(e) => setOidcForm({ ...oidcForm, issuer: e.target.value })}
                          placeholder="https://auth.example.com/application/o/omniarchive/"
                        />
                      </SettingField>
                      <SettingField label="Client ID">
                        <Input
                          value={oidcForm.client_id}
                          onChange={(e) => setOidcForm({ ...oidcForm, client_id: e.target.value })}
                          placeholder="omniarchive"
                        />
                      </SettingField>
                      <SettingField
                        label="Client Secret"
                        hint={
                          settings.auth?.oidc?.client_secret_set
                            ? "目前已有保存的 secret；留空代表沿用。"
                            : "public client 可留空。"
                        }
                      >
                        <Input
                          type="password"
                          value={oidcForm.client_secret}
                          onChange={(e) => setOidcForm({ ...oidcForm, client_secret: e.target.value })}
                          placeholder={settings.auth?.oidc?.client_secret_set ? "••••••（留空沿用）" : "輸入 client secret"}
                          autoComplete="new-password"
                        />
                      </SettingField>
                      <SettingField label="Redirect URL" hint="必須是 IdP 端已註冊的回呼位址。">
                        <Input
                          value={oidcForm.redirect_url}
                          onChange={(e) => setOidcForm({ ...oidcForm, redirect_url: e.target.value })}
                          placeholder="https://tg.example.com/api/auth/oidc/callback"
                        />
                      </SettingField>
                      <SettingField label="Scopes" hint="逗號分隔；openid 會自動補在最前。">
                        <Input
                          value={oidcForm.scopes}
                          onChange={(e) => setOidcForm({ ...oidcForm, scopes: e.target.value })}
                          placeholder="openid, profile, email"
                        />
                      </SettingField>
                      <SettingField label="Username claim" hint="取顯示名稱的 claim，預設 preferred_username。">
                        <Input
                          value={oidcForm.username_claim}
                          onChange={(e) => setOidcForm({ ...oidcForm, username_claim: e.target.value })}
                          placeholder="preferred_username"
                        />
                      </SettingField>
                      <SettingField
                        label="Email 白名單"
                        spanFull
                        hint="逗號分隔；留空代表不限制（單人使用時建議留空或填入自己的信箱）。"
                      >
                        <Input
                          value={oidcForm.allowed_emails}
                          onChange={(e) => setOidcForm({ ...oidcForm, allowed_emails: e.target.value })}
                          placeholder="owner@example.com"
                        />
                      </SettingField>
                    </div>

                    <label className="flex cursor-pointer items-start gap-2 text-xs leading-relaxed text-soft">
                      <Checkbox
                        className="mt-0.5"
                        checked={oidcForm.local_login_enabled}
                        disabled={!oidcForm.enabled}
                        onCheckedChange={(c) =>
                          setOidcForm({ ...oidcForm, local_login_enabled: c })
                        }
                      />
                      <span>
                        保留本地管理員密碼登入（救援用）。未啟用 SSO 時本地登入一律可用；
                        啟用 SSO 後預設關閉，忘記 IdP 設定時可改回開啟並重啟服務救援。
                      </span>
                    </label>

                    {oidcTestResult && (
                      <div className="rounded-lg border border-line bg-panel px-3 py-2 text-[11px] leading-relaxed text-soft">
                        <p>Issuer：{oidcTestResult.issuer}</p>
                        <p>授權端點：{oidcTestResult.authorization_endpoint}</p>
                        <p>Token 端點：{oidcTestResult.token_endpoint}</p>
                        <p>
                          JWKS 金鑰：{oidcTestResult.jwks_keys} 把 · Client 認證：
                          {oidcTestResult.client_credentials_ok ? "通過" : "失敗"}
                        </p>
                        {oidcTestResult.note && <p className="text-dim">{oidcTestResult.note}</p>}
                      </div>
                    )}

                    <div className="flex flex-wrap justify-end gap-2">
                      <Button
                        variant="secondary"
                        size="sm"
                        isDisabled={oidcTesting || !oidcForm.enabled}
                        onPress={testOIDC}
                      >
                        {oidcTesting ? "測試中…" : "測試連線"}
                      </Button>
                      <Button
                        variant="primary"
                        size="sm"
                        isDisabled={oidcSaving}
                        onPress={saveOIDC}
                      >
                        {oidcSaving ? "驗證並保存中…" : "保存 SSO 設定"}
                      </Button>
                    </div>
                  </div>
                </div>
              )}
            </Card.Content>

            {section !== "telegram" && section !== "proxy" && section !== "security" && (
              <Card.Footer className="justify-end">
                <Button
                  variant="primary"
                  isDisabled={saving}
                  onPress={saveCurrentSection}
                >
                  {saving ? "保存中…" : "保存"}
                </Button>
              </Card.Footer>
            )}
          </Card>
        </div>
      )}
    </div>
  );
}
