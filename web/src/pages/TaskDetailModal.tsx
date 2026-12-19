import { useCallback, useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import {
  api,
  fmtTime,
  humanBytes,
  NodesListResponse,
  PasswordRow,
  TaskDetail,
  TaskItem,
} from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import {
  buildPasswordPayload,
  EMPTY_PASSWORD_PICKER,
  ExtractPasswordPicker,
  PasswordPickerValue,
} from "../components/ExtractPasswordPicker";
import Modal from "../components/Modal";
import {
  ExternalProxyEntry,
  parseProxiesFromSettings,
} from "../components/ProxyModeField";
import {
  CONFLICT_POLICY_LABELS,
  formatPeerSource,
  MEDIAFIRE_CHROME_MODE_LABELS,
  MEDIAFIRE_ENGINE_LABELS,
  mediaTypeLabel,
  NODE_POLICY_LABELS,
  PASSWORD_MODE_LABELS,
  phaseLabel,
  PROXY_MODE_SHORT_LABELS,
  skipReasonLabel,
  taskConfigLabel,
  taskTypeLabel,
} from "../lib/labels";

// 任務詳情彈窗：點列表任一列開啟，顯示進度 / 設定 / 項目明細 / 操作。
// 開啟期間每 3 秒刷新，與任務頁輪詢節奏一致。

// 狀態機允許暫停任何活動中任務，不限 downloading。
const ACTIVE_STATUSES = ["scanning", "downloading", "extracting", "uploading"];

function fmtConfigValue(
  key: string,
  v: unknown,
  proxyNames: Record<string, string>,
  nodeNames: Record<string, string>,
): string {
  if (v === null || v === undefined || v === "") return "-";
  if (typeof v === "boolean") return v ? "是" : "否";
  if (key === "node_policy" && typeof v === "string") {
    return NODE_POLICY_LABELS[v] ?? v;
  }
  if (key === "target_node_id" && typeof v === "string") {
    return v === "local" ? "中控本機" : (nodeNames[v] ?? v);
  }
  if (key === "target_account_id" && typeof v === "number") {
    return v > 0 ? `#${v}` : "自動";
  }
  if (key === "proxy_mode" && typeof v === "string") {
    return PROXY_MODE_SHORT_LABELS[v] ?? v;
  }
  if (key === "proxy_id" && typeof v === "string") {
    return proxyNames[v] ?? v;
  }
  if (key === "mediafire_engine" && typeof v === "string") {
    return MEDIAFIRE_ENGINE_LABELS[v] ?? v;
  }
  if (key === "mediafire_chrome_mode" && typeof v === "string") {
    return MEDIAFIRE_CHROME_MODE_LABELS[v] ?? v;
  }
  if (key === "conflict_policy" && typeof v === "string") {
    return CONFLICT_POLICY_LABELS[v] ?? v;
  }
  if (key === "password_mode" && typeof v === "string") {
    return PASSWORD_MODE_LABELS[v] ?? v;
  }
  if (key === "manual_password_count" && typeof v === "number") {
    return `${v} 組`;
  }
  if (key === "max_extract_size" && typeof v === "number") {
    return humanBytes(v);
  }
  if (Array.isArray(v)) {
    return v.length
      ? v
          .map((x) => (typeof x === "object" && x !== null ? JSON.stringify(x) : String(x)))
          .join("、")
      : "-";
  }
  if (typeof v === "object") {
    try {
      return Object.entries(v as Record<string, unknown>)
        .map(([ek, ev]) => `${ek}: ${String(ev)}`)
        .join("；");
    } catch {
      return "（物件）";
    }
  }
  return String(v);
}

function Info({ label, value }: { label: string; value: string }) {
  return (
    <div className="min-w-0">
      <p className="text-[11px] text-dim">{label}</p>
      <p className="mt-0.5 truncate text-sm text-main" title={value}>
        {value}
      </p>
    </div>
  );
}

export default function TaskDetailModal({
  taskId,
  onClose,
  onAction,
  onUpload,
  onChanged,
}: {
  taskId: number | null;
  onClose: () => void;
  onAction: (id: number, action: string) => Promise<void>;
  onUpload: (id: number) => Promise<void>;
  onChanged: () => void;
}) {
  const [detail, setDetail] = useState<TaskDetail | null>(null);
  const [items, setItems] = useState<TaskItem[]>([]);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const [confirmCancelOpen, setConfirmCancelOpen] = useState(false);
  const [metaPreview, setMetaPreview] = useState<{ name: string; raw: string } | null>(null);
  const [proxyNames, setProxyNames] = useState<Record<string, string>>({});
  const [nodeNames, setNodeNames] = useState<Record<string, string>>({});
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [retryPwOpen, setRetryPwOpen] = useState(false);
  const [retryPwValue, setRetryPwValue] = useState<PasswordPickerValue>(EMPTY_PASSWORD_PICKER);

  useEffect(() => {
    if (!taskId) return;
    api
      .get<{
        external?: {
          proxies?: ExternalProxyEntry[];
          proxy?: string;
          mediafire_proxy?: string;
        };
      }>("/api/settings")
      .then((s) => {
        const map: Record<string, string> = {};
        for (const p of parseProxiesFromSettings(s)) {
          map[p.id] = p.name;
        }
        setProxyNames(map);
      })
      .catch(() => {});
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((res) => setPasswords(res.items ?? []))
      .catch(() => setPasswords([]));
    api
      .get<NodesListResponse>("/api/nodes")
      .then((res) => {
        const m: Record<string, string> = {};
        for (const n of res.nodes ?? []) m[n.id] = n.name;
        setNodeNames(m);
      })
      .catch(() => {});
  }, [taskId]);

  const fetchDetail = useCallback(async (id: number) => {
    const [d, i] = await Promise.all([
      api.get<TaskDetail>(`/api/tasks/${id}`),
      api.get<{ items: TaskItem[] }>(`/api/tasks/${id}/items`),
    ]);
    return { d, items: i.items ?? [] };
  }, []);

  useEffect(() => {
    if (!taskId) {
      setDetail(null);
      setItems([]);
      setMetaPreview(null);
      setConfirmCancelOpen(false);
      setRetryPwOpen(false);
      return;
    }
    let alive = true;
    setError("");
    setNotice("");
    const load = async () => {
      try {
        const res = await fetchDetail(taskId);
        if (alive) {
          setDetail(res.d);
          setItems(res.items);
        }
      } catch (e: any) {
        if (alive) setError(e.message);
      }
    };
    load();
    const timer = setInterval(load, 3000);
    return () => {
      alive = false;
      clearInterval(timer);
    };
  }, [taskId, fetchDetail]);

  const run = async (fn: () => Promise<void>, ok: string) => {
    if (!taskId) return;
    setBusy(true);
    setError("");
    setNotice("");
    try {
      await fn();
      setNotice(ok);
      onChanged();
      // 操作後立即重拉詳情與項目，無需等待 3 秒輪詢
      try {
        const res = await fetchDetail(taskId);
        setDetail(res.d);
        setItems(res.items);
      } catch {
        // 下一次輪詢會再補齊
      }
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const d = detail;
  // 已進入上傳階段（uploading 或在已有上傳記錄時暫停/失敗/取消）改用 uploads 真實進度。
  const uploading =
    (d?.upload_total_items ?? 0) > 0 && d?.status !== "completed";
  const progressDone = uploading ? (d?.uploaded_items ?? 0) : (d?.done_items ?? 0);
  const progressTotal = uploading ? (d?.upload_total_items ?? 0) : (d?.total_items ?? 0);
  const pct = progressTotal
    ? Math.min(100, Math.round((progressDone / progressTotal) * 100))
    : 0;
  const configEntries = Object.entries(d?.config ?? {}).filter(
    ([k, v]) =>
      k !== "manual_passwords_enc" &&
      v !== null &&
      v !== "" &&
      v !== undefined &&
      v !== false,
  );
  const hasExtractFailure = items.some(
    (it) =>
      it.status === "failed_ex" ||
      (it.status === "skipped" && it.skip_reason === "password_candidates_exhausted"),
  );
  const canRetry =
    d !== null &&
    (d.status === "failed" ||
      d.status === "cancelled" ||
      (d.status === "completed" && hasExtractFailure));
  const supportsExtractRetry =
    d !== null &&
    (hasExtractFailure || d.type === "archive" || Boolean(d.config?.extract));

  const openRetryPasswordModal = () => {
    const prevIDs = Array.isArray(d?.config?.password_ids)
      ? (d?.config?.password_ids as unknown[])
          .map((x) => Number(x))
          .filter((x) => Number.isFinite(x) && x > 0)
      : [];
    setRetryPwValue({
      ...EMPTY_PASSWORD_PICKER,
      vaultIDs: prevIDs,
    });
    setRetryPwOpen(true);
  };

  const submitRetryWithPasswords = async () => {
    if (!d) return;
    const pwPayload = buildPasswordPayload(retryPwValue);
    await run(async () => {
      await api.post(`/api/tasks/${d.id}/retry`, {
        update_passwords: true,
        ...pwPayload,
      });
      setRetryPwOpen(false);
      if (pwPayload.save_to_vault) {
        api
          .get<{ items: PasswordRow[] }>("/api/passwords")
          .then((res) => setPasswords(res.items ?? []))
          .catch(() => {});
      }
    }, "已套用新解壓密碼並重新排隊（已下載檔案完整保留，絕不重新下載）");
  };

  return (
    <>
    <Modal
      open={taskId !== null}
      onClose={onClose}
      title={taskId ? `任務 #${taskId}` : "任務詳情"}
      subtitle={d?.title || "讀取任務資料中…"}
      size="xl"
      footer={
        <>
          <Button variant="secondary" onPress={onClose}>
            關閉
          </Button>
          {d && (d.status === "completed" || d.status === "failed" || d.status === "cancelled") &&
            d.type !== "upload" && d.done_items > 0 && (
              <Button
                variant="primary"
                isDisabled={busy}
                onPress={() =>
                  run(() => onUpload(d.id), "補上傳任務已建立（僅上傳，絕不重新下載）")
                }
              >
                上傳產物
              </Button>
            )}
          {d && ACTIVE_STATUSES.includes(d.status) && (
            <Button
              variant="primary"
              isDisabled={busy}
              onPress={() => run(() => onAction(d.id, "pause"), "任務已暫停")}
            >
              暫停
            </Button>
          )}
          {d?.status === "paused" && (
            <Button
              variant="primary"
              isDisabled={busy}
              onPress={() => run(() => onAction(d.id, "resume"), "任務已恢復")}
            >
              恢復
            </Button>
          )}
          {canRetry && supportsExtractRetry && (
            <Button
              variant={hasExtractFailure ? "primary" : "secondary"}
              isDisabled={busy}
              onPress={openRetryPasswordModal}
            >
              換密碼重試解壓
            </Button>
          )}
          {canRetry && (
            <Button
              variant={hasExtractFailure ? "secondary" : "primary"}
              isDisabled={busy}
              onPress={() =>
                run(() => onAction(d.id, "retry"), "任務已重試（已下載項目不會重新下載）")
              }
            >
              直接重試
            </Button>
          )}
          {d &&
            ["pending", "scanning", "downloading", "extracting", "uploading", "paused"].includes(
              d.status,
            ) && (
              <Button
                variant="danger"
                isDisabled={busy}
                onPress={() => setConfirmCancelOpen(true)}
              >
                取消任務
              </Button>
            )}
        </>
      }
    >
      {error && <p className="mb-4 text-sm text-red-400">{error}</p>}
      {notice && <p className="mb-4 text-sm text-emerald-400">{notice}</p>}
      {!d && !error && <p className="text-sm text-dim">載入中…</p>}

      {d && (
        <div className="space-y-6">
          <div className="flex items-center justify-between gap-4 rounded-xl border border-line bg-panel2/60 px-4 py-3">
            <div className="flex items-center gap-3">
              <StatusChip status={d.status} />
              {d.phase && (
                <span className="text-xs text-dim">階段：{phaseLabel(d.phase)}</span>
              )}
            </div>
            <span className="text-sm text-soft">
              {uploading
                ? `上傳 ${progressDone}/${progressTotal} · ${pct}%`
                : `${progressDone}/${progressTotal} 項目 · ${pct}%`}
            </span>
          </div>
          <div className="h-1.5 overflow-hidden rounded-full bg-panel2">
            <div
              className={`h-full rounded-full transition-all duration-500 ${
                uploading ? "bg-amber-500" : "bg-sky-500"
              }`}
              style={{ width: `${pct}%` }}
            />
          </div>

          <div className="grid grid-cols-2 gap-4 sm:grid-cols-3">
            <Info label="類型" value={taskTypeLabel(d.type)} />
            <Info
              label="來源"
              value={formatPeerSource(d.peer_type, d.peer_id)}
            />
            <Info label="已完成位元組" value={humanBytes(d.done_bytes)} />
            <Info label="失敗項目" value={String(d.failed_items)} />
            <Info
              label="上傳進度"
              value={
                (d.upload_total_items ?? 0) > 0
                  ? `${d.uploaded_items}/${d.upload_total_items}`
                  : "-"
              }
            />
            <Info
              label="下載帳號"
              value={d.account_id ? `#${d.account_id}` : "預設"}
            />
            <Info
              label="執行節點"
              value={
                d.assigned_node_id
                  ? nodeNames[d.assigned_node_id] ?? d.assigned_node_id
                  : "中控本機"
              }
            />
            <Info label="重試次數" value={String(d.attempts)} />
            <Info label="建立時間" value={fmtTime(d.created_at)} />
            <Info label="開始時間" value={fmtTime(d.started_at ?? 0)} />
            <Info label="完成時間" value={fmtTime(d.completed_at ?? 0)} />
            <Info label="指紋" value={d.fingerprint ? d.fingerprint.slice(0, 16) + "…" : "-"} />
          </div>

          {d.error && (
            <div className="rounded-xl border border-red-400/40 bg-red-500/5 px-4 py-3">
              <div className="flex flex-wrap items-center gap-2">
                <p className="text-xs text-red-400">錯誤訊息</p>
                {d.error_code && (
                  <ErrorCodeBadge code={d.error_code} showAction />
                )}
              </div>
              <p className="mt-1.5 break-words text-sm text-main">{d.error}</p>
            </div>
          )}

          {configEntries.length > 0 && (
            <section className="space-y-2">
              <h3 className="text-sm font-medium text-main">任務設定</h3>
              <div className="grid grid-cols-2 gap-3 rounded-xl border border-line bg-panel2/40 p-4 sm:grid-cols-3">
                {configEntries.map(([k, v]) => (
                  <Info
                    key={k}
                    label={taskConfigLabel(k)}
                    value={fmtConfigValue(k, v, proxyNames, nodeNames)}
                  />
                ))}
              </div>
            </section>
          )}

          <section className="space-y-2">
            {(() => {
              const extractedChildren = items.filter((x) => x.peer_type === "extracted");
              const childCountByParent = new Map<number, number>();
              for (const ch of extractedChildren) {
                if (ch.peer_id) {
                  childCountByParent.set(ch.peer_id, (childCountByParent.get(ch.peer_id) ?? 0) + 1);
                }
              }
              const extractedDone = extractedChildren.filter((x) => x.status === "done").length;
              const extractedUploading = extractedChildren.filter((x) => x.status === "uploading").length;
              const extractedFailed = extractedChildren.filter((x) => x.status.startsWith("failed_")).length;
              return (
                <>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <h3 className="text-sm font-medium text-main">項目明細</h3>
                    <div className="flex flex-wrap items-center gap-2 text-xs text-dim">
                      {extractedChildren.length > 0 && (
                        <span>
                          解壓上傳檔 {extractedDone}/{extractedChildren.length}
                          {extractedUploading > 0 ? ` · 上傳中 ${extractedUploading}` : ""}
                          {extractedFailed > 0 ? ` · 失敗 ${extractedFailed}` : ""}
                        </span>
                      )}
                      <span>共 {items.length} 項</span>
                    </div>
                  </div>
                  <div className="max-h-96 overflow-auto rounded-xl border border-line">
                    <table className="w-full text-xs">
                      <thead className="sticky top-0 bg-panel2 text-left text-soft">
                        <tr>
                          <th className="px-3 py-2">#</th>
                          <th>序號</th>
                          <th>檔名</th>
                          <th>狀態</th>
                          <th>大小</th>
                          <th>備註</th>
                        </tr>
                      </thead>
                      <tbody>
                        {items.map((it) => {
                          const isExtractedChild = it.peer_type === "extracted";
                          const isExpandedParent = it.skip_reason === "extracted_expanded";
                          const expandedCount = childCountByParent.get(it.id) ?? 0;
                          const noteText = isExpandedParent
                            ? expandedCount > 0
                              ? `已解壓並展開 ${expandedCount} 個待上傳檔案`
                              : skipReasonLabel(it.skip_reason)
                            : it.skip_reason
                              ? skipReasonLabel(it.skip_reason)
                              : it.error || "-";
                          return (
                            <tr
                              key={it.id}
                              className={`border-t border-line ${isExtractedChild ? "bg-panel2/25" : ""}`}
                            >
                              <td className="px-3 py-2 font-mono text-dim">{it.id}</td>
                              <td className="font-mono text-dim">{it.message_id || "-"}</td>
                              <td className="max-w-64 truncate" title={it.file_name}>
                                <div className="flex items-center gap-1.5">
                                  {isExtractedChild && (
                                    <span className="shrink-0 rounded border border-line bg-panel2 px-1 py-0 text-[10px] leading-4 text-dim">
                                      ↳ 解壓
                                    </span>
                                  )}
                                  <span className="truncate">
                                    {it.file_name || (it.media_type ? mediaTypeLabel(it.media_type) : "-")}
                                  </span>
                                </div>
                              </td>
                              <td>
                                {isExpandedParent ? (
                                  <StatusChip status="extracted" label="已解壓" />
                                ) : (
                                  <StatusChip status={it.status} />
                                )}
                              </td>
                              <td>{humanBytes(it.file_size)}</td>
                              <td className="max-w-56 text-dim" title={noteText}>
                                <div className="flex min-w-0 items-center gap-1.5 overflow-hidden">
                                  {it.error_code && (
                                    <ErrorCodeBadge code={it.error_code} compact />
                                  )}
                                  <span className="min-w-0 flex-1 truncate">{noteText}</span>
                                  {it.metadata_json && (
                                    <button
                                      type="button"
                                      className="shrink-0 rounded border border-line bg-panel2 px-1.5 py-0.5 text-[11px] text-main hover:bg-panel2h"
                                      onClick={() =>
                                        setMetaPreview({
                                          name: it.file_name || `項目 #${it.id}`,
                                          raw: it.metadata_json ?? "",
                                        })
                                      }
                                    >
                                      元資料
                                    </button>
                                  )}
                                </div>
                              </td>
                            </tr>
                          );
                        })}
                        {items.length === 0 && (
                          <tr>
                            <td colSpan={6} className="px-3 py-4 text-center text-dim">
                              尚無項目
                            </td>
                          </tr>
                        )}
                      </tbody>
                    </table>
                  </div>
                </>
              );
            })()}
          </section>
        </div>
      )}
      <ConfirmDialog
        open={confirmCancelOpen}
        title="取消任務"
        description={`確定要取消任務 #${d?.id ?? ""} 嗎？已下載或解壓的進度仍會保留。`}
        confirmLabel="確認取消"
        busy={busy}
        onConfirm={() => {
          setConfirmCancelOpen(false);
          if (d) run(() => onAction(d.id, "cancel"), "任務已取消");
        }}
        onClose={() => setConfirmCancelOpen(false)}
      />
    </Modal>
    <Modal
      open={retryPwOpen}
      onClose={() => {
        if (!busy) setRetryPwOpen(false);
      }}
      title={`換密碼重試解壓：任務 #${d?.id ?? ""}`}
      subtitle="已下載完成的本機檔案會完整保留，僅重跑解壓失敗的項目並接續上傳，絕不重新下載。"
      size="lg"
      zIndex={70}
      footer={
        <>
          <Button
            variant="secondary"
            isDisabled={busy}
            onPress={() => setRetryPwOpen(false)}
          >
            取消
          </Button>
          <Button
            variant="primary"
            isDisabled={busy}
            onPress={submitRetryWithPasswords}
          >
            {busy ? "套用並重試中…" : "套用密碼並重試解壓"}
          </Button>
        </>
      }
    >
      <ExtractPasswordPicker
        value={retryPwValue}
        onChange={setRetryPwValue}
        passwords={passwords}
      />
    </Modal>
    <Modal
      open={metaPreview !== null}
      onClose={() => setMetaPreview(null)}
      title={`元資料詳情：${metaPreview?.name ?? ""}`}
      size="lg"
      zIndex={70}
      footer={
        <Button variant="secondary" onPress={() => setMetaPreview(null)}>
          關閉
        </Button>
      }
    >
      <pre className="max-h-96 overflow-auto rounded-lg border border-line bg-panel2/60 p-3 font-mono text-xs text-main">
        {metaPreview
          ? (() => {
              try {
                return JSON.stringify(JSON.parse(metaPreview.raw), null, 2);
              } catch {
                return metaPreview.raw;
              }
            })()
          : ""}
      </pre>
    </Modal>
    </>
  );
}
