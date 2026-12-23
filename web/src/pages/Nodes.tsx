import { useCallback, useEffect, useState } from "react";
import {
  Check,
  Copy,
  Edit3,
  Globe,
  PauseCircle,
  PlayCircle,
  Plus,
  RefreshCw,
  Server,
  Trash2,
  UploadCloud,
} from "lucide-react";
import {
  EnrollTokenResponse,
  NodesListResponse,
  WorkerNode,
  api,
} from "../api";
import Modal from "../components/Modal";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Switch } from "../components/ui/switch";
import { NODE_CAPABILITY_LABELS, statusLabel } from "../lib/labels";
import { navigatePath } from "../lib/router";

function fmtBytes(n: number): string {
  if (!n || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v >= 100 ? v.toFixed(0) : v.toFixed(1)} ${units[i]}`;
}

function fmtRelative(ms: number): string {
  if (!ms) return "尚未上報";
  const diffSec = Math.max(0, Math.floor((Date.now() - ms) / 1000));
  if (diffSec < 10) return "剛剛";
  if (diffSec < 60) return `${diffSec} 秒前`;
  const min = Math.floor(diffSec / 60);
  if (min < 60) return `${min} 分鐘前`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr} 小時前`;
  return `${Math.floor(hr / 24)} 天前`;
}

function statusBadgeClass(st: string): string {
  switch (st) {
    case "online":
      return "border-emerald-200 bg-emerald-50 text-emerald-700 dark:border-emerald-900/60 dark:bg-emerald-950/50 dark:text-emerald-300";
    case "draining":
      return "border-amber-200 bg-amber-50 text-amber-700 dark:border-amber-900/60 dark:bg-amber-950/50 dark:text-amber-300";
    case "disabled":
      return "border-slate-300 bg-slate-100 text-slate-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-300";
    default:
      return "border-red-200 bg-red-50 text-red-700 dark:border-red-900/60 dark:bg-red-950/50 dark:text-red-300";
  }
}

