import { useCallback, useEffect, useState } from "react";
import { DownloadCloud, Power, RefreshCw } from "lucide-react";
import { api, UpdateCheckResult } from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";

interface SystemInfo {
  version: string;
  commit: string;
  go_version: string;
  goos: string;
  goarch: string;
  started_at: number;
  uptime_seconds: number;
  data_dir: string;
  db_path: string;
  listen: string;
  tasks_total: number;
  tasks_active: number;
  tasks_pending: number;
  download_workers: number;
}

function formatUptime(sec: number): string {
  const s = Math.max(0, Math.floor(sec));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = s % 60;
  if (d > 0) return `${d} 天 ${h} 小時 ${m} 分`;
  if (h > 0) return `${h} 小時 ${m} 分 ${r} 秒`;
  if (m > 0) return `${m} 分 ${r} 秒`;
  return `${r} 秒`;
}

// 仿 SaveAny-Bot「系統」專頁：運行狀態橫幅 + 運行資訊表 + GitHub Releases 版本更新。
export default function SystemPage() {
  const [info, setInfo] = useState<SystemInfo | null>(null);
  const [loading, setLoading] = useState(true);
  const [restartOpen, setRestartOpen] = useState(false);
  const [restarting, setRestarting] = useState(false);

  const [updateInfo, setUpdateInfo] = useState<UpdateCheckResult | null>(null);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [applyingUpdate, setApplyingUpdate] = useState(false);

  const load = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const res = await api.get<SystemInfo>("/api/system/info");
      setInfo(res);
    } catch (e: any) {
      if (!silent) notify.error(e.message);
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    load(false);
    const timer = window.setInterval(() => load(true), 10000);
    return () => window.clearInterval(timer);
  }, [load]);

  const confirmRestart = async () => {
    setRestarting(true);
    try {
      const res = await api.post<{ message?: string }>("/api/system/restart");
      notify.success(res.message || "正在重啟服務，請數秒後重新整理頁面");
      setRestartOpen(false);
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setRestarting(false);
    }
  };

  const checkUpdate = async () => {
    setCheckingUpdate(true);
    try {
      const res = await api.get<UpdateCheckResult>("/api/system/update");
      setUpdateInfo(res);
      if (res.update_available) {
        notify.info(`發現新版本 ${res.latest_version}`);
      } else {
        notify.success(`目前已是最新版本（${res.current_version}）`);
      }
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setCheckingUpdate(false);
    }
  };

  const applyUpdate = async () => {
    setApplyingUpdate(true);
    try {
      const res = await api.post<{ ok?: boolean; latest_version?: string; message?: string }>(
        "/api/system/update",
      );
      notify.success(
        res.message ||
          `已套用更新至 ${res.latest_version || updateInfo?.latest_version}，服務正在重啟…`,
      );
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setApplyingUpdate(false);
    }
  };

  const rows: { label: string; value: string; mono?: boolean }[] = info
    ? [
        { label: "版本", value: info.version, mono: true },
        { label: "提交版本", value: info.commit, mono: true },
        { label: "執行環境", value: `${info.go_version} (${info.goos}/${info.goarch})`, mono: true },
        { label: "資料目錄", value: info.data_dir, mono: true },
        { label: "資料庫", value: info.db_path, mono: true },
        { label: "管理介面位址", value: window.location.host || info.listen, mono: true },
      ]
    : [];

  return (
    <div className="space-y-6">
      {/* 標題列 + 刷新與重啟 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight text-main">系統</h1>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="secondary" isDisabled={loading} onPress={load}>
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            <span>重新整理</span>
          </Button>
          <Button
            size="sm"
            variant="secondary"
            className="text-red-500 hover:text-red-600"
            onPress={() => setRestartOpen(true)}
          >
            <Power className="h-3.5 w-3.5" />
            <span>重啟進程</span>
          </Button>
        </div>
      </div>

      {/* 卡片 1：運行狀態橫幅（仿 SaveAny-Bot 系統頁） */}
      <Card>
        <Card.Content className="grid gap-6 py-5 md:grid-cols-12 md:items-center">
          <div className="space-y-1.5 md:col-span-6">
            <div className="inline-flex items-center gap-1.5 rounded-full bg-emerald-500/12 px-2.5 py-0.5 text-xs font-medium text-emerald-700 dark:text-emerald-400">
              <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
              <span>進程運行中</span>
            </div>
            <div className="text-2xl font-bold tracking-tight text-main">
              {info?.version || "—"}
            </div>
            <div className="font-mono text-xs text-dim">
              {info ? `${info.commit} · ${info.goos}/${info.goarch}` : "載入中…"}
            </div>
          </div>

          <div className="grid grid-cols-3 gap-4 md:col-span-6">
            <div>
              <div className="text-xs text-dim">運行時長</div>
              <div className="mt-1 text-lg font-semibold text-main">
                {info ? formatUptime(info.uptime_seconds) : "—"}
              </div>
            </div>
            <div>
              <div className="text-xs text-dim">進行中任務</div>
              <div className="mt-1 text-lg font-semibold text-main">
                {info ? info.tasks_active : "—"}
              </div>
              <div className="text-[11px] text-dim">
                {info ? `${info.tasks_pending} 個排隊 · 共 ${info.tasks_total}` : ""}
              </div>
            </div>
            <div>
              <div className="text-xs text-dim">任務併發數</div>
              <div className="mt-1 text-lg font-semibold text-main">
                {info ? info.download_workers : "—"}
              </div>
            </div>
          </div>
        </Card.Content>
      </Card>

      {/* 卡片 2：運行資訊 */}
      <Card>
        <Card.Header className="flex flex-row items-center justify-between gap-2 pb-3">
          <Card.Title className="text-sm font-semibold">運行資訊</Card.Title>
          {info && (
            <span className="rounded-md bg-sky-500/12 px-2 py-0.5 font-mono text-[11px] font-medium text-sky-700 dark:text-sky-400">
              {info.goos}/{info.goarch}
            </span>
          )}
        </Card.Header>
        <Card.Content className="space-y-3 pt-1 text-sm">
          {rows.map((r) => (
            <div
              key={r.label}
              className="grid grid-cols-1 gap-1 sm:grid-cols-[140px_1fr] sm:items-center"
            >
              <span className="text-xs text-dim">{r.label}</span>
              <span
                className={
                  r.mono
                    ? "truncate font-mono text-xs text-main"
                    : "truncate text-xs text-main"
                }
                title={r.value}
              >
                {r.value || "—"}
              </span>
            </div>
          ))}
        </Card.Content>
      </Card>

      {/* 卡片 3：版本更新 */}
      <Card>
        <Card.Header className="flex flex-row items-center justify-between gap-4">
          <Card.Title className="text-sm font-semibold">版本更新</Card.Title>
          <Button
            size="sm"
            variant="secondary"
            isDisabled={checkingUpdate}
            onPress={checkUpdate}
          >
            <RefreshCw
              className={`h-3.5 w-3.5 ${checkingUpdate ? "animate-spin" : ""}`}
            />
            <span>{checkingUpdate ? "檢查中…" : "檢查更新"}</span>
          </Button>
        </Card.Header>
        <Card.Content className="space-y-3 text-xs">
          {!updateInfo ? (
            <p className="text-dim">尚未檢查（點擊右上角「檢查更新」比對 GitHub Releases 最新版本）</p>
          ) : (
            <>
              <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-line bg-panel2/40 p-3.5">
                <div className="space-y-1">
                  <div className="text-sm text-main">
                    目前版本：<code className="font-mono">{updateInfo.current_version}</code>
                    {" · "}最新版本：<code className="font-mono font-semibold">{updateInfo.latest_version}</code>
                  </div>
                  <div className="font-mono text-[11px] text-dim">
                    產物：{updateInfo.asset_name}
                    {updateInfo.sha256 ? ` · SHA-256: ${updateInfo.sha256.slice(0, 16)}…` : ""}
                  </div>
                </div>
                {updateInfo.update_available && updateInfo.can_apply ? (
                  <Button
                    size="sm"
                    variant="primary"
                    isDisabled={applyingUpdate}
                    onPress={applyUpdate}
                  >
                    <DownloadCloud className="h-3.5 w-3.5" />
                    <span>{applyingUpdate ? "更新中…" : "一鍵更新並重啟"}</span>
                  </Button>
                ) : (
                  <StatusChip
                    status={updateInfo.update_available ? "paused" : "completed"}
                    label={
                      updateInfo.update_available
                        ? updateInfo.reason || "無法線上套用"
                        : "已是最新版本"
                    }
                  />
                )}
              </div>

              {updateInfo.release_notes && (
                <pre className="max-h-48 overflow-auto whitespace-pre-wrap rounded-xl border border-line bg-panel2/40 p-3 font-mono text-xs text-soft">
                  {updateInfo.release_notes}
                </pre>
              )}
            </>
          )}
        </Card.Content>
      </Card>

      <ConfirmDialog
        open={restartOpen}
        title="重啟進程"
        description="確定要立即重啟 omniarchive 服務嗎？進行中的下載與上傳任務會保留斷點並在重啟後自動恢復。"
        confirmLabel="確認重啟"
        busy={restarting}
        onConfirm={confirmRestart}
        onClose={() => setRestartOpen(false)}
      />
    </div>
  );
}
