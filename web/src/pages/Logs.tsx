import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { RefreshCw } from "lucide-react";
import { api, fmtTime, humanBytes, LogRow } from "../api";
import { StatusChip } from "../components/chip";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import { notify } from "../components/toast-provider";
import {
  eventTypeLabel,
  logLevelLabel,
  RCLONE_ACTION_LABELS,
  resumeActionLabel,
  statusLabel,
} from "../lib/labels";

function formatEventPayload(type: string, payload: unknown): string {
  if (!payload || typeof payload !== "object") {
    return payload ? String(payload) : "-";
  }
  const obj = payload as Record<string, unknown>;
  if (type === "task_status") {
    const parts: string[] = [];
    if (typeof obj.status === "string" && obj.status) {
      parts.push(`狀態：${statusLabel(obj.status)}`);
    }
    if (typeof obj.error === "string" && obj.error) {
      parts.push(`原因：${obj.error}`);
    }
    if (typeof obj.resume_action === "string" && obj.resume_action) {
      parts.push(`建議：${resumeActionLabel(obj.resume_action)}`);
    }
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "local_cleanup") {
    const parts: string[] = [];
    if (typeof obj.deleted === "number") parts.push(`刪除 ${obj.deleted} 個檔案`);
    if (typeof obj.freed_bytes === "number") parts.push(`釋放 ${humanBytes(obj.freed_bytes)}`);
    if (typeof obj.folder === "string" && obj.folder) parts.push(`資料夾：${obj.folder}`);
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "rclone_config") {
    const parts: string[] = [];
    if (typeof obj.action === "string" && obj.action) {
      parts.push(`操作：${RCLONE_ACTION_LABELS[obj.action] ?? obj.action}`);
    }
    if (typeof obj.remote === "string" && obj.remote) parts.push(`遠端：${obj.remote}`);
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "upload_adaptive") {
    const parts: string[] = [];
    if (typeof obj.label === "string" && obj.label) parts.push(`模式：${obj.label}`);
    if (typeof obj.files === "number") parts.push(`${obj.files} 個檔案`);
    if (typeof obj.total_bytes === "number" && obj.total_bytes > 0) {
      parts.push(humanBytes(obj.total_bytes));
    }
    if (typeof obj.concurrency === "number") parts.push(`併發 ${obj.concurrency}`);
    if (typeof obj.buffer_size === "string" && obj.buffer_size) {
      parts.push(`緩衝 ${obj.buffer_size}`);
    }
    if (typeof obj.multi_thread_streams === "number" && obj.multi_thread_streams > 0) {
      parts.push(`單檔 ${obj.multi_thread_streams} 線程`);
    }
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "mediafire_stage") {
    const parts: string[] = [];
    if (typeof obj.file === "string" && obj.file) parts.push(`檔案：${obj.file}`);
    if (typeof obj.stage === "string" && obj.stage) parts.push(obj.stage);
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "chrome_install") {
    const parts: string[] = [];
    if (typeof obj.variant === "string" && obj.variant) parts.push(obj.variant);
    if (typeof obj.version === "string" && obj.version) parts.push(`v${obj.version}`);
    if (typeof obj.platform === "string" && obj.platform) parts.push(obj.platform);
    if (typeof obj.path === "string" && obj.path) parts.push(obj.path);
    if (parts.length > 0) return parts.join(" · ");
  }
  if (type === "auth_password_changed") {
    const parts: string[] = [];
    if (typeof obj.revoked_sessions === "number" && obj.revoked_sessions > 0) {
      parts.push(`已撤銷其他會話：${obj.revoked_sessions}`);
    }
    if (typeof obj.ip === "string" && obj.ip) parts.push(`來源：${obj.ip}`);
    if (parts.length > 0) return parts.join(" · ");
  }
  if (typeof obj.message === "string" && obj.message) {
    const prefix = typeof obj.node === "string" && obj.node ? `[${obj.node}] ` : "";
    return `${prefix}${obj.message}`;
  }
  return JSON.stringify(payload);
}

// Logs 頁：事件流（任務狀態變化、錯誤）過濾查詢（架構 §9.1 日誌過濾）。
export default function Logs() {
  const [rows, setRows] = useState<LogRow[]>([]);
  const [level, setLevel] = useState("");
  const reqIdRef = useRef(0);

  const load = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    try {
      const data = await api.get<{ items: LogRow[] }>(
        `/api/logs?level=${level}&page_size=100`,
      );
      if (reqId !== reqIdRef.current) return;
      setRows(data.items);
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      notify.error(e.message);
    }
  }, [level]);

  useEffect(() => {
    load();
    const timer = setInterval(load, 3000);
    return () => clearInterval(timer);
  }, [load]);

  const LEVEL_STATUS: Record<string, string> = {
    info: "done",
    warn: "paused",
    error: "failed",
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <h1 className="text-lg font-semibold">日誌</h1>
          {["", "info", "warn", "error"].map((l) => (
            <Button
              key={l || "all"}
              size="sm"
              variant={level === l ? "primary" : "secondary"}
              onPress={() => setLevel(l)}
            >
              {l ? logLevelLabel(l) : "全部"}
            </Button>
          ))}
        </div>
        <Button size="sm" variant="secondary" onPress={() => load()}>
          <RefreshCw className="h-3.5 w-3.5" />
          <span>重新整理</span>
        </Button>
      </div>

      <Card className="border border-line bg-panel">
        <Card.Content className="divide-y divide-line p-0 font-mono text-xs">
          {rows.map((r) => (
            <div
              key={r.id}
              className="flex flex-wrap items-center gap-2 px-4 py-2"
            >
              <span className="text-dim">{fmtTime(r.ts)}</span>
              <StatusChip
                status={LEVEL_STATUS[r.level] ?? "pending"}
                label={logLevelLabel(r.level)}
              />
              {r.task_id > 0 && (
                <span className="text-soft">任務 #{r.task_id}</span>
              )}
              <span className="font-medium text-main">{eventTypeLabel(r.type)}</span>
              {r.payload &&
                typeof r.payload === "object" &&
                typeof r.payload.error_code === "string" &&
                r.payload.error_code && (
                  <ErrorCodeBadge code={r.payload.error_code} compact />
                )}
              <span
                className="break-all text-soft"
                title={typeof r.payload === "string" ? r.payload : JSON.stringify(r.payload)}
              >
                {formatEventPayload(r.type, r.payload)}
              </span>
            </div>
          ))}
          {rows.length === 0 && (
            <p className="px-4 py-6 text-center text-sm text-dim">暫無日誌。</p>
          )}
        </Card.Content>
      </Card>
    </div>
  );
}
