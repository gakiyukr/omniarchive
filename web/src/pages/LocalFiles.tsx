import { useCallback, useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { RefreshCw, Trash2 } from "lucide-react";
import { api, humanBytes, CleanupResult, LocalFileList } from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import Modal from "../components/Modal";
import { notify } from "../components/toast-provider";
import { Checkbox } from "../components/ui/checkbox";
import { CustomSelect } from "../components/ui/select";

type ConfirmMode = "uploaded" | "unuploaded" | null;

// 本地檔案管理：支援清理已上傳完成的本地檔案，亦提供「未上傳檔案」的雙重確認刪除。
export default function LocalFiles() {
  const [list, setList] = useState<LocalFileList | null>(null);
  const [folder, setFolder] = useState("");
  const [preview, setPreview] = useState<CleanupResult | null>(null);
  const [confirmMode, setConfirmMode] = useState<ConfirmMode>(null);
  const [ack, setAck] = useState(false);
  const [extraConfirmOpen, setExtraConfirmOpen] = useState(false);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const q = folder ? `?folder=${encodeURIComponent(folder)}` : "";
      const data = await api.get<LocalFileList>(`/api/local-files${q}`);
      setList(data);
      if (folder && !(data.folders ?? []).includes(folder)) {
        setFolder("");
      }
    } catch (e: any) {
      notify.error(e.message);
    }
  }, [folder]);

  useEffect(() => {
    load();
  }, [load]);

  const unuploadedItems = (list?.items ?? []).filter(
    (f) => f.unuploaded === true && !f.deletable,
  );

  const doPreview = async () => {
    setBusy(true);
    try {
      const res = await api.post<CleanupResult>("/api/local-files/cleanup", {
        folder: folder || undefined,
        dry_run: true,
      });
      setPreview(res);
      notify.info(
        `預覽完成：可刪除 ${res.candidates.length} 個已上傳檔案（${humanBytes(res.freed_bytes)}）`,
      );
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const executeCleanup = async (includeUnuploaded: boolean) => {
    if (!ack) return;
    setBusy(true);
    try {
      const res = await api.post<CleanupResult>("/api/local-files/cleanup", {
        folder: folder || undefined,
        ids: includeUnuploaded ? unuploadedItems.map((f) => f.id) : undefined,
        confirm: true,
        dry_run: false,
        include_unuploaded: includeUnuploaded,
        confirm_unuploaded: includeUnuploaded,
      });
      notify.success(
        `已刪除 ${res.deleted} 個檔案，釋放 ${humanBytes(res.freed_bytes)}` +
          (res.errors.length ? `（${res.errors.length} 筆失敗）` : ""),
      );
      if (res.errors.length) {
        notify.error(res.errors.join("；"));
      }
      setExtraConfirmOpen(false);
      setConfirmMode(null);
      setAck(false);
      setPreview(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const folderOptions = [
    { value: "", label: "全部資料夾" },
    ...(list?.folders ?? []).map((name) => ({ value: name, label: name })),
  ];

  const unuploadedCount = list?.unuploaded_count ?? unuploadedItems.length;
  const unuploadedBytes =
    list?.unuploaded_bytes ??
    unuploadedItems.reduce((sum, f) => sum + (f.file_size || 0), 0);

  return (
    <div className="space-y-4">
      <div className="space-y-1">
        <h1 className="text-lg font-semibold">本地檔案</h1>
        <p className="text-xs text-dim">
          預設僅清理「已上傳」的本地檔案以釋放空間；刪除已上傳或未上傳檔案時，將同步刪除對應的資料庫記錄（含殘留的無本地路徑記錄）。
        </p>
      </div>

      <Card className="border border-line bg-panel">
        <Card.Content className="p-4 text-sm">
          <div className="flex flex-row flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-4">
              <span>
                本地檔案 <strong>{list?.total_count ?? 0}</strong> 個 /{" "}
                {humanBytes(list?.total_bytes ?? 0)}
              </span>
              <span className="text-soft">
                已上傳可清理 <strong>{list?.deletable_count ?? 0}</strong> 個 /{" "}
                {humanBytes(list?.deletable_bytes ?? 0)}
              </span>
              <span className="text-dim">
                未上傳 <strong>{unuploadedCount}</strong> 個 /{" "}
                {humanBytes(unuploadedBytes)}
              </span>
              <CustomSelect
                className="w-48"
                value={folder}
                options={folderOptions}
                onValueChange={(v) => {
                  setFolder(v);
                  setPreview(null);
                  setConfirmMode(null);
                  setExtraConfirmOpen(false);
                }}
              />
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button size="sm" variant="secondary" isDisabled={busy} onPress={() => load()}>
                <RefreshCw className="h-3.5 w-3.5" />
                <span>重新整理</span>
              </Button>
              <Button
                size="sm"
                variant="secondary"
                isDisabled={busy || !list?.deletable_count}
                onPress={doPreview}
              >
                預覽可清理檔案
              </Button>
              <Button
                size="sm"
                variant="danger"
                isDisabled={busy || !list?.deletable_count}
                onPress={() => {
                  setConfirmMode("uploaded");
                  setAck(false);
                }}
              >
                <Trash2 className="h-3.5 w-3.5" />
                <span>刪除已上傳檔案</span>
              </Button>
              <Button
                size="sm"
                variant="secondary"
                isDisabled={busy || unuploadedCount === 0}
                onPress={() => {
                  setConfirmMode("unuploaded");
                  setAck(false);
                }}
              >
                <Trash2 className="h-3.5 w-3.5 text-red-500" />
                <span className="text-red-500">刪除未上傳檔案</span>
              </Button>
            </div>
          </div>
        </Card.Content>
      </Card>

      {preview && (
        <Card className="border border-line bg-panel">
          <Card.Header>
            <Card.Title className="text-sm font-medium">
              預覽：將刪除 {preview.candidates.length} 個檔案（
              {humanBytes(preview.freed_bytes)}）
            </Card.Title>
          </Card.Header>
          <Card.Content className="space-y-2 text-xs text-soft">
            <ul className="max-h-44 overflow-auto">
              {preview.candidates.map((f) => (
                <li key={f.id} className="py-0.5">
                  {f.folder}/{f.file_name} · {humanBytes(f.file_size)}
                </li>
              ))}
            </ul>
            {preview.candidates.length === 0 && (
              <p className="text-dim">目前沒有可清理的檔案。</p>
            )}
            {preview.skipped.length > 0 && (
              <p className="text-dim">
                略過 {preview.skipped.length} 個（未上傳、檔案不存在或路徑不安全）。
              </p>
            )}
          </Card.Content>
        </Card>
      )}

      <Modal
        open={confirmMode !== null}
        onClose={() => {
          if (!busy) {
            setConfirmMode(null);
            setAck(false);
          }
        }}
        title={
          confirmMode === "unuploaded"
            ? "刪除尚未上傳的本地檔案"
            : "確認刪除已上傳本地檔案"
        }
        size="md"
        footer={
          <>
            <Button
              variant="secondary"
              isDisabled={busy}
              onPress={() => {
                setConfirmMode(null);
                setAck(false);
              }}
            >
              取消
            </Button>
            {confirmMode === "unuploaded" ? (
              <Button
                variant="danger"
                isDisabled={!ack || busy}
                onPress={() => setExtraConfirmOpen(true)}
              >
                下一步：最終確認
              </Button>
            ) : (
              <Button
                variant="danger"
                isDisabled={!ack || busy}
                onPress={() => executeCleanup(false)}
              >
                {busy ? "刪除中…" : "確認刪除"}
              </Button>
            )}
          </>
        }
      >
        {confirmMode === "unuploaded" ? (
          <>
            <p className="text-sm text-soft">
              即將刪除目前範圍內 <strong>{unuploadedCount}</strong> 個
              <strong className="text-red-500">尚未上傳到雲端</strong>的本地檔案，共{" "}
              {humanBytes(unuploadedBytes)}
              {folder ? `（資料夾：${folder}）` : ""}。
            </p>
            <p className="text-xs text-red-500">
              高風險操作：將同步刪除本機檔案與資料庫記錄，這些檔案沒有雲端備份，刪除後將永久遺失且無法復原！
            </p>
            <label className="flex cursor-pointer items-center gap-2 text-sm text-main">
              <Checkbox
                checked={ack}
                onCheckedChange={(c) => setAck(c === true)}
              />
              <span>我了解這些檔案尚未上傳至雲端，刪除後將永久遺失且無法復原</span>
            </label>
          </>
        ) : (
          <>
            <p className="text-sm text-soft">
              即將刪除目前範圍內 <strong>{list?.deletable_count ?? 0}</strong>{" "}
              個已上傳成功的檔案，共 {humanBytes(list?.deletable_bytes ?? 0)}
              {folder ? `（資料夾：${folder}）` : ""}。未上傳的檔案不會被刪除。
            </p>
            <p className="text-xs text-red-500">
              將同步刪除本機檔案與資料庫對應記錄，刪除後無法復原；請先確認雲端檔案完整可存取。
            </p>
            <label className="flex cursor-pointer items-center gap-2 text-sm text-main">
              <Checkbox
                checked={ack}
                onCheckedChange={(c) => setAck(c === true)}
              />
              <span>我已確認這些檔案已上傳完成，並了解刪除後無法復原</span>
            </label>
          </>
        )}
      </Modal>

      <ConfirmDialog
        open={extraConfirmOpen}
        title="最終確認：刪除未上傳檔案"
        description={`確定要永久刪除這 ${unuploadedCount} 個尚未上傳的本地檔案（${humanBytes(unuploadedBytes)}）並同步刪除資料庫記錄嗎？此動作無法復原，雲端亦無備份。`}
        confirmLabel="永久刪除"
        busy={busy}
        onConfirm={() => executeCleanup(true)}
        onClose={() => setExtraConfirmOpen(false)}
      />

      <Card className="border border-line bg-panel">
        <Card.Content className="overflow-x-auto p-0">
          <table className="w-full min-w-[760px] table-fixed text-sm">
            <thead className="border-b border-line bg-panel2/60 text-left text-xs text-dim">
              <tr>
                <th className="w-36 px-4 py-3 font-medium">資料夾</th>
                <th className="px-4 py-3 font-medium">檔案</th>
                <th className="w-24 px-4 py-3 font-medium">大小</th>
                <th className="w-28 px-4 py-3 font-medium">上傳狀態</th>
                <th className="w-20 px-4 py-3 font-medium">可清理</th>
                <th className="w-48 px-4 py-3 font-medium">備註</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {(list?.items ?? []).map((f) => (
                <tr key={f.id}>
                  <td className="truncate px-4 py-2.5 text-soft">
                    {f.folder || "-"}
                  </td>
                  <td
                    className="truncate px-4 py-2.5"
                    title={f.effective_path || f.local_path}
                  >
                    {f.file_name || "-"}
                  </td>
                  <td className="px-4 py-2.5 text-soft">
                    {humanBytes(f.file_size)}
                  </td>
                  <td className="px-4 py-2.5">
                    <StatusChip status={f.upload_status} />
                  </td>
                  <td className="px-4 py-2.5">
                    <StatusChip
                      status={f.deletable ? "enabled" : "disabled"}
                      label={f.deletable ? "是" : "否"}
                    />
                  </td>
                  <td className="truncate px-4 py-2.5 text-dim" title={f.reason}>
                    {f.reason || f.remote_path || "-"}
                  </td>
                </tr>
              ))}
              {(list?.items.length ?? 0) === 0 && (
                <tr>
                  <td colSpan={6} className="px-4 py-6 text-center text-dim">
                    尚無本地檔案。
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </Card.Content>
      </Card>
    </div>
  );
}
