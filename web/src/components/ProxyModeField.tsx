import { CustomSelect } from "./ui/select";
import { navigatePath } from "../lib/router";

export type ProxyMode = "direct" | "resolve_only" | "all";

export interface ExternalProxyEntry {
  id: string;
  name: string;
  url: string;
}

export const PROXY_MODE_OPTIONS: { value: ProxyMode; label: string }[] = [
  { value: "direct", label: "本次直連（不走代理）" },
  { value: "resolve_only", label: "僅解析走代理，下載轉直連（省流量）" },
  { value: "all", label: "解析與下載全程走代理" },
];

// 從 /api/settings 回應提取外部下載代理清單（自動向下相容舊單一 proxy 欄位）
export function parseProxiesFromSettings(settings: {
  external?: {
    proxies?: ExternalProxyEntry[];
    proxy?: string;
    mediafire_proxy?: string;
  };
}): ExternalProxyEntry[] {
  const list = settings.external?.proxies;
  if (Array.isArray(list)) {
    return list.filter((it) => it && typeof it.url === "string" && it.url.trim() !== "");
  }
  const legacy = (settings.external?.proxy || settings.external?.mediafire_proxy || "").trim();
  if (legacy) {
    return [{ id: "default", name: "預設代理", url: legacy }];
  }
  return [];
}

// 脫敏代理 URL 中的帳號密碼，避免於下拉選單或卡片列表暴露憑證
export function redactProxyURL(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return "";
  try {
    const u = new URL(trimmed);
    if (u.username || u.password) {
      return `${u.protocol}//***@${u.host}${u.pathname === "/" ? "" : u.pathname}`;
    }
    return `${u.protocol}//${u.host}${u.pathname === "/" ? "" : u.pathname}`;
  } catch {
    return trimmed;
  }
}

export function formatProxyOptionLabel(entry: ExternalProxyEntry): string {
  const safe = redactProxyURL(entry.url);
  return safe && safe !== entry.name ? `${entry.name}（${safe}）` : entry.name;
}

function modeHint(value: ProxyMode, hasProxy: boolean): { text: string; warn: boolean } {
  if (!hasProxy) {
    if (value !== "direct") {
      return {
        text: "尚未在「設定 → 外部下載代理」新增任何代理，此選項將自動退回本機直連。",
        warn: true,
      };
    }
    return {
      text: "尚未新增外部下載代理；如需使用代理，可至設定頁新增一或多個出口代理。",
      warn: false,
    };
  }
  switch (value) {
    case "resolve_only":
      return {
        text: "解析頁面／API 取直鏈時走指定代理，大檔本體切換回伺服器本機直連以節省代理流量。",
        warn: false,
      };
    case "all":
      return {
        text: "頁面解析與檔案本體下載全程透過指定代理（完全不影響 Telegram 下載）。",
        warn: false,
      };
    default:
      return {
        text: "本次解析與下載皆由伺服器本機直連，不經過任何外部代理。",
        warn: false,
      };
  }
}

export function ProxyModeField({
  value,
  onChange,
  proxies,
  proxyID,
  onProxyIDChange,
  compact = false,
  label = "本次代理模式",
}: {
  value: ProxyMode;
  onChange: (next: ProxyMode) => void;
  proxies: ExternalProxyEntry[];
  proxyID: string;
  onProxyIDChange: (nextID: string) => void;
  compact?: boolean;
  label?: string;
}) {
  const hasProxy = proxies.length > 0;
  const hint = modeHint(value, hasProxy);
  const effectiveProxyID =
    proxies.some((p) => p.id === proxyID) ? proxyID : (proxies[0]?.id ?? "");

  const proxyOptions = proxies.map((p) => ({
    value: p.id,
    label: formatProxyOptionLabel(p),
  }));

  if (compact) {
    return (
      <div className="space-y-1.5">
        <div className="grid gap-2 sm:grid-cols-2">
          <div className="space-y-1">
            <span className="block text-[11px] font-medium text-soft">{label}</span>
            <CustomSelect
              value={value}
              onValueChange={(v) => onChange(v as ProxyMode)}
              options={PROXY_MODE_OPTIONS}
            />
          </div>
          {value !== "direct" && hasProxy && (
            <div className="space-y-1">
              <span className="block text-[11px] font-medium text-soft">選用外部代理</span>
              <CustomSelect
                value={effectiveProxyID}
                onValueChange={onProxyIDChange}
                options={proxyOptions}
              />
            </div>
          )}
        </div>
        {!hasProxy && value !== "direct" && (
          <p className="text-[11px] text-amber-500">
            {hint.text}{" "}
            <button
              type="button"
              onClick={() => navigatePath("/settings/proxy")}
              className="underline hover:text-amber-400"
            >
              前往新增代理
            </button>
          </p>
        )}
      </div>
    );
  }

  return (
    <div className="space-y-2">
      <div className={value !== "direct" && hasProxy ? "grid gap-3 sm:grid-cols-2" : "space-y-1.5"}>
        <div className="space-y-1.5">
          <div className="flex items-center justify-between gap-2">
            <label className="block text-xs font-medium text-main">{label}</label>
            {!(value !== "direct" && hasProxy) && (
              <button
                type="button"
                onClick={() => navigatePath("/settings/proxy")}
                className="text-[11px] text-dim underline-offset-2 hover:text-main hover:underline"
              >
                {hasProxy ? `管理外部代理（${proxies.length}）` : "前往新增外部代理"}
              </button>
            )}
          </div>
          <CustomSelect
            value={value}
            onValueChange={(v) => onChange(v as ProxyMode)}
            options={PROXY_MODE_OPTIONS}
          />
        </div>

        {value !== "direct" && hasProxy && (
          <div className="space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <label className="block text-xs font-medium text-main">選用出口代理</label>
              <button
                type="button"
                onClick={() => navigatePath("/settings/proxy")}
                className="text-[11px] text-dim underline-offset-2 hover:text-main hover:underline"
              >
                管理代理（{proxies.length}）
              </button>
            </div>
            <CustomSelect
              value={effectiveProxyID}
              onValueChange={onProxyIDChange}
              options={proxyOptions}
            />
          </div>
        )}
      </div>

      <p
        className={`text-[11px] leading-relaxed ${
          hint.warn ? "text-amber-500" : "text-dim"
        }`}
      >
        {hint.text}
      </p>
    </div>
  );
}
