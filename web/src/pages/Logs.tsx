import { useCallback, useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { RefreshCw } from "lucide-react";
import { api, fmtTime, LogRow } from "../api";
import { StatusChip } from "../components/chip";
import { notify } from "../components/toast-provider";
import { logLevelLabel } from "../lib/labels";

// Logs 頁：事件流（任務狀態變化、錯誤）過濾查詢（架構 §9.1 日誌過濾）。
export default function Logs() {
  const [rows, setRows] = useState<LogRow[]>([]);
  const [level, setLevel] = useState("");

  const load = useCallback(async () => {
    try {
      const data = await api.get<{ items: LogRow[] }>(
        `/api/logs?level=${level}&page_size=100`,
      );
      setRows(data.items);
    } catch (e: any) {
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
              <span className="font-medium text-main">{r.type}</span>
              <span className="break-all text-soft">
                {JSON.stringify(r.payload)}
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