export default function NodesPage() {
  const [data, setData] = useState<NodesListResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [togglingLocal, setTogglingLocal] = useState(false);

  // 新增子節點彈窗
  const [addOpen, setAddOpen] = useState(false);
  const [newName, setNewName] = useState("");
  const [newTags, setNewTags] = useState("");
  const [newMaxConc, setNewMaxConc] = useState("2");
  const [newMasterURL, setNewMasterURL] = useState(() => window.location.origin);
  const [creating, setCreating] = useState(false);
  const [enrollResult, setEnrollResult] = useState<EnrollTokenResponse | null>(null);
  const [copied, setCopied] = useState(false);

  // 編輯節點彈窗
  const [editing, setEditing] = useState<WorkerNode | null>(null);
  const [editName, setEditName] = useState("");
  const [editTags, setEditTags] = useState("");
  const [editMaxConc, setEditMaxConc] = useState("2");
  const [savingEdit, setSavingEdit] = useState(false);

  // 刪除確認彈窗
  const [deleting, setDeleting] = useState<WorkerNode | null>(null);
  const [busyId, setBusyId] = useState("");

  const load = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const res = await api.get<NodesListResponse>("/api/nodes");
      setData(res);
      setError("");
    } catch (e: any) {
      setError(e.message || "載入子節點清單失敗");
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
    const timer = window.setInterval(() => load(true), 8000);
    return () => window.clearInterval(timer);
  }, [load]);

  const toggleLocalWorker = async (enabled: boolean) => {
    setTogglingLocal(true);
    try {
      await api.put("/api/nodes/local-worker", { enabled });
      notify.success(
        enabled
          ? "已啟用中控本機執行（中控與子節點共同處理任務）"
          : "已切換為純中控模式（中控本機僅負責管理與派單，不執行下載）"
      );
      await load(true);
    } catch (e: any) {
      notify.error(e.message || "切換失敗");
    } finally {
      setTogglingLocal(false);
    }
  };

  const handleCreateEnroll = async () => {
    const name = newName.trim();
    if (!name) {
      notify.error("請輸入子節點名稱");
      return;
    }
    setCreating(true);
    try {
      const tags = newTags
        .split(/[,，\s]+/)
        .map((s) => s.trim())
        .filter(Boolean);
      const res = await api.post<EnrollTokenResponse>("/api/nodes/enroll-token", {
        name,
        tags,
        max_concurrent: Math.max(1, Math.min(32, parseInt(newMaxConc, 10) || 2)),
        master_url: newMasterURL.trim() || window.location.origin,
      });
      setEnrollResult(res);
      setCopied(false);
      notify.success("已產生一次性安裝指令（10 分鐘內有效）");
    } catch (e: any) {
      notify.error(e.message || "產生註冊指令失敗");
    } finally {
      setCreating(false);
    }
  };

  const copyCommand = async () => {
    if (!enrollResult) return;
    try {
      await navigator.clipboard.writeText(enrollResult.install_command);
      setCopied(true);
      notify.success("已複製一鍵安裝指令");
      window.setTimeout(() => setCopied(false), 2500);
    } catch {
      notify.error("無法存取剪貼簿，請手動選取複製");
    }
  };

  const openEdit = (n: WorkerNode) => {
    setEditing(n);
    setEditName(n.name);
    setEditTags((n.tags || []).join(", "));
    setEditMaxConc(String(n.max_concurrent || 2));
  };

  const handleSaveEdit = async () => {
    if (!editing) return;
    setSavingEdit(true);
    try {
      const tags = editTags
        .split(/[,，\s]+/)
        .map((s) => s.trim())
        .filter(Boolean);
      await api.put(`/api/nodes/${encodeURIComponent(editing.id)}`, {
        name: editName.trim(),
        tags,
        max_concurrent: Math.max(1, Math.min(32, parseInt(editMaxConc, 10) || 2)),
      });
      notify.success("已更新子節點設定");
      setEditing(null);
      await load(true);
    } catch (e: any) {
      notify.error(e.message || "更新失敗");
    } finally {
      setSavingEdit(false);
    }
  };

  const runNodeAction = async (
    node: WorkerNode,
    action: "drain" | "resume" | "upgrade" | "install-chrome",
    successMsg: string
  ) => {
    setBusyId(node.id);
    try {
      await api.post(`/api/nodes/${encodeURIComponent(node.id)}/${action}`, {});
      notify.success(successMsg);
      await load(true);
    } catch (e: any) {
      notify.error(e.message || "操作失敗");
    } finally {
      setBusyId("");
    }
  };

  const confirmDelete = async () => {
    if (!deleting) return;
    setBusyId(deleting.id);
    try {
      const res = await api.del<{
        shutdown_requested?: boolean;
        interrupted_tasks?: number;
        local_cleanup_hint?: string;
      }>(`/api/nodes/${encodeURIComponent(deleting.id)}`);
      const interrupted = res?.interrupted_tasks ?? 0;
      notify.info(
        interrupted > 0
          ? `已移除「${deleting.name}」：已下發停止指令並中止 ${interrupted} 個在途任務`
          : `已移除「${deleting.name}」並下發停止指令`,
      );
      if (res?.local_cleanup_hint) notify.info(res.local_cleanup_hint);
      setDeleting(null);
      await load(true);
    } catch (e: any) {
      notify.error(e.message || "刪除失敗");
    } finally {
      setBusyId("");
    }
  };

  const nodes = data?.nodes ?? [];
  const summary = data?.summary;
  const serverVersion = data?.server_version ?? "";
  const localEnabled = data?.local_worker_enabled ?? true;

  return (
    <div className="space-y-6">
      {/* 頂部標題與按鈕列 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="flex items-center gap-2 text-lg font-semibold text-main">
            子節點集群
            <span className="rounded border border-amber-500/25 bg-amber-500/12 px-1.5 py-0.5 text-[10px] font-normal text-amber-700 dark:text-amber-400">
              實驗性
            </span>
          </h1>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="secondary" size="sm" onPress={() => load()}>
            <RefreshCw className="mr-1.5 h-3.5 w-3.5" />
            重新整理
          </Button>
          <Button
            variant="primary"
            size="sm"
            onPress={() => {
              setEnrollResult(null);
              setNewName("");
              setNewTags("");
              setNewMaxConc("2");
              setNewMasterURL(window.location.origin);
              setAddOpen(true);
            }}
          >
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            新增子節點
          </Button>
        </div>
      </div>

      {/* 集群摘要統計 */}
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <div className="rounded-xl border border-line bg-panel p-4">
          <div className="text-xs text-dim">在線子節點</div>
          <div className="mt-1 text-2xl font-semibold text-main">
            {summary?.online_nodes ?? 0}
            <span className="ml-1 text-sm font-normal text-dim">
              / {summary?.total_nodes ?? 0}
            </span>
          </div>
        </div>
        <div className="rounded-xl border border-line bg-panel p-4">
          <div className="text-xs text-dim">集群併發槽位</div>
          <div className="mt-1 text-2xl font-semibold text-main">
            {summary?.running_count ?? 0}
            <span className="ml-1 text-sm font-normal text-dim">
              / {summary?.total_slots ?? 0}
            </span>
          </div>
        </div>
        <div className="rounded-xl border border-line bg-panel p-4">
          <div className="text-xs text-dim">在線節點可用磁碟</div>
          <div className="mt-1 text-2xl font-semibold text-main">
            {fmtBytes(summary?.free_bytes ?? 0)}
          </div>
        </div>
        <div className="flex items-center justify-between rounded-xl border border-line bg-panel p-4">
          <div className="pr-3">
            <div className="text-xs font-medium text-main">純中控模式</div>
            <div className="mt-0.5 text-[11px] text-dim">
              {localEnabled
                ? "中控本機目前也會參與下載"
                : "已停用本機下載，全由子節點接單"}
            </div>
          </div>
          <Switch
            checked={!localEnabled}
            disabled={togglingLocal}
            onCheckedChange={(checked) => toggleLocalWorker(!checked)}
            aria-label="切換純中控模式"
          />
        </div>
      </div>

      {error && (
        <div className="rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700 dark:border-red-900/50 dark:bg-red-950/40 dark:text-red-300">
          {error}
        </div>
      )}

      {/* 子節點清單 */}
      {loading && !data ? (
        <p className="text-sm text-dim">載入子節點中…</p>
      ) : nodes.length === 0 ? (
        <div className="rounded-xl border border-dashed border-line bg-panel p-8 text-center">
          <Server className="mx-auto h-8 w-8 text-dim" />
          <h2 className="mt-3 text-sm font-medium text-main">尚未掛載任何子節點</h2>
          <p className="mx-auto mt-1 max-w-md text-xs text-dim">
            點擊右上角「新增子節點」產生一鍵安裝指令，貼到另一台 Linux VPS（amd64／arm64）執行即可自動完成安裝、校驗與註冊上線。
          </p>
        </div>
      ) : (
        <div className="grid gap-4 lg:grid-cols-2">
          {nodes.map((node) => {
            const outdated =
              Boolean(serverVersion) &&
              serverVersion !== "dev" &&
              Boolean(node.version) &&
              node.version !== serverVersion;
            const isBusy = busyId === node.id;

            return (
              <div
                key={node.id}
                className="flex flex-col justify-between gap-4 rounded-xl border border-line bg-panel p-4"
              >
                <div className="space-y-3">
                  {/* 標題與狀態 */}
                  <div className="flex flex-wrap items-start justify-between gap-2">
                    <div>
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-sm font-semibold text-main">
                          {node.name}
                        </span>
                        <span
                          className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusBadgeClass(node.status)}`}
                        >
                          {statusLabel(node.status)}
                        </span>
                        {outdated && (
                          <span className="inline-flex items-center rounded-full border border-sky-200 bg-sky-50 px-2 py-0.5 text-[11px] text-sky-700 dark:border-sky-900/60 dark:bg-sky-950/40 dark:text-sky-300">
                            可升級至 {serverVersion}
                          </span>
                        )}
                      </div>
                      <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-dim">
                        <span className="font-mono">{node.id}</span>
                        <span>{node.ip_addr || "未知 IP"}</span>
                        <span>{node.os_arch || "-"}</span>
                        <span>{node.version || "未知版本"}</span>
                      </div>
                    </div>
                    <div className="text-right text-xs text-dim">
                      <div>最近心跳：{fmtRelative(node.last_heartbeat_at)}</div>
                      <div className="mt-0.5">
                        剩餘空間：{fmtBytes(node.free_bytes)}
                      </div>
                    </div>
                  </div>

                  {/* 槽位與標籤 */}
                  <div className="flex flex-wrap items-center gap-2 text-xs">
                    <span className="rounded-md bg-panel2 px-2 py-0.5 text-soft">
                      併發：{node.running_count} / {node.max_concurrent}
                    </span>
                    {(node.tags || []).map((t) => (
                      <span
                        key={t}
                        className="rounded-md border border-line bg-panel2 px-2 py-0.5 text-soft"
                      >
                        #{t}
                      </span>
                    ))}
                    {(node.capabilities || []).map((c) => (
                      <span
                        key={c}
                        className="rounded-md bg-panel2 px-2 py-0.5 text-[11px] text-dim"
                      >
                        {NODE_CAPABILITY_LABELS[c] ?? c}
                      </span>
                    ))}
                  </div>

                  {/* 已綁定的 Telegram 帳號 */}
                  <div className="rounded-lg border border-line bg-panel2/60 p-2.5 text-xs">
                    <div className="flex items-center justify-between gap-2">
                      <span className="font-medium text-soft">
                        已分配的 Telegram 帳號（{node.bound_accounts?.length ?? 0}）
                      </span>
                      <button
                        type="button"
                        onClick={() => navigatePath("/telegram")}
                        className="text-[11px] text-main underline underline-offset-2 hover:opacity-80"
                      >
                        前往分配帳號
                      </button>
                    </div>
                    {node.bound_accounts && node.bound_accounts.length > 0 ? (
                      <div className="mt-1.5 flex flex-wrap gap-1.5">
                        {node.bound_accounts.map((acc) => (
                          <span
                            key={acc.id}
                            className="inline-flex items-center gap-1 rounded-md border border-line bg-panel px-2 py-0.5 text-[11px] text-main"
                          >
                            #{acc.id} {acc.label}
                            {!acc.enabled && (
                              <span className="text-dim">（已停用）</span>
                            )}
                          </span>
                        ))}
                      </div>
                    ) : (
                      <p className="mt-1 text-[11px] text-dim">未綁定</p>
                    )}
                  </div>

                  {/* 維運指令或訊息 */}
                  {(node.pending_command || node.last_error) && (
                    <div className="rounded-lg border border-line bg-panel2 px-2.5 py-1.5 text-xs text-soft">
                      {node.pending_command && (
                        <div>
                          待執行指令：
                          <span className="font-medium text-main">
                            {node.pending_command === "upgrade"
                              ? "遠端升級二進位"
                              : node.pending_command === "install_chrome"
                                ? "遠端安裝 Chrome"
                                : node.pending_command}
                          </span>
                        </div>
                      )}
                      {node.last_error && (
                        <div className="mt-0.5 text-dim">
                          最新回報：{node.last_error}
                        </div>
                      )}
                    </div>
                  )}
                </div>

                {/* 操作按鈕 */}
                <div className="flex flex-wrap items-center gap-2 border-t border-line pt-3">
                  <Button
                    variant="secondary"
                    size="sm"
                    isDisabled={isBusy}
                    onPress={() => openEdit(node)}
                  >
                    <Edit3 className="mr-1 h-3.5 w-3.5" />
                    編輯
                  </Button>
                  {node.status === "draining" ? (
                    <Button
                      variant="secondary"
                      size="sm"
                      isDisabled={isBusy}
                      onPress={() =>
                        runNodeAction(node, "resume", `已恢復「${node.name}」接單`)
                      }
                    >
                      <PlayCircle className="mr-1 h-3.5 w-3.5" />
                      恢復接單
                    </Button>
                  ) : (
                    <Button
                      variant="secondary"
                      size="sm"
                      isDisabled={isBusy}
                      onPress={() =>
                        runNodeAction(
                          node,
                          "drain",
                          `已將「${node.name}」設為排空維護（不再領新單）`
                        )
                      }
                    >
                      <PauseCircle className="mr-1 h-3.5 w-3.5" />
                      排空維護
                    </Button>
                  )}
                  <Button
                    variant="secondary"
                    size="sm"
                    isDisabled={isBusy}
                    onPress={() =>
                      runNodeAction(
                        node,
                        "upgrade",
                        `已向「${node.name}」下發遠端自我升級指令`
                      )
                    }
                  >
                    <UploadCloud className="mr-1 h-3.5 w-3.5" />
                    遠端升級
                  </Button>
                  {!(node.capabilities || []).includes("chrome") && (
                    <Button
                      variant="secondary"
                      size="sm"
                      isDisabled={isBusy}
                      onPress={() =>
                        runNodeAction(
                          node,
                          "install-chrome",
                          `已向「${node.name}」下發 Chrome for Testing 安裝指令`
                        )
                      }
                    >
                      <Globe className="mr-1 h-3.5 w-3.5" />
                      安裝 Chrome
                    </Button>
                  )}
                  <Button
                    variant="danger"
                    size="sm"
                    isDisabled={isBusy}
                    onPress={() => setDeleting(node)}
                    className="ml-auto"
                  >
                    <Trash2 className="mr-1 h-3.5 w-3.5" />
                    吊銷
                  </Button>
                </div>
              </div>
            );
          })}
        </div>
      )}

      {/* 新增子節點彈窗 */}
      <Modal
        open={addOpen}
        onClose={() => setAddOpen(false)}
        title="新增子節點（一鍵安裝）"
        size="lg"
      >
        <div className="space-y-4">
          {!enrollResult ? (
            <>
              <div className="grid gap-3 sm:grid-cols-2">
                <div className="space-y-1">
                  <label className="text-xs font-medium text-soft">
                    節點名稱 *
                  </label>
                  <Input
                    value={newName}
                    onChange={(e) => setNewName(e.target.value)}
                    placeholder="例如：日本下載機-01"
                  />
                </div>
                <div className="space-y-1">
                  <label className="text-xs font-medium text-soft">
                    最大併發任務數
                  </label>
                  <Input
                    type="number"
                    min={1}
                    max={32}
                    value={newMaxConc}
                    onChange={(e) => setNewMaxConc(e.target.value)}
                  />
                </div>
              </div>
              <div className="space-y-1">
                <label className="text-xs font-medium text-soft">
                  路由標籤（選填，逗號分隔）
                </label>
                <Input
                  value={newTags}
                  onChange={(e) => setNewTags(e.target.value)}
                  placeholder="例如：jp, big-disk, mediafire"
                />
              </div>
              <div className="space-y-1">
                <label className="text-xs font-medium text-soft">
                  中控對外網址（子節點連線此網址回報進度）
                </label>
                <Input
                  value={newMasterURL}
                  onChange={(e) => setNewMasterURL(e.target.value)}
                  placeholder="https://omniarchive.example.com"
                />
              </div>
              <div className="flex justify-end gap-2 pt-2">
                <Button variant="secondary" size="sm" onPress={() => setAddOpen(false)}>
                  取消
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  isDisabled={creating}
                  onPress={handleCreateEnroll}
                >
                  {creating ? "產生中…" : "產生一鍵安裝指令"}
                </Button>
              </div>
            </>
          ) : (
            <div className="space-y-3">
              <div className="rounded-lg border border-emerald-200 bg-emerald-50 p-3 text-xs text-emerald-800 dark:border-emerald-900/60 dark:bg-emerald-950/40 dark:text-emerald-200">
                已為「<strong>{enrollResult.node_name}</strong>」建立一次性安裝權杖（10 分鐘內有效，使用一次後自動失效）。請在目標 Linux VPS 執行以下指令：
              </div>
              <pre className="overflow-x-auto rounded-lg border border-line bg-panel2 p-3 font-mono text-xs text-main select-all">
                {enrollResult.install_command}
              </pre>
              <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
                <span className="text-[11px] text-dim">
                  安裝完成後約 5 秒內會自動出現在節點清單。
                </span>
                <div className="flex gap-2">
                  <Button variant="secondary" size="sm" onPress={copyCommand}>
                    {copied ? (
                      <>
                        <Check className="mr-1 h-3.5 w-3.5" />
                        已複製
                      </>
                    ) : (
                      <>
                        <Copy className="mr-1 h-3.5 w-3.5" />
                        複製指令
                      </>
                    )}
                  </Button>
                  <Button
                    variant="primary"
                    size="sm"
                    onPress={() => {
                      setAddOpen(false);
                      load(true);
                    }}
                  >
                    完成
                  </Button>
                </div>
              </div>
            </div>
          )}
        </div>
      </Modal>

      {/* 編輯子節點彈窗 */}
      <Modal
        open={Boolean(editing)}
        onClose={() => setEditing(null)}
        title={`編輯子節點：${editing?.name ?? ""}`}
        size="sm"
      >
        <div className="space-y-3">
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">節點名稱</label>
            <Input
              value={editName}
              onChange={(e) => setEditName(e.target.value)}
            />
          </div>
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">
              路由標籤（逗號分隔）
            </label>
            <Input
              value={editTags}
              onChange={(e) => setEditTags(e.target.value)}
              placeholder="jp, big-disk"
            />
          </div>
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">最大併發任務數</label>
            <Input
              type="number"
              min={1}
              max={32}
              value={editMaxConc}
              onChange={(e) => setEditMaxConc(e.target.value)}
            />
          </div>
          <div className="flex justify-end gap-2 pt-2">
            <Button variant="secondary" size="sm" onPress={() => setEditing(null)}>
              取消
            </Button>
            <Button
              variant="primary"
              size="sm"
              isDisabled={savingEdit}
              onPress={handleSaveEdit}
            >
              {savingEdit ? "儲存中…" : "儲存"}
            </Button>
          </div>
        </div>
      </Modal>

      {/* 移除子節點確認彈窗 */}
      <Modal
        open={Boolean(deleting)}
        onClose={() => setDeleting(null)}
        title="確認移除子節點"
        size="sm"
      >
        <div className="space-y-4">
          <p className="text-sm text-soft">
            確定要移除子節點「<strong>{deleting?.name}</strong>」（
            <span className="font-mono text-xs">{deleting?.id}</span>）嗎？
          </p>
          {(deleting?.running_count ?? 0) > 0 && (
            <p className="rounded-lg bg-red-500/10 px-3 py-2 text-xs text-red-500">
              該節點目前有 <strong>{deleting?.running_count}</strong> 個任務正在執行，
              移除時會立即取消並中止它們（任務轉為已暫停，可重新派發）。
            </p>
          )}
          <ul className="list-disc space-y-1 pl-5 text-xs text-dim">
            <li>中控會向該節點下發 <span className="font-mono">shutdown</span> 指令：取消在途任務並停止 Agent。</li>
            <li>該節點會被標記為「已停用」，無法再領取任務；記錄保留以便下發指令與稽核。</li>
            <li>分配給此節點的所有 Telegram 帳號會自動解除綁定並歸還中控本機。</li>
            <li>該節點上仍在執行的任務會轉為已暫停，可於任務頁重新派發。</li>
            <li className="text-amber-500">
              中控不會代為卸載：請在子節點機器上手動執行
              <span className="mx-1 font-mono">systemctl disable --now omniarchive-agent</span>
              並自行刪除 <span className="font-mono">/opt/tg-agent</span>。
            </li>
          </ul>
          <div className="flex justify-end gap-2">
            <Button variant="secondary" size="sm" onPress={() => setDeleting(null)}>
              取消
            </Button>
            <Button
              variant="danger"
              size="sm"
              isDisabled={Boolean(busyId)}
              onPress={confirmDelete}
            >
              確認移除
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  );
}
