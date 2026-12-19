import { useCallback, useEffect, useRef, useState } from "react";
import { DownloadCloud, Play, RefreshCw, Square, Trash2, XCircle } from "lucide-react";
import { api, humanBytes } from "../api";
import { StatusChip } from "./chip";
import { ExternalProxyEntry } from "./ProxyModeField";
import { notify } from "./toast-provider";
import { Button } from "./ui/button";
import { CustomSelect } from "./ui/select";

export type ManagedToolName = "7z" | "aria2" | "ytdlp" | "rclone";

interface ToolInstallState {
  status: "idle" | "running" | "completed" | "failed" | "cancelled";
  phase?: string;
  version?: string;
  downloaded_bytes: number;
  total_bytes: number;
  percent: number;
  installed_path?: string;
  binary_version?: string;
  message?: string;
  error?: string;
}

interface ToolStatusView {
  name: string;
  label: string;
  platform: string;
  supported: boolean;
  configured_path: string;
  effective_path: string;
  available: boolean;
  managed_path?: string;
  managed_version?: string;
  daemon_running?: boolean;
  daemon_pid?: number;
  daemon_rpc_url?: string;
  daemon_error?: string;
  install: ToolInstallState;
}

const PHASE_LABELS: Record<string, string> = {
  query: "查詢官方最新版本",
  download: "下載官方安裝包",
  extract: "解壓並設定執行權限",
  verify: "驗證執行檔",
  configure: "寫入設定",
  completed: "安裝完成",
};

const DIRECT_PROXY = "__direct__";

interface ToolInstallCardProps {
  tool: ManagedToolName;
  title: string;
  proxies: ExternalProxyEntry[];
  disabled?: boolean;
  onSettingsChanged?: () => void;
}

