import { useEffect, useState } from "react";
import { Card } from "../components/ui/card";
import { api, humanBytes, Stats } from "../api";
import { StatusChip } from "../components/chip";
import { StatusPage } from "../components/status-page";

// Dashboard：任務計數、速度、磁碟用量（架構 §9.1）。
export default function Dashboard() {
  const [stats, setStats] = useState<Stats | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    const load = () =>
      api
        .get<Stats>("/api/stats")
        .then((s) => {
          setError("");
          setStats(s);
        })
        .catch((e) => setError(e.message));
    load();
    const timer = setInterval(load, 3000);
    return () => clearInterval(timer);
  }, []);

  if (error && !stats) return <StatusPage code={503} message={error} />;
  if (!stats) return <p className="text-sm text-dim">載入中…</p>;

  const cards: { label: string; value: string }[] = [
    { label: "進行中任務", value: String(stats.tasks_active) },
    { label: "已完成", value: String(stats.tasks_completed) },
    { label: "失敗", value: String(stats.tasks_failed) },
    { label: "已登記檔案", value: String(stats.files) },
    { label: "已上傳檔案", value: String(stats.files_uploaded) },
    { label: "上傳速度", value: humanBytes(Math.round(stats.upload_speed_bps)) + "/s" },
    { label: "磁碟可用", value: humanBytes(stats.disk_free_bytes) },
  ];

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-lg font-semibold">總覽</h1>
        <div className="flex items-center gap-2 text-xs text-dim">
          <span>Telegram 會話</span>
          <StatusChip
            status={stats.session ? "enabled" : "disabled"}
            label={stats.session ? "已登入" : "未登入"}
          />
        </div>
      </div>

      <div className="grid grid-cols-2 gap-4 sm:grid-cols-4">
        {cards.map((c) => (
          <Card key={c.label} className="border border-line bg-panel">
            <Card.Content className="p-4">
              <div className="text-xs text-dim">{c.label}</div>
              <div className="mt-1.5 text-2xl font-semibold tracking-tight text-main">
                {c.value}
              </div>
            </Card.Content>
          </Card>
        ))}
      </div>
    </div>
  );
}
