import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Archive, RefreshCw, Trash2, Upload } from "lucide-react";
import {
  api,
  humanBytes,
  CleanupResult,
  LocalFileList,
  LocalFileRow,
  PasswordRow,
} from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import {
  buildPasswordPayload,
  EMPTY_PASSWORD_PICKER,
  ExtractPasswordPicker,
  PasswordPickerValue,
} from "../components/ExtractPasswordPicker";
import Modal, { Field } from "../components/Modal";
import { notify } from "../components/toast-provider";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import { isArchiveFileName, stripArchiveExt } from "../lib/archiveName";
import { navigatePath } from "../lib/router";
import {
  buildUploadChoiceOptions,
  DefaultUploadTarget,
  EMPTY_DEFAULT_UPLOAD_TARGET,
  hasDefaultUploadTarget,
  parseDefaultUploadTarget,
  previewFinalUploadDir,
  remoteSubPathMeta,
  resolveUploadSubmission,
} from "../lib/uploadTarget";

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

  // 本地檔案單獨解壓／上傳與手動刪除狀態
  const [selectedIDs, setSelectedIDs] = useState<number[]>([]);
  const [deleteTargets, setDeleteTargets] = useState<LocalFileRow[]>([]);
  const [processOpen, setProcessOpen] = useState(false);
  const [processTargets, setProcessTargets] = useState<LocalFileRow[]>([]);
  const [procExtract, setProcExtract] = useState(true);
  const [procUpload, setProcUpload] = useState(true);
  const [procKeepLocal, setProcKeepLocal] = useState(true);
  const [procDeleteArchive, setProcDeleteArchive] = useState(false);
  const [procUploadChoice, setProcUploadChoice] = useState("default");
  const [procRemotePath, setProcRemotePath] = useState("");
  const [procRemoteFolder, setProcRemoteFolder] = useState("");
  const [procPw, setProcPw] = useState<PasswordPickerValue>(EMPTY_PASSWORD_PICKER);
  const [remotes, setRemotes] = useState<string[]>([]);
  const [defaultTarget, setDefaultTarget] = useState<DefaultUploadTarget>(
    EMPTY_DEFAULT_UPLOAD_TARGET,
  );
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch(() => setRemotes([]));
    api
      .get<{ upload?: { default_remote?: string; default_remote_path?: string } }>("/api/settings")
      .then((s) => {
        const def = parseDefaultUploadTarget(s);
        setDefaultTarget(def);
        if (!hasDefaultUploadTarget(def)) setProcUploadChoice("none");
      })
      .catch(() => {
        setDefaultTarget(EMPTY_DEFAULT_UPLOAD_TARGET);
        setProcUploadChoice("none");
      });
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  const reqIdRef = useRef(0);

  const load = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    try {
      const q = folder ? `?folder=${encodeURIComponent(folder)}` : "";
      const data = await api.get<LocalFileList>(`/api/local-files${q}`);
      if (reqId !== reqIdRef.current) return;
      setList(data);
      const validSet = new Set((data.items ?? []).map((x) => x.id));
      setSelectedIDs((prev) => prev.filter((id) => validSet.has(id)));
      if (folder && !(data.folders ?? []).includes(folder)) {
        setFolder("");
      }
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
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

  const executeDeleteTargets = async () => {
    if (deleteTargets.length === 0) return;
    const hasUnuploaded = deleteTargets.some((f) => f.unuploaded === true && !f.deletable);
    setBusy(true);
    try {
      const res = await api.post<CleanupResult>("/api/local-files/cleanup", {
        ids: deleteTargets.map((f) => f.id),
        confirm: true,
        dry_run: false,
        include_unuploaded: hasUnuploaded,
        confirm_unuploaded: hasUnuploaded,
      });
      notify.success(
        `已刪除 ${res.deleted} 個項目，釋放 ${humanBytes(res.freed_bytes)}` +
          (res.errors.length ? `（${res.errors.length} 筆失敗）` : ""),
      );
      if (res.errors.length) {
        notify.error(res.errors.join("；"));
      }
      if (res.deleted === 0 && res.skipped.length > 0) {
        notify.info(`已略過：${res.skipped.map((s) => s.reason).join("；")}`);
      }
      const deletedIDs = new Set(res.candidates.map((c) => c.id));
      setSelectedIDs((prev) => prev.filter((id) => !deletedIDs.has(id)));
      setDeleteTargets([]);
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

  const allItems = list?.items ?? [];
  const allItemsSelected =
    allItems.length > 0 && allItems.every((f) => selectedIDs.includes(f.id));
  const selectedExistingItems = allItems.filter(
    (f) => selectedIDs.includes(f.id) && f.exists,
  );
  const selectedCleanableItems = allItems.filter(
    (f) => selectedIDs.includes(f.id) && (f.deletable || f.unuploaded === true),
  );

  const openProcessModal = (targets: LocalFileRow[]) => {
    const valid = targets.filter((f) => f.exists);
    if (valid.length === 0) {
      notify.error("請至少選擇一個存在於磁碟上的本地檔案或目錄");
      return;
    }
    const hasFile = valid.some((f) => f.kind !== "dir");
    const hasArchive = valid.some(
      (f) => f.kind !== "dir" && isArchiveFileName(f.file_name),
    );
    setProcessTargets(valid);
    setProcExtract(hasFile && hasArchive);
    const hasDef = hasDefaultUploadTarget(defaultTarget);
    const canAutoUpload = hasDef || remotes.length > 0;
    setProcUpload(canAutoUpload);
    setProcUploadChoice(
      hasDef ? "default" : remotes.length > 0 ? remotes[0] : "none",
    );
    setProcRemotePath("");
    const guessedFolder =
      valid.find((f) => f.folder)?.folder ||
      stripArchiveExt(valid[0].file_name);
    setProcRemoteFolder(guessedFolder);
    setProcKeepLocal(true);
    setProcDeleteArchive(false);
    setProcPw(EMPTY_PASSWORD_PICKER);
    setProcessOpen(true);
  };

  const submitLocalProcess = async () => {
    if (processTargets.length === 0) return;
    if (!procExtract && !procUpload) {
      notify.error("請至少勾選「解壓壓縮包」或「上傳至雲端」其中一項");
      return;
    }
    if (procUpload && procUploadChoice === "none") {
      notify.error("請選擇上傳目標 Remote，或取消勾選上傳");
      return;
    }
    const body: Record<string, unknown> = {
      ids: processTargets.map((f) => f.id),
      extract: procExtract,
      auto_upload: procUpload,
      keep_local: procKeepLocal,
      delete_archive_after_extract: procExtract && procDeleteArchive,
      remote_folder: procRemoteFolder.trim(),
    };
    if (procUpload) {
      const uploadSub = resolveUploadSubmission(procUploadChoice, procRemotePath, defaultTarget);
      if (uploadSub.targetRemote) {
        body.target_remote = uploadSub.targetRemote;
      }
    }
    if (procExtract) {
      const pw = buildPasswordPayload(procPw);
      if (pw.password_mode) body.password_mode = pw.password_mode;
      if (pw.password_ids.length > 0) body.password_ids = pw.password_ids;
      if (pw.manual_passwords.length > 0) body.manual_passwords = pw.manual_passwords;
      if (pw.save_to_vault) {
        body.save_to_vault = true;
        if (pw.save_label) body.save_label = pw.save_label;
      }
    }

    setBusy(true);
    try {
      const task = await api.post<{ id: number; title: string }>("/api/local-files/tasks", body);
      notify.success(`已建立任務 #${task.id}（${task.title}），調度器將自動執行`);
      setProcessOpen(false);
      setSelectedIDs([]);
      if (procExtract && procPw.saveToVault) {
        api
          .get<{ items: PasswordRow[] }>("/api/passwords")
          .then((d) => setPasswords(d.items ?? []))
          .catch(() => {});
      }
      navigatePath("/tasks");
    } catch (e: any) {
      notify.error(e.message || "建立本地解壓／上傳任務失敗");
    } finally {
      setBusy(false);
    }
  };

  const uploadOptions = buildUploadChoiceOptions(remotes, defaultTarget, {
    includeNone: false,
    defaultPrefix: "自動上傳至預設目標",
    showDefaultWhenEmpty: false,
    emptyFallbackLabel: "無可用 Remote（請先於上傳頁配置）",
  });
  const procSubPathMeta = remoteSubPathMeta(procUploadChoice, defaultTarget);
  const procFinalPreview = previewFinalUploadDir(
    procUploadChoice,
    procRemotePath,
    defaultTarget,
    procRemoteFolder,
  );
  const targetsHasRegularFile = processTargets.some((f) => f.kind !== "dir");

  return (
    <div className="space-y-4">
      <div className="space-y-1">
        <h1 className="text-lg font-semibold">本地檔案</h1>
        <p className="text-xs text-dim">
          系統會自動掃描磁碟中的解壓產物與失敗暫存檔並同步入庫；支援單筆／勾選刪除與整批清理，刪除時會同步移除本機檔案、空目錄與資料庫記錄。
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
              <Button
                size="sm"
                variant="primary"
                isDisabled={busy || selectedExistingItems.length === 0}
                onPress={() => openProcessModal(selectedExistingItems)}
              >
                <Archive className="h-3.5 w-3.5" />
                <span>
                  解壓／上傳已選
                  {selectedExistingItems.length > 0 ? ` (${selectedExistingItems.length})` : ""}
                </span>
              </Button>
              <Button
                size="sm"
                variant="danger"
                isDisabled={busy || selectedCleanableItems.length === 0}
                onPress={() => setDeleteTargets(selectedCleanableItems)}
              >
                <Trash2 className="h-3.5 w-3.5" />
                <span>
                  刪除已選
                  {selectedCleanableItems.length > 0 ? ` (${selectedCleanableItems.length})` : ""}
                </span>
              </Button>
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

      <ConfirmDialog
        open={deleteTargets.length > 0}
        title={
          deleteTargets.length === 1
            ? "確認刪除本地檔案"
            : `確認刪除所選 ${deleteTargets.length} 個項目`
        }
        description={(() => {
          const totalBytes = deleteTargets.reduce((s, f) => s + (f.file_size || 0), 0);
          const unupCnt = deleteTargets.filter((f) => f.unuploaded === true && !f.deletable).length;
          const label =
            deleteTargets.length === 1
              ? `「${deleteTargets[0].file_name || deleteTargets[0].local_path}」（${humanBytes(totalBytes)}）`
              : `這 ${deleteTargets.length} 個項目（共 ${humanBytes(totalBytes)}）`;
          return (
            `確定要刪除 ${label} 並同步清理資料庫記錄嗎？` +
            (unupCnt > 0 ? `（內含 ${unupCnt} 個尚未上傳檔案，刪除後無法復原）` : "此動作無法復原。")
          );
        })()}
        confirmLabel="確認刪除"
        busy={busy}
        onConfirm={executeDeleteTargets}
        onClose={() => {
          if (!busy) setDeleteTargets([]);
        }}
      />

      <Modal
        open={processOpen}
        onClose={() => {
          if (!busy) setProcessOpen(false);
        }}
        title="建立本地解壓／上傳任務"
        subtitle="針對已落盤的本機檔案直接解壓或以 Rclone 上傳，全程不重新下載。"
        size="lg"
        footer={
          <>
            <Button
              variant="secondary"
              isDisabled={busy}
              onPress={() => setProcessOpen(false)}
            >
              取消
            </Button>
            <Button
              variant="primary"
              isDisabled={busy || (!procExtract && !procUpload)}
              onPress={submitLocalProcess}
            >
              <Upload className="h-3.5 w-3.5" />
              <span>{busy ? "建立中…" : "建立解壓／上傳任務"}</span>
            </Button>
          </>
        }
      >
        <div className="space-y-4 text-sm">
          <div className="space-y-1.5 rounded-xl border border-line bg-panel2/40 p-3">
            <div className="flex items-center justify-between text-xs">
              <span className="font-medium text-main">
                已選擇 {processTargets.length} 個項目
              </span>
              <span className="text-dim">
                合計 {humanBytes(processTargets.reduce((s, f) => s + (f.file_size || 0), 0))}
              </span>
            </div>
            <ul className="max-h-28 space-y-1 overflow-y-auto text-xs text-soft">
              {processTargets.map((f) => (
                <li key={f.id} className="flex items-center justify-between gap-2">
                  <span className="truncate font-mono">
                    {f.kind === "dir" ? "[目錄] " : ""}
                    {f.folder ? `${f.folder}/` : ""}
                    {f.file_name}
                  </span>
                  <span className="shrink-0 text-dim">{humanBytes(f.file_size)}</span>
                </li>
              ))}
            </ul>
          </div>

          <div className="flex flex-wrap gap-5 text-xs text-main">
            <label
              className={`flex items-center gap-2 ${
                targetsHasRegularFile ? "cursor-pointer" : "cursor-not-allowed opacity-50"
              }`}
            >
              <Checkbox
                checked={procExtract}
                disabled={!targetsHasRegularFile}
                onCheckedChange={(c) => setProcExtract(c === true)}
              />
              <span>
                解壓壓縮包{!targetsHasRegularFile ? "（僅選到已解壓目錄）" : ""}
              </span>
            </label>
            <label className="flex cursor-pointer items-center gap-2">
              <Checkbox
                checked={procUpload}
                onCheckedChange={(c) => setProcUpload(c === true)}
              />
              <span>上傳至雲端（Rclone）</span>
            </label>
          </div>

          {procExtract && (
            <div className="space-y-2.5">
              <ExtractPasswordPicker
                value={procPw}
                onChange={setProcPw}
                passwords={passwords}
              />
              <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                <Checkbox
                  checked={procDeleteArchive}
                  onCheckedChange={(c) => setProcDeleteArchive(c === true)}
                />
                <span>
                  解壓（並確認上傳完成）後刪除原始壓縮包（僅當取消「保留本機檔案」或不上傳時生效）
                </span>
              </label>
            </div>
          )}

          {procUpload && (
            <div className="space-y-3 rounded-xl border border-line bg-panel2/30 p-3">
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label="上傳目標">
                  <CustomSelect
                    value={procUploadChoice}
                    onValueChange={setProcUploadChoice}
                    options={uploadOptions}
                  />
                </Field>
                <Field label="雲端資料夾名" hint="留空則沿用本機所屬資料夾名">
                  <Input
                    value={procRemoteFolder}
                    onChange={(e) => setProcRemoteFolder(e.target.value)}
                    placeholder="例如：my_pack"
                  />
                </Field>
              </div>
              {procUploadChoice !== "none" && (
                <Field
                  label={procSubPathMeta.label}
                  hint={
                    procFinalPreview
                      ? `最終上傳目錄：${procFinalPreview}`
                      : undefined
                  }
                >
                  <Input
                    value={procRemotePath}
                    onChange={(e) => setProcRemotePath(e.target.value)}
                    placeholder={procSubPathMeta.placeholder}
                  />
                </Field>
              )}
              <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                <Checkbox
                  checked={procKeepLocal}
                  onCheckedChange={(c) => setProcKeepLocal(c === true)}
                />
                <span>上傳完成後保留本機檔案與解壓產物（建議保持勾選，確認雲端完整後再清理）</span>
              </label>
            </div>
          )}
        </div>
      </Modal>

      <Card className="border border-line bg-panel">
        <Card.Content className="overflow-x-auto p-0">
          <table className="w-full min-w-[860px] table-fixed text-sm">
            <thead className="border-b border-line bg-panel2/60 text-left text-xs text-dim">
              <tr>
                <th className="w-10 px-3 py-3 text-center">
                  <Checkbox
                    checked={allItemsSelected}
                    disabled={allItems.length === 0}
                    onCheckedChange={(c) =>
                      setSelectedIDs(c === true ? allItems.map((f) => f.id) : [])
                    }
                  />
                </th>
                <th className="w-36 px-3 py-3 font-medium">資料夾</th>
                <th className="px-3 py-3 font-medium">檔案</th>
                <th className="w-24 px-3 py-3 font-medium">大小</th>
                <th className="w-24 px-3 py-3 font-medium">上傳狀態</th>
                <th className="w-16 px-3 py-3 font-medium">可清理</th>
                <th className="w-40 px-3 py-3 font-medium">備註</th>
                <th className="w-44 px-3 py-3 text-right font-medium">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line">
              {allItems.map((f) => {
                const canDelete = f.deletable || f.unuploaded === true;
                return (
                  <tr key={f.id}>
                    <td className="px-3 py-2.5 text-center">
                      <Checkbox
                        checked={selectedIDs.includes(f.id)}
                        onCheckedChange={(c) =>
                          setSelectedIDs((prev) =>
                            c === true
                              ? prev.includes(f.id)
                                ? prev
                                : [...prev, f.id]
                              : prev.filter((id) => id !== f.id),
                          )
                        }
                      />
                    </td>
                    <td className="truncate px-3 py-2.5 text-soft">
                      {f.folder || "-"}
                    </td>
                    <td
                      className="truncate px-3 py-2.5"
                      title={f.effective_path || f.local_path}
                    >
                      {f.kind === "dir" ? "[目錄] " : ""}
                      {f.file_name || "-"}
                    </td>
                    <td className="px-3 py-2.5 text-soft">
                      {humanBytes(f.file_size)}
                    </td>
                    <td className="px-3 py-2.5">
                      <StatusChip status={f.upload_status} />
                    </td>
                    <td className="px-3 py-2.5">
                      <StatusChip
                        status={f.deletable ? "enabled" : "disabled"}
                        label={f.deletable ? "是" : "否"}
                      />
                    </td>
                    <td className="truncate px-3 py-2.5 text-dim" title={f.reason}>
                      {f.reason || f.remote_path || "-"}
                    </td>
                    <td className="px-3 py-2.5 text-right">
                      <div className="inline-flex items-center justify-end gap-1.5">
                        {f.exists && (
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={busy}
                            onPress={() => openProcessModal([f])}
                          >
                            解壓／上傳
                          </Button>
                        )}
                        <Button
                          size="sm"
                          variant="danger"
                          isDisabled={busy || !canDelete}
                          onPress={() => setDeleteTargets([f])}
                        >
                          刪除
                        </Button>
                      </div>
                    </td>
                  </tr>
                );
              })}
              {(list?.items.length ?? 0) === 0 && (
                <tr>
                  <td colSpan={8} className="px-4 py-6 text-center text-dim">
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