// 通用依賴工具模組卡片（7z / aria2 / yt-dlp / rclone），樣式與 Chrome 模組一致。
export function ToolInstallCard({
  tool,
  title,
  proxies,
  disabled = false,
  onSettingsChanged,
}: ToolInstallCardProps) {
  const [status, setStatus] = useState<ToolStatusView | null>(null);
  const [proxyID, setProxyID] = useState(DIRECT_PROXY);
  const [busy, setBusy] = useState(false);
  const [daemonBusy, setDaemonBusy] = useState(false);
  const prevStatusRef = useRef<string>("idle");

  const loadStatus = useCallback(async () => {
    try {
      const st = await api.get<ToolStatusView>(`/api/settings/tools/${tool}/status`);
      setStatus(st);
      const prev = prevStatusRef.current;
      const cur = st.install?.status ?? "idle";
      prevStatusRef.current = cur;
      if (prev === "running" && cur === "completed") {
        notify.success(st.install.message || `${title}已安裝並生效`);
        onSettingsChanged?.();
      } else if (prev === "running" && cur === "failed") {
        notify.error(st.install.error || `${title}安裝失敗`);
      } else if (prev === "running" && cur === "cancelled") {
        notify.info(`已取消${title}安裝`);
      }
    } catch {
      // 單次輪詢失敗不彈窗干擾
    }
  }, [tool, title, onSettingsChanged]);

  useEffect(() => {
    prevStatusRef.current = "idle";
    loadStatus();
  }, [loadStatus]);

  useEffect(() => {
    if (status?.install?.status !== "running") return;
    const timer = window.setInterval(loadStatus, 1200);
    return () => window.clearInterval(timer);
  }, [status?.install?.status, loadStatus]);

  const startInstall = async () => {
    setBusy(true);
    try {
      await api.post(`/api/settings/tools/${tool}/install`, {
        proxy_id: proxyID === DIRECT_PROXY ? "" : proxyID,
      });
      prevStatusRef.current = "running";
      notify.info(`已開始背景安裝 ${title}`);
      await loadStatus();
    } catch (e: any) {
      notify.error(e.message || `啟動 ${title} 安裝失敗`);
    } finally {
      setBusy(false);
    }
  };

  const cancelInstall = async () => {
    try {
      await api.post(`/api/settings/tools/${tool}/install/cancel`, {});
      await loadStatus();
    } catch (e: any) {
      notify.error(e.message || "取消安裝失敗");
    }
  };

  const removeManaged = async () => {
    setBusy(true);
    try {
      const st = await api.del<ToolStatusView>(`/api/settings/tools/${tool}/managed`);
      setStatus(st);
      notify.success(`已移除託管版 ${title}`);
      onSettingsChanged?.();
    } catch (e: any) {
      notify.error(e.message || `移除託管版 ${title} 失敗`);
    } finally {
      setBusy(false);
    }
  };

  const toggleAria2Daemon = async (action: "start" | "stop") => {
    setDaemonBusy(true);
    try {
      const st = await api.post<ToolStatusView>("/api/settings/tools/aria2/daemon", { action });
      setStatus(st);
      notify.success(action === "start" ? "託管 Aria2 Next RPC 已啟動" : "託管 Aria2 Next RPC 已停止");
      onSettingsChanged?.();
    } catch (e: any) {
      notify.error(e.message || "操作 Aria2 Next RPC 失敗");
    } finally {
      setDaemonBusy(false);
    }
  };

  const isRunning = status?.install?.status === "running";

  return (
    <div className="space-y-3.5 rounded-xl border border-line bg-panel2/30 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-sm font-semibold text-main">{title}</span>
          {status && (
            <StatusChip
              status={status.available ? "enabled" : "disabled"}
              label={status.available ? "已就緒" : "未安裝"}
            />
          )}
          {status?.platform && (
            <span className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[10px] text-soft">
              {status.platform}
            </span>
          )}
        </div>
        <div className="flex items-center gap-1.5">
          <Button size="sm" variant="secondary" isDisabled={busy} onPress={loadStatus}>
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重新檢測</span>
          </Button>
          {status?.managed_path && !isRunning && (
            <Button size="sm" variant="secondary" isDisabled={busy} onPress={removeManaged}>
              <Trash2 className="h-3.5 w-3.5 text-red-500" />
              <span className="text-red-500">移除託管版</span>
            </Button>
          )}
        </div>
      </div>

      {status && (
        <div className="space-y-1 text-xs text-soft">
          {status.effective_path ? (
            <p className="truncate">
              目前生效路徑：
              <code className="rounded bg-panel px-1.5 py-0.5 font-mono text-[11px] text-main">
                {status.effective_path}
              </code>
            </p>
          ) : (
            <p className="text-dim">尚未偵測到可用的執行檔</p>
          )}
          {status.managed_version && (
            <p className="text-dim">
              程式託管版本：<span className="font-mono">{status.managed_version}</span>
            </p>
          )}
        </div>
      )}

      {/* Aria2 內建託管 RPC 守護進程開關 */}
      {tool === "aria2" && status?.available && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line/80 bg-panel px-3 py-2 text-xs">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-main">本機託管 RPC</span>
            <StatusChip
              status={status.daemon_running ? "enabled" : "disabled"}
              label={status.daemon_running ? `運行中 (PID ${status.daemon_pid})` : "已停止"}
            />
            {status.daemon_running && status.daemon_rpc_url && (
              <code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[11px] text-soft">
                {status.daemon_rpc_url}
              </code>
            )}
            {!status.daemon_running && status.daemon_error && (
              <span className="text-red-500">{status.daemon_error}</span>
            )}
          </div>
          {status.daemon_running ? (
            <Button
              size="sm"
              variant="secondary"
              isDisabled={daemonBusy || isRunning}
              onPress={() => toggleAria2Daemon("stop")}
            >
              <Square className="h-3 w-3" />
              <span>停止 RPC</span>
            </Button>
          ) : (
            <Button
              size="sm"
              variant="secondary"
              isDisabled={daemonBusy || isRunning}
              onPress={() => toggleAria2Daemon("start")}
            >
              <Play className="h-3 w-3" />
              <span>啟動 RPC</span>
            </Button>
          )}
        </div>
      )}

      <div className="grid gap-3 md:grid-cols-2 md:items-end">
        <div className="space-y-1.5">
          <label className="block text-xs font-medium text-main">下載來源代理（選填）</label>
          <CustomSelect
            value={proxyID}
            onValueChange={setProxyID}
            disabled={isRunning}
            options={[
              { value: DIRECT_PROXY, label: "不使用代理（直連）" },
              ...proxies.map((p) => ({ value: p.id, label: p.name })),
            ]}
          />
        </div>

        <div className="flex items-center gap-2">
          {isRunning ? (
            <Button size="sm" variant="danger" className="w-full" onPress={cancelInstall}>
              <XCircle className="h-3.5 w-3.5" />
              <span>取消安裝</span>
            </Button>
          ) : (
            <Button
              size="sm"
              variant="primary"
              className="w-full"
              isDisabled={busy || disabled || (status !== null && !status.supported)}
              onPress={startInstall}
            >
              <DownloadCloud className="h-3.5 w-3.5" />
              <span>{status?.managed_path ? "更新託管版本" : "一鍵安裝並自動配置"}</span>
            </Button>
          )}
        </div>
      </div>

      {isRunning && status && (
        <div className="space-y-1.5 rounded-lg border border-sky-500/30 bg-sky-500/5 px-3 py-2.5 text-xs">
          <div className="flex flex-wrap items-center justify-between gap-2 text-main">
            <span className="font-medium">
              {PHASE_LABELS[status.install.phase || ""] || "安裝中"}
              {status.install.version ? ` · ${status.install.version}` : ""}
            </span>
            <span className="font-mono text-soft">
              {status.install.total_bytes > 0
                ? `${humanBytes(status.install.downloaded_bytes)} / ${humanBytes(status.install.total_bytes)} (${status.install.percent}%)`
                : status.install.downloaded_bytes > 0
                  ? humanBytes(status.install.downloaded_bytes)
                  : "準備中…"}
            </span>
          </div>
          <div className="h-1.5 w-full overflow-hidden rounded-full bg-panel2">
            <div
              className="h-full rounded-full bg-sky-500 transition-all duration-300"
              style={{ width: `${Math.max(4, status.install.percent || 0)}%` }}
            />
          </div>
          {status.install.message && (
            <p className="text-[11px] text-dim">{status.install.message}</p>
          )}
        </div>
      )}

      {status?.install.status === "completed" && (
        <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-3 py-2 text-xs text-emerald-700 dark:text-emerald-400">
          <p className="font-medium">{status.install.message}</p>
          {status.install.installed_path && (
            <p className="mt-1 truncate font-mono text-[11px] text-soft">
              已寫入路徑：{status.install.installed_path}
              {status.install.binary_version ? `（${status.install.binary_version}）` : ""}
            </p>
          )}
        </div>
      )}

      {status?.install.status === "failed" && (
        <div className="rounded-lg border border-red-500/30 bg-red-500/5 px-3 py-2 text-xs text-red-500">
          安裝失敗：{status.install.error || "未知錯誤"}
        </div>
      )}
    </div>
  );
}
