import { useCallback, useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Copy, Plus, RefreshCw, Trash2 } from "lucide-react";
import { api, humanBytes, fmtTime, PasswordRow } from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import { Table } from "../components/table-lazy";
import { notify } from "../components/toast-provider";
import { Input } from "../components/ui/input";

// Archives 頁：解壓記錄（含 wrong_password/failed 分類與失敗原因）與密碼庫管理。
interface ArchiveRow {
  id: number;
  task_item_id: number;
  archive_format: string;
  status: string;
  extracted_dir: string;
  file_count: number;
  total_size: number;
  error: string;
  error_code?: string;
  created_at: number;
}

export default function Archives() {
  const [rows, setRows] = useState<ArchiveRow[]>([]);
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [label, setLabel] = useState("");
  const [password, setPassword] = useState("");
  const [deleteId, setDeleteId] = useState<number | null>(null);
  const [deleteArchiveId, setDeleteArchiveId] = useState<number | null>(null);
  const [purgeArchiveMode, setPurgeArchiveMode] = useState<"failed" | "all" | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const [a, p] = await Promise.all([
        api.get<{ items: ArchiveRow[] }>("/api/archives"),
        api.get<{ items: PasswordRow[] }>("/api/passwords"),
      ]);
      setRows(a.items);
      setPasswords(p.items);
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const addPassword = async () => {
    if (!password) return;
    setBusy(true);
    try {
      await api.post("/api/passwords", { label, password });
      setPassword("");
      setLabel("");
      notify.success("已新增密碼候選");
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    if (deleteId === null) return;
    setBusy(true);
    try {
      await api.del(`/api/passwords/${deleteId}`);
      notify.info("已刪除密碼候選");
      setDeleteId(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const confirmDeleteArchive = async () => {
    if (deleteArchiveId === null) return;
    setBusy(true);
    try {
      await api.del(`/api/archives/${deleteArchiveId}`);
      notify.info(`已刪除解壓記錄 #${deleteArchiveId}`);
      setDeleteArchiveId(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const confirmPurgeArchives = async () => {
    if (!purgeArchiveMode) return;
    setBusy(true);
    try {
      const res = await api.post<{ deleted: number }>("/api/archives/purge", {
        mode: purgeArchiveMode,
      });
      const label = purgeArchiveMode === "failed" ? "失敗／密碼錯誤" : "全部";
      if ((res.deleted ?? 0) === 0) {
        notify.info(`目前沒有可清除的${label}解壓記錄`);
      } else {
        notify.success(`已清除 ${res.deleted} 筆${label}解壓記錄`);
      }
      setPurgeArchiveMode(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const failedArchiveCount = rows.filter(
    (r) => r.status === "failed" || r.status === "wrong_password",
  ).length;

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-lg font-semibold">壓縮包解壓記錄</h1>
        <div className="flex flex-wrap items-center gap-2">
          <Button
            size="sm"
            variant="secondary"
            isDisabled={failedArchiveCount === 0 || busy}
            onPress={() => setPurgeArchiveMode("failed")}
          >
            <Trash2 className="h-3.5 w-3.5 text-amber-500" />
            <span>清除失敗</span>
          </Button>
          <Button
            size="sm"
            variant="secondary"
            isDisabled={rows.length === 0 || busy}
            onPress={() => setPurgeArchiveMode("all")}
          >
            <Trash2 className="h-3.5 w-3.5 text-red-500" />
            <span>清空全部</span>
          </Button>
          <Button size="sm" variant="secondary" onPress={() => load()}>
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重新整理</span>
          </Button>
        </div>
      </div>

      <Card className="border border-line bg-panel">
        <Card.Content className="p-0">
          <Table>
            <Table.ScrollContainer className="overflow-x-auto">
              <Table.Content aria-label="壓縮包解壓記錄" className="min-w-[900px] table-fixed">
                <Table.Header>
                  <Table.Column isRowHeader className="w-16">
                    ID
                  </Table.Column>
                  <Table.Column className="w-20">格式</Table.Column>
                  <Table.Column className="w-28">狀態</Table.Column>
                  <Table.Column className="w-20">檔案數</Table.Column>
                  <Table.Column className="w-24">解壓大小</Table.Column>
                  <Table.Column>失敗原因</Table.Column>
                  <Table.Column className="w-40">時間</Table.Column>
                  <Table.Column className="w-24">操作</Table.Column>
                </Table.Header>
                <Table.Body>
                  {rows.map((r) => (
                    <Table.Row key={r.id}>
                      <Table.Cell className="font-mono text-dim">{r.id}</Table.Cell>
                      <Table.Cell>{r.archive_format || "-"}</Table.Cell>
                      <Table.Cell>
                        <StatusChip status={r.status} />
                      </Table.Cell>
                      <Table.Cell>{r.file_count}</Table.Cell>
                      <Table.Cell>{humanBytes(r.total_size)}</Table.Cell>
                      <Table.Cell className="text-soft">
                        <div className="flex min-w-0 items-center gap-1.5 overflow-hidden">
                          {r.error_code && (
                            <ErrorCodeBadge code={r.error_code} compact />
                          )}
                          <span className="min-w-0 flex-1 truncate" title={r.error}>
                            {r.error || "-"}
                          </span>
                        </div>
                      </Table.Cell>
                      <Table.Cell className="text-xs text-dim">
                        {fmtTime(r.created_at)}
                      </Table.Cell>
                      <Table.Cell>
                        <Button
                          size="sm"
                          variant="secondary"
                          className="whitespace-nowrap text-red-500"
                          isDisabled={busy}
                          onPress={() => setDeleteArchiveId(r.id)}
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                          <span>刪除</span>
                        </Button>
                      </Table.Cell>
                    </Table.Row>
                  ))}
                  {rows.length === 0 && (
                    <Table.Row>
                      <Table.Cell colSpan={8} className="py-6 text-center text-dim">
                        尚無解壓記錄。
                      </Table.Cell>
                    </Table.Row>
                  )}
                </Table.Body>
              </Table.Content>
            </Table.ScrollContainer>
          </Table>
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-base font-semibold">密碼庫</Card.Title>
          <Card.Description className="text-xs text-dim">
            AES-GCM 加密落庫，自動解壓時依成功次數優先嘗試。
          </Card.Description>
        </Card.Header>
        <Card.Content className="space-y-4">
          <div className="flex flex-wrap gap-2 text-sm">
            <Input
              className="w-40"
              placeholder="標籤"
              value={label}
              onChange={(e) => setLabel(e.target.value)}
            />
            <Input
              className="w-60 font-mono"
              type="text"
              placeholder="解壓密碼（明文輸入，AES-GCM 加密儲存）"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && addPassword()}
            />
            <Button
              variant="primary"
              isDisabled={!password || busy}
              onPress={addPassword}
            >
              <Plus className="h-3.5 w-3.5" />
              <span>新增</span>
            </Button>
          </div>

          <ul className="divide-y divide-line text-sm">
            {passwords.map((p) => (
              <li
                key={p.id}
                className="flex flex-wrap items-center justify-between gap-2 py-2.5"
              >
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <span className="font-mono text-xs text-dim">#{p.id}</span>
                  <span className="font-medium text-main">
                    {p.label || "（無標籤）"}
                  </span>
                  <code className="max-w-xs truncate rounded-md border border-line bg-panel2 px-2 py-0.5 font-mono text-xs text-main select-all">
                    {p.password || "（無法解密）"}
                  </code>
                  <span className="text-xs text-dim">
                    成功 {p.success_count} 次
                  </span>
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  {p.password && (
                    <Button
                      size="sm"
                      variant="ghost"
                      onPress={() => {
                        navigator.clipboard?.writeText(p.password);
                        notify.success("已複製密碼");
                      }}
                    >
                      <Copy className="h-3.5 w-3.5" />
                      <span>複製</span>
                    </Button>
                  )}
                  <Button
                    size="sm"
                    variant="ghost"
                    onPress={() => setDeleteId(p.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5 text-red-500" />
                    <span className="text-red-500">刪除</span>
                  </Button>
                </div>
              </li>
            ))}
            {passwords.length === 0 && (
              <li className="py-3 text-center text-xs text-dim">尚無密碼。</li>
            )}
          </ul>
        </Card.Content>
      </Card>

      <ConfirmDialog
        open={deleteId !== null}
        title="刪除密碼候選"
        description={`確定要刪除密碼 #${deleteId ?? ""} 嗎？刪除後無法復原。`}
        confirmLabel="確認刪除"
        busy={busy}
        onConfirm={confirmDelete}
        onClose={() => setDeleteId(null)}
      />
      <ConfirmDialog
        open={deleteArchiveId !== null}
        title="刪除解壓記錄"
        description={`確定要從資料庫刪除解壓記錄 #${deleteArchiveId ?? ""} 嗎？僅清除歷史記錄，不會刪除磁碟上的檔案。`}
        confirmLabel="確認刪除"
        busy={busy}
        onConfirm={confirmDeleteArchive}
        onClose={() => setDeleteArchiveId(null)}
      />
      <ConfirmDialog
        open={purgeArchiveMode !== null}
        title={purgeArchiveMode === "failed" ? "清除所有失敗解壓記錄" : "清空全部解壓記錄"}
        description={
          purgeArchiveMode === "failed"
            ? `將從資料庫徹底刪除所有「失敗」與「密碼錯誤」的解壓記錄（目前頁可見 ${failedArchiveCount} 筆），不會刪除磁碟上的任何檔案。`
            : "將從資料庫徹底清空全部壓縮包解壓歷史記錄，不會刪除磁碟上的任何檔案。"
        }
        confirmLabel="確認清除"
        busy={busy}
        onConfirm={confirmPurgeArchives}
        onClose={() => setPurgeArchiveMode(null)}
      />
    </div>
  );
}
