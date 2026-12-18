import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Plus, RefreshCw } from "lucide-react";
import { api, fmtTime, humanBytes, Stats, Task } from "../api";
import { StatusChip } from "../components/chip";
import { Table } from "../components/table-lazy";
import { notify } from "../components/toast-provider";
import { phaseLabel, statusLabel, taskTypeLabel } from "../lib/labels";
import TaskCreateModal from "./TaskCreateModal";
import TaskDetailModal from "./TaskDetailModal";

const FILTERS = [
  "",
  "pending",
  "scanning",
  "downloading",
  "extracting",
  "uploading",
  "completed",
  "failed",
  "paused",
  "cancelled",
];

export default function TasksPage() {
  const [tasks, setTasks] = useState<Task[]>([]);
  const [stats, setStats] = useState<Stats | null>(null);
  const [statusFilter, setStatusFilter] = useState("");
  const [createOpen, setCreateOpen] = useState(false);
  const [detailId, setDetailId] = useState<number | null>(null);
  const [page, setPage] = useState(1);
  const [total, setTotal] = useState(0);
  const pageSize = 50;
  const reqIdRef = useRef(0);

  const loadTasks = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    try {
      const data = await api.get<{ items: Task[]; total: number }>(
        `/api/tasks?status=${statusFilter}&page=${page}&page_size=${pageSize}`,
      );
      if (reqId !== reqIdRef.current) return;
      setTasks(data.items ?? []);
      setTotal(data.total ?? 0);
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      notify.error(e.message);
    }
  }, [statusFilter, page]);

  const pages = Math.max(1, Math.ceil(total / pageSize));

  useEffect(() => {
    loadTasks();
    const timer = setInterval(loadTasks, 3000);
    return () => clearInterval(timer);
  }, [loadTasks]);

  useEffect(() => {
    const load = () =>
      api.get<Stats>("/api/stats").then(setStats).catch(() => {});
    load();
    const timer = setInterval(load, 3000);
    return () => clearInterval(timer);
  }, []);

  const act = async (id: number, action: string) => {
    await api.post(`/api/tasks/${id}/${action}`);
    await loadTasks();
  };

  const uploadArtifacts = async (id: number) => {
    const t = await api.post<{ id: number }>(`/api/tasks/${id}/upload`, {});
    notify.success(
      `上傳任務 #${t.id} 已建立（僅上傳，絕不重新下載），調度器將自動執行。`,
    );
    await loadTasks();
  };

  const cards = [
    { label: "進行中", value: stats?.tasks_active ?? 0 },
    { label: "已完成", value: stats?.tasks_completed ?? 0 },
    { label: "失敗", value: stats?.tasks_failed ?? 0 },
    { label: "任務總數", value: stats?.tasks_total ?? 0 },
  ];

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold">任務</h1>
          <p className="mt-1 text-xs text-dim">掃描、下載與上傳任務的執行佇列</p>
        </div>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="secondary" onPress={() => loadTasks()}>
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重新整理</span>
          </Button>
          <Button
            size="sm"
            variant="primary"
            onPress={() => setCreateOpen(true)}
          >
            <Plus className="h-3.5 w-3.5" />
            <span>新增任務</span>
          </Button>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-4 md:grid-cols-4">
        {cards.map((c) => (
          <Card key={c.label} className="border border-line bg-panel">
            <Card.Content className="p-4">
              <p className="text-xs text-dim">{c.label}</p>
              <p className="mt-1 text-2xl font-semibold">{c.value}</p>
            </Card.Content>
          </Card>
        ))}
      </div>

      <section className="space-y-3">
        <div className="flex flex-wrap items-center gap-1.5 text-sm">
          <span className="mr-1 text-xs text-dim">過濾：</span>
          {FILTERS.map((s) => (
            <Button
              key={s || "all"}
              size="sm"
              variant={statusFilter === s ? "primary" : "secondary"}
              onPress={() => {
                setStatusFilter(s);
                setPage(1);
              }}
            >
              {s ? statusLabel(s) : "全部"}
            </Button>
          ))}
        </div>

        <Card className="border border-line bg-panel">
          <Card.Content className="p-0">
            <Table>
              <Table.ScrollContainer className="overflow-x-auto">
                <Table.Content aria-label="任務列表" className="min-w-[920px] table-fixed">
                  <Table.Header>
                    <Table.Column isRowHeader className="w-16">
                      ID
                    </Table.Column>
                    <Table.Column>標題</Table.Column>
                    <Table.Column className="w-36">狀態</Table.Column>
                    <Table.Column className="w-32">類型</Table.Column>
                    <Table.Column className="w-44">進度</Table.Column>
                    <Table.Column className="w-24">總量</Table.Column>
                    <Table.Column className="w-40">建立時間</Table.Column>
                    <Table.Column className="w-20">操作</Table.Column>
                  </Table.Header>
                  <Table.Body>
                    {tasks.map((t) => {
                      const uploading =
                        (t.upload_total_items ?? 0) > 0 &&
                        t.status !== "completed";
                      const cur = uploading ? t.uploaded_items : t.done_items;
                      const tot = uploading
                        ? t.upload_total_items
                        : t.total_items;
                      const pct = tot
                        ? Math.min(100, Math.round((cur / tot) * 100))
                        : 0;
                      return (
                        <Table.Row
                          key={t.id}
                          onAction={() => setDetailId(t.id)}
                          className="cursor-pointer"
                        >
                          <Table.Cell className="font-mono text-soft">
                            #{t.id}
                          </Table.Cell>
                          <Table.Cell className="truncate text-main">
                            <span title={t.title}>{t.title || "-"}</span>
                          </Table.Cell>
                          <Table.Cell>
                            <div className="flex items-center gap-1.5">
                              <StatusChip status={t.status} />
                              {t.phase && (
                                <span className="text-xs text-dim">
                                  ({phaseLabel(t.phase)})
                                </span>
                              )}
                            </div>
                          </Table.Cell>
                          <Table.Cell className="text-soft">
                            {taskTypeLabel(t.type)}
                          </Table.Cell>
                          <Table.Cell>
                            <div className="flex items-center gap-2">
                              <div className="h-1.5 w-20 overflow-hidden rounded-full bg-panel2">
                                <div
                                  className="h-full rounded-full bg-btn"
                                  style={{ width: `${pct}%` }}
                                />
                              </div>
                              <span className="text-xs text-soft">
                                {uploading ? "上傳 " : ""}
                                {cur}/{tot}
                              </span>
                            </div>
                            {t.failed_items > 0 && (
                              <span className="mt-0.5 block text-xs text-red-500">
                                失敗 {t.failed_items}
                              </span>
                            )}
                          </Table.Cell>
                          <Table.Cell className="text-soft">
                            {humanBytes(t.done_bytes)}
                          </Table.Cell>
                          <Table.Cell className="text-xs text-dim">
                            {fmtTime(t.created_at)}
                          </Table.Cell>
                          <Table.Cell>
                            <Button
                              size="sm"
                              variant="ghost"
                              onPress={() => setDetailId(t.id)}
                            >
                              查看
                            </Button>
                          </Table.Cell>
                        </Table.Row>
                      );
                    })}
                  </Table.Body>
                </Table.Content>
              </Table.ScrollContainer>
            </Table>
            {tasks.length === 0 && (
              <p className="py-10 text-center text-sm text-dim">
                尚無任務。點右上角「新增任務」開始。
              </p>
            )}
          </Card.Content>
        </Card>

        {pages > 1 && (
          <div className="flex items-center justify-between text-xs text-dim">
            <span>
              共 {total} 個任務 · 第 {page}/{pages} 頁
            </span>
            <div className="flex gap-2">
              <Button
                size="sm"
                variant="secondary"
                isDisabled={page <= 1}
                onPress={() => setPage((p) => Math.max(1, p - 1))}
              >
                上一頁
              </Button>
              <Button
                size="sm"
                variant="secondary"
                isDisabled={page >= pages}
                onPress={() => setPage((p) => Math.min(pages, p + 1))}
              >
                下一頁
              </Button>
            </div>
          </div>
        )}
        <p className="text-xs text-dim2">
          重試僅重跑失敗階段——已下載 / 已解壓項目一律保留，上傳失敗絕不重新下載。
        </p>
      </section>

      <TaskCreateModal
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        onCreated={(m) => {
          if (m) notify.success(m);
          loadTasks();
        }}
      />
      <TaskDetailModal
        taskId={detailId}
        onClose={() => setDetailId(null)}
        onAction={act}
        onUpload={uploadArtifacts}
        onChanged={loadTasks}
      />
    </div>
  );
}
