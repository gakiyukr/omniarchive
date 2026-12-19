import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Archive,
  ArrowLeft,
  ChevronRight,
  Folder,
  FolderOpen,
  RefreshCw,
  Trash2,
  Upload,
} from "lucide-react";
import {
  api,
  CleanupResult,
  humanBytes,
  LocalFileList,
  LocalFileRow,
  LocalFolderSummary,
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
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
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

const UNGROUPED_LABEL = "根目錄（未歸類檔案）";

function displayFolderName(name: string): string {
  return name ? name : UNGROUPED_LABEL;
}

function folderStatusLabel(f: LocalFolderSummary): { status: string; label: string } {
  switch (f.upload_status) {
    case "uploaded":
      return { status: "uploaded", label: "全部已上傳" };
    case "uploading":
      return { status: "uploading", label: "上傳中" };
    case "partial":
      return {
        status: "paused",
        label: `部分上傳 (${f.uploaded_count}/${f.total_count})`,
      };
    default:
      return { status: "none", label: "未上傳" };
  }
}

// 本地檔案管理：預設以資料夾層級展示，點開資料夾可檢視具體檔案，支援整包上傳與清理。
export default function LocalFiles() {
  const [list, setList] = useState<LocalFileList | null>(null);
  // openedFolder 為 null 時顯示資料夾列表；非 null 時顯示該資料夾內的具體檔案（"" 代表根目錄未歸類檔案）
  const [openedFolder, setOpenedFolder] = useState<string | null>(null);
  const [selectedFolders, setSelectedFolders] = useState<string[]>([]);
  const [selectedIDs, setSelectedIDs] = useState<number[]>([]);

  const [preview, setPreview] = useState<CleanupResult | null>(null);
  const [confirmMode, setConfirmMode] = useState<ConfirmMode>(null);
  const [ack, setAck] = useState(false);
  const [extraConfirmOpen, setExtraConfirmOpen] = useState(false);
  const [busy, setBusy] = useState(false);

  // 手動刪除與本地解壓／上傳任務彈窗狀態
  const [deleteTargets, setDeleteTargets] = useState<LocalFileRow[]>([]);
  const [deleteTitle, setDeleteTitle] = useState<string>("");
  const [processOpen, setProcessOpen] = useState(false);
  const [processTargets, setProcessTargets] = useState<LocalFileRow[]>([]);
  const [processFolders, setProcessFolders] = useState<string[]>([]);
  const [procOnlyUnuploaded, setProcOnlyUnuploaded] = useState(false);
  const [procExtract, setProcExtract] = useState(false);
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
      const data = await api.get<LocalFileList>("/api/local-files");
      if (reqId !== reqIdRef.current) return;
      setList(data);
      const validIDs = new Set((data.items ?? []).map((x) => x.id));
      setSelectedIDs((prev) => prev.filter((id) => validIDs.has(id)));
      const folderNames = new Set(
        (data.folder_summaries ?? []).map((f) => f.name),
      );
      if (folderNames.size === 0) {
        for (const it of data.items ?? []) {
          folderNames.add(it.folder || "");
        }
      }
      setSelectedFolders((prev) => prev.filter((name) => folderNames.has(name)));
      setOpenedFolder((prev) => (prev !== null && !folderNames.has(prev) ? null : prev));
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const allItems = useMemo(() => list?.items ?? [], [list]);

  // 依資料夾名分組檔案，點開任意資料夾即可立即展示其具體檔案清單
  const itemsByFolder = useMemo(() => {
    const map = new Map<string, LocalFileRow[]>();
    for (const item of allItems) {
      const key = item.folder || "";
      const bucket = map.get(key);
      if (bucket) {
        bucket.push(item);
      } else {
        map.set(key, [item]);
      }
    }
    return map;
  }, [allItems]);

  // 資料夾彙總清單：優先使用後端回傳的 folder_summaries，並保底由 items 計算
  const folderSummaries = useMemo<LocalFolderSummary[]>(() => {
    if (list?.folder_summaries && list.folder_summaries.length > 0) {
      return list.folder_summaries;
    }
    const out: LocalFolderSummary[] = [];
    for (const [name, items] of itemsByFolder.entries()) {
      let totalBytes = 0;
      let existingCount = 0;
      let existingBytes = 0;
      let uploadedCount = 0;
      let uploadedBytes = 0;
      let unuploadedCount = 0;
      let unuploadedBytes = 0;
      let deletableCount = 0;
      let deletableBytes = 0;
      let uploadingCount = 0;
      for (const f of items) {
        totalBytes += f.file_size || 0;
        if (f.exists) {
          existingCount++;
          existingBytes += f.file_size || 0;
        }
        if (f.upload_status === "uploaded") {
          uploadedCount++;
          uploadedBytes += f.file_size || 0;
        } else if (f.upload_status === "uploading") {
          uploadingCount++;
        }
        if (f.deletable) {
          deletableCount++;
          deletableBytes += f.file_size || 0;
        } else if (f.unuploaded) {
          unuploadedCount++;
          unuploadedBytes += f.file_size || 0;
        }
      }
      const upload_status =
        uploadingCount > 0
          ? "uploading"
          : items.length > 0 && uploadedCount === items.length
            ? "uploaded"
            : uploadedCount > 0
              ? "partial"
              : "none";
      out.push({
        name,
        total_count: items.length,
        total_bytes: totalBytes,
        existing_count: existingCount,
        existing_bytes: existingBytes,
        uploaded_count: uploadedCount,
        uploaded_bytes: uploadedBytes,
        unuploaded_count: unuploadedCount,
        unuploaded_bytes: unuploadedBytes,
        deletable_count: deletableCount,
        deletable_bytes: deletableBytes,
        uploading_count: uploadingCount,
        upload_status,
      });
    }
    out.sort((a, b) => {
      if (a.name === "" && b.name !== "") return 1;
      if (a.name !== "" && b.name === "") return -1;
      return a.name.localeCompare(b.name);
    });
    return out;
  }, [list?.folder_summaries, itemsByFolder]);

  // 當前作用範圍內的項目（資料夾總覽 = 全部；點開資料夾 = 該資料夾內檔案）
  const activeItems = useMemo(
    () => (openedFolder === null ? allItems : itemsByFolder.get(openedFolder) ?? []),
    [openedFolder, allItems, itemsByFolder],
  );

  const activeFolderSummary = useMemo(
    () =>
      openedFolder === null
        ? null
        : folderSummaries.find((f) => f.name === openedFolder) ?? null,
    [openedFolder, folderSummaries],
  );

  const scopeStats = useMemo(() => {
    let totalBytes = 0;
    let deletableCount = 0;
    let deletableBytes = 0;
    let unuploadedCount = 0;
    let unuploadedBytes = 0;
    for (const f of activeItems) {
      totalBytes += f.file_size || 0;
      if (f.deletable) {
        deletableCount++;
        deletableBytes += f.file_size || 0;
      } else if (f.unuploaded) {
        unuploadedCount++;
        unuploadedBytes += f.file_size || 0;
      }
    }
    return {
      totalCount: activeItems.length,
      totalBytes,
      deletableCount,
      deletableBytes,
      unuploadedCount,
      unuploadedBytes,
    };
  }, [activeItems]);

  const unuploadedScopeItems = useMemo(
    () => activeItems.filter((f) => f.unuploaded === true && !f.deletable),
    [activeItems],
  );

  // 當前點開資料夾的勾選狀態
  const allActiveSelected =
    activeItems.length > 0 && activeItems.every((f) => selectedIDs.includes(f.id));
  const selectedExistingItems = activeItems.filter(
    (f) => selectedIDs.includes(f.id) && f.exists,
  );
  const selectedCleanableItems = activeItems.filter(
    (f) => selectedIDs.includes(f.id) && (f.deletable || f.unuploaded === true),
  );

  // 資料夾總覽層的勾選狀態
  const allFoldersSelected =
    folderSummaries.length > 0 &&
    folderSummaries.every((f) => selectedFolders.includes(f.name));
  const selectedFolderExistingItems = useMemo(() => {
    const out: LocalFileRow[] = [];
    for (const name of selectedFolders) {
      for (const f of itemsByFolder.get(name) ?? []) {
        if (f.exists) out.push(f);
      }
    }
    return out;
  }, [selectedFolders, itemsByFolder]);
  const selectedFolderCleanableItems = useMemo(() => {
    const out: LocalFileRow[] = [];
    for (const name of selectedFolders) {
      for (const f of itemsByFolder.get(name) ?? []) {
        if (f.deletable || f.unuploaded === true) out.push(f);
      }
    }
    return out;
  }, [selectedFolders, itemsByFolder]);

  const openFolder = (name: string) => {
    setOpenedFolder(name);
    setSelectedIDs([]);
    setPreview(null);
    setConfirmMode(null);
    setExtraConfirmOpen(false);
  };

  const backToFolders = () => {
    setOpenedFolder(null);
    setSelectedIDs([]);
    setPreview(null);
    setConfirmMode(null);
    setExtraConfirmOpen(false);
  };

  const doPreview = async () => {
    setBusy(true);
    try {
      const res = await api.post<CleanupResult>("/api/local-files/cleanup", {
        folder: openedFolder && openedFolder !== "" ? openedFolder : undefined,
        ids:
          openedFolder === ""
            ? activeItems.map((f) => f.id)
            : undefined,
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
        folder: openedFolder && openedFolder !== "" ? openedFolder : undefined,
        ids: includeUnuploaded
          ? unuploadedScopeItems.map((f) => f.id)
          : openedFolder === ""
            ? activeItems.map((f) => f.id)
            : undefined,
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

  const askDeleteTargets = (targets: LocalFileRow[], customTitle?: string) => {
    const cleanable = targets.filter((f) => f.deletable || f.unuploaded === true);
    if (cleanable.length === 0) {
      notify.info("所選項目目前不可刪除（可能正由進行中任務使用）");
      return;
    }
    setDeleteTitle(customTitle || "");
    setDeleteTargets(cleanable);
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
      setDeleteTitle("");
      setPreview(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const openProcessModal = (targets: LocalFileRow[], folderNames: string[] = []) => {
    const valid = targets.filter((f) => f.exists);
    if (valid.length === 0) {
      notify.error("請至少選擇一個存在於磁碟上的本地檔案或資料夾");
      return;
    }
    const hasFile = valid.some((f) => f.kind !== "dir");
    const hasArchive = valid.some(
      (f) => f.kind !== "dir" && isArchiveFileName(f.file_name),
    );
    const hasUploaded = valid.some((f) => f.upload_status === "uploaded");
    const hasUnuploaded = valid.some((f) => f.upload_status !== "uploaded");

    setProcessTargets(valid);
    setProcessFolders(folderNames);
    // 僅當同時混有已上傳與未上傳檔案時預設勾選僅傳未上傳，避免重複上傳
    setProcOnlyUnuploaded(hasUploaded && hasUnuploaded);
    setProcExtract(hasFile && hasArchive);
    const hasDef = hasDefaultUploadTarget(defaultTarget);
    const canAutoUpload = hasDef || remotes.length > 0;
    setProcUpload(canAutoUpload);
    setProcUploadChoice(
      hasDef ? "default" : remotes.length > 0 ? remotes[0] : "none",
    );
    setProcRemotePath("");
    const guessedFolder =
      folderNames.length === 1 && folderNames[0]
        ? folderNames[0]
        : valid.find((f) => f.folder)?.folder ||
          stripArchiveExt(valid[0].file_name);
    setProcRemoteFolder(guessedFolder);
    setProcKeepLocal(true);
    setProcDeleteArchive(false);
    setProcPw(EMPTY_PASSWORD_PICKER);
    setProcessOpen(true);
  };

  const openFolderProcess = (folderName: string) => {
    const items = itemsByFolder.get(folderName) ?? [];
    openProcessModal(items, [folderName]);
  };

  const effectiveProcessTargets = useMemo(
    () =>
      procOnlyUnuploaded
        ? processTargets.filter((f) => f.upload_status !== "uploaded")
        : processTargets,
    [processTargets, procOnlyUnuploaded],
  );

  const submitLocalProcess = async () => {
    if (effectiveProcessTargets.length === 0) {
      notify.error("目前範圍內沒有需要處理的檔案");
      return;
    }
    if (!procExtract && !procUpload) {
      notify.error("請至少勾選「解壓壓縮包」或「上傳至雲端」其中一項");
      return;
    }
    if (procUpload && procUploadChoice === "none") {
      notify.error("請選擇上傳目標 Remote，或取消勾選上傳");
      return;
    }
    const body: Record<string, unknown> = {
      extract: procExtract,
      auto_upload: procUpload,
      keep_local: procKeepLocal,
      delete_archive_after_extract: procExtract && procDeleteArchive,
      remote_folder: procRemoteFolder.trim(),
    };
    if (processFolders.length > 0) {
      body.folders = processFolders;
      body.only_unuploaded = procOnlyUnuploaded;
    } else {
      body.ids = effectiveProcessTargets.map((f) => f.id);
    }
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
      setSelectedFolders([]);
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
    emptyFallbackLabel: "無可用 Remote（請先於遠端儲存頁配置）",
  });
  const procSubPathMeta = remoteSubPathMeta(procUploadChoice, defaultTarget);
  const procFinalPreview = previewFinalUploadDir(
    procUploadChoice,
    procRemotePath,
    defaultTarget,
    procRemoteFolder,
  );
  const targetsHasRegularFile = effectiveProcessTargets.some((f) => f.kind !== "dir");
  const processHasMixedUpload =
    processTargets.some((f) => f.upload_status === "uploaded") &&
    processTargets.some((f) => f.upload_status !== "uploaded");
  const processUnuploadedCount = processTargets.filter(
    (f) => f.upload_status !== "uploaded",
  ).length;

  const activeFolderHasArchive = activeItems.some(
    (f) => f.exists && f.kind !== "dir" && isArchiveFileName(f.file_name),
  );
  const activeFolderHasExisting = activeItems.some((f) => f.exists);
  const activeFolderHasCleanable = activeItems.some(
    (f) => f.deletable || f.unuploaded === true,
  );

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2">
          {openedFolder !== null ? (
            <>
              <Button size="sm" variant="secondary" onPress={backToFolders}>
                <ArrowLeft className="h-3.5 w-3.5" />
                <span>全部資料夾</span>
              </Button>
              <ChevronRight className="h-4 w-4 text-dim" />
              <div className="flex items-center gap-1.5 text-base font-semibold text-main">
                <FolderOpen className="h-4 w-4 text-soft" />
                <span>{displayFolderName(openedFolder)}</span>
              </div>
              {activeFolderSummary && (
                <StatusChip
                  status={folderStatusLabel(activeFolderSummary).status}
                  label={folderStatusLabel(activeFolderSummary).label}
                />
              )}
            </>
          ) : (
            <h1 className="text-lg font-semibold">本地檔案</h1>
          )}
        </div>
      </div>

      {/* 頂部統計與操作欄 */}
      <Card className="border border-line bg-panel">
        <Card.Content className="p-4 text-sm">
          <div className="flex flex-row flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-4">
              {openedFolder === null && (
                <span>
                  資料夾 <strong>{folderSummaries.length}</strong> 個
                </span>
              )}
              <span>
                檔案 <strong>{scopeStats.totalCount}</strong> 個 /{" "}
                {humanBytes(scopeStats.totalBytes)}
              </span>
              <span className="text-soft">
                已上傳可清理 <strong>{scopeStats.deletableCount}</strong> 個 /{" "}
                {humanBytes(scopeStats.deletableBytes)}
              </span>
              <span className="text-dim">
                未上傳 <strong>{scopeStats.unuploadedCount}</strong> 個 /{" "}
                {humanBytes(scopeStats.unuploadedBytes)}
              </span>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              {openedFolder === null ? (
                <>
                  <Button
                    size="sm"
                    variant="primary"
                    isDisabled={busy || selectedFolderExistingItems.length === 0}
                    onPress={() =>
                      openProcessModal(selectedFolderExistingItems, selectedFolders)
                    }
                  >
                    <Upload className="h-3.5 w-3.5" />
                    <span>
                      上傳已選資料夾
                      {selectedFolders.length > 0 ? ` (${selectedFolders.length})` : ""}
                    </span>
                  </Button>
                  <Button
                    size="sm"
                    variant="danger"
                    isDisabled={busy || selectedFolderCleanableItems.length === 0}
                    onPress={() =>
                      askDeleteTargets(
                        selectedFolderCleanableItems,
                        `確認刪除所選 ${selectedFolders.length} 個資料夾`,
                      )
                    }
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    <span>
                      刪除已選資料夾
                      {selectedFolders.length > 0 ? ` (${selectedFolders.length})` : ""}
                    </span>
                  </Button>
                </>
              ) : (
                <>
                  <Button
                    size="sm"
                    variant="primary"
                    isDisabled={busy || !activeFolderHasExisting}
                    onPress={() => openFolderProcess(openedFolder)}
                  >
                    <Upload className="h-3.5 w-3.5" />
                    <span>
                      {activeFolderHasArchive ? "解壓／上傳整個資料夾" : "上傳整個資料夾"}
                    </span>
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    isDisabled={busy || selectedExistingItems.length === 0}
                    onPress={() => openProcessModal(selectedExistingItems)}
                  >
                    <Archive className="h-3.5 w-3.5" />
                    <span>
                      解壓／上傳已選
                      {selectedExistingItems.length > 0
                        ? ` (${selectedExistingItems.length})`
                        : ""}
                    </span>
                  </Button>
                  <Button
                    size="sm"
                    variant="danger"
                    isDisabled={busy || selectedCleanableItems.length === 0}
                    onPress={() => askDeleteTargets(selectedCleanableItems)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    <span>
                      刪除已選
                      {selectedCleanableItems.length > 0
                        ? ` (${selectedCleanableItems.length})`
                        : ""}
                    </span>
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    isDisabled={busy || !activeFolderHasCleanable}
                    onPress={() =>
                      askDeleteTargets(
                        activeItems,
                        `確認刪除整個資料夾「${displayFolderName(openedFolder)}」`,
                      )
                    }
                  >
                    <Trash2 className="h-3.5 w-3.5 text-red-500" />
                    <span className="text-red-500">刪除整個資料夾</span>
                  </Button>
                </>
              )}

              <Button size="sm" variant="secondary" isDisabled={busy} onPress={() => load()}>
                <RefreshCw className="h-3.5 w-3.5" />
                <span>重新整理</span>
              </Button>
              <Button
                size="sm"
                variant="secondary"
                isDisabled={busy || scopeStats.deletableCount === 0}
                onPress={doPreview}
              >
                預覽可清理檔案
              </Button>
              <Button
                size="sm"
                variant="danger"
                isDisabled={busy || scopeStats.deletableCount === 0}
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
                isDisabled={busy || scopeStats.unuploadedCount === 0}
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
                  {f.folder ? `${f.folder}/` : ""}
                  {f.file_name} · {humanBytes(f.file_size)}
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

      {/* 整批清理已上傳／未上傳確認視窗 */}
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
              即將刪除目前範圍內 <strong>{scopeStats.unuploadedCount}</strong> 個
              <strong className="text-red-500">尚未上傳到雲端</strong>的本地檔案，共{" "}
              {humanBytes(scopeStats.unuploadedBytes)}
              {openedFolder !== null ? `（資料夾：${displayFolderName(openedFolder)}）` : ""}。
            </p>
            <p className="text-xs text-red-500">
              高風險操作：將同步刪除本機檔案與資料庫記錄，這些檔案沒有雲端備份，刪除後將永久遺失且無法復原！
            </p>
            <label className="flex cursor-pointer items-center gap-2 text-sm text-main">
              <Checkbox checked={ack} onCheckedChange={(c) => setAck(c === true)} />
              <span>我了解這些檔案尚未上傳至雲端，刪除後將永久遺失且無法復原</span>
            </label>
          </>
        ) : (
          <>
            <p className="text-sm text-soft">
              即將刪除目前範圍內 <strong>{scopeStats.deletableCount}</strong>{" "}
              個已上傳成功的檔案，共 {humanBytes(scopeStats.deletableBytes)}
              {openedFolder !== null ? `（資料夾：${displayFolderName(openedFolder)}）` : ""}。未上傳的檔案不會被刪除。
            </p>
            <p className="text-xs text-red-500">
              將同步刪除本機檔案與資料庫對應記錄，刪除後無法復原；請先確認雲端檔案完整可存取。
            </p>
            <label className="flex cursor-pointer items-center gap-2 text-sm text-main">
              <Checkbox checked={ack} onCheckedChange={(c) => setAck(c === true)} />
              <span>我已確認這些檔案已上傳完成，並了解刪除後無法復原</span>
            </label>
          </>
        )}
      </Modal>

      <ConfirmDialog
        open={extraConfirmOpen}
        title="最終確認：刪除未上傳檔案"
        description={`確定要永久刪除這 ${scopeStats.unuploadedCount} 個尚未上傳的本地檔案（${humanBytes(scopeStats.unuploadedBytes)}）並同步刪除資料庫記錄嗎？此動作無法復原，雲端亦無備份。`}
        confirmLabel="永久刪除"
        busy={busy}
        onConfirm={() => executeCleanup(true)}
        onClose={() => setExtraConfirmOpen(false)}
      />

      <ConfirmDialog
        open={deleteTargets.length > 0}
        title={
          deleteTitle ||
          (deleteTargets.length === 1
            ? "確認刪除本地檔案"
            : `確認刪除所選 ${deleteTargets.length} 個項目`)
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
          if (!busy) {
            setDeleteTargets([]);
            setDeleteTitle("");
          }
        }}
      />

      {/* 建立本地解壓／上傳任務彈窗 */}
      <Modal
        open={processOpen}
        onClose={() => {
          if (!busy) setProcessOpen(false);
        }}
        title={
          processFolders.length === 1
            ? `上傳／處理資料夾：${displayFolderName(processFolders[0])}`
            : processFolders.length > 1
              ? `批次上傳／處理 ${processFolders.length} 個資料夾`
              : "建立本地解壓／上傳任務"
        }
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
              isDisabled={busy || effectiveProcessTargets.length === 0 || (!procExtract && !procUpload)}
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
            <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
              <span className="font-medium text-main">
                {processFolders.length === 1
                  ? `資料夾「${displayFolderName(processFolders[0])}」· 共 ${effectiveProcessTargets.length} 個檔案`
                  : processFolders.length > 1
                    ? `已選 ${processFolders.length} 個資料夾 · 共 ${effectiveProcessTargets.length} 個檔案`
                    : `已選擇 ${effectiveProcessTargets.length} 個項目`}
              </span>
              <span className="text-dim">
                合計{" "}
                {humanBytes(
                  effectiveProcessTargets.reduce((s, f) => s + (f.file_size || 0), 0),
                )}
              </span>
            </div>
            <ul className="max-h-32 space-y-1 overflow-y-auto text-xs text-soft">
              {effectiveProcessTargets.slice(0, 50).map((f) => (
                <li key={f.id} className="flex items-center justify-between gap-2">
                  <span className="truncate font-mono">
                    {f.kind === "dir" ? "[目錄] " : ""}
                    {f.folder ? `${f.folder}/` : ""}
                    {f.file_name}
                  </span>
                  <span className="shrink-0 text-dim">{humanBytes(f.file_size)}</span>
                </li>
              ))}
              {effectiveProcessTargets.length > 50 && (
                <li className="text-dim">
                  …其餘 {effectiveProcessTargets.length - 50} 個檔案
                </li>
              )}
            </ul>
          </div>

          {processHasMixedUpload && (
            <label className="flex cursor-pointer items-center gap-2 text-xs text-main">
              <Checkbox
                checked={procOnlyUnuploaded}
                onCheckedChange={(c) => setProcOnlyUnuploaded(c === true)}
              />
              <span>僅處理尚未上傳的檔案（{processUnuploadedCount} 個）</span>
            </label>
          )}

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
                  解壓（並確認上傳完成）後刪除原始壓縮包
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
                <Field label="雲端資料夾名">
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
                <span>上傳完成後保留本機檔案</span>
              </label>
            </div>
          )}
        </div>
      </Modal>

      {/* 主表格：資料夾視圖 vs 資料夾內檔案清單 */}
      {openedFolder === null ? (
        <Card className="border border-line bg-panel">
          <Card.Content className="overflow-x-auto p-0">
            <table className="w-full min-w-[780px] table-fixed text-sm">
              <thead className="border-b border-line bg-panel2/60 text-left text-xs text-dim">
                <tr>
                  <th className="w-10 px-3 py-3 text-center">
                    <Checkbox
                      checked={allFoldersSelected}
                      disabled={folderSummaries.length === 0}
                      onCheckedChange={(c) =>
                        setSelectedFolders(
                          c === true ? folderSummaries.map((f) => f.name) : [],
                        )
                      }
                    />
                  </th>
                  <th className="px-3 py-3 font-medium">資料夾</th>
                  <th className="w-24 px-3 py-3 font-medium">檔案數</th>
                  <th className="w-28 px-3 py-3 font-medium">總大小</th>
                  <th className="w-36 px-3 py-3 font-medium">上傳狀態</th>
                  <th className="w-24 px-3 py-3 font-medium">可清理</th>
                  <th className="w-64 px-3 py-3 text-right font-medium">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-line">
                {folderSummaries.map((folderItem) => {
                  const folderFiles = itemsByFolder.get(folderItem.name) ?? [];
                  const hasArchive = folderFiles.some(
                    (f) => f.exists && f.kind !== "dir" && isArchiveFileName(f.file_name),
                  );
                  const canDelete =
                    folderItem.deletable_count > 0 || folderItem.unuploaded_count > 0;
                  const statusMeta = folderStatusLabel(folderItem);
                  return (
                    <tr
                      key={folderItem.name || "__root__"}
                      className="transition-colors hover:bg-panel2/40"
                    >
                      <td className="px-3 py-3 text-center">
                        <Checkbox
                          checked={selectedFolders.includes(folderItem.name)}
                          onCheckedChange={(c) =>
                            setSelectedFolders((prev) =>
                              c === true
                                ? prev.includes(folderItem.name)
                                  ? prev
                                  : [...prev, folderItem.name]
                                : prev.filter((n) => n !== folderItem.name),
                            )
                          }
                        />
                      </td>
                      <td className="px-3 py-3">
                        <button
                          type="button"
                          onClick={() => openFolder(folderItem.name)}
                          className="group flex w-full items-center gap-2 text-left font-medium text-main hover:underline"
                          title={displayFolderName(folderItem.name)}
                        >
                          <Folder className="h-4 w-4 shrink-0 text-soft group-hover:text-main" />
                          <span className="truncate">
                            {displayFolderName(folderItem.name)}
                          </span>
                          <ChevronRight className="h-3.5 w-3.5 shrink-0 text-dim opacity-0 transition-opacity group-hover:opacity-100" />
                        </button>
                      </td>
                      <td className="px-3 py-3 text-soft">{folderItem.total_count} 個</td>
                      <td className="px-3 py-3 text-soft">
                        {humanBytes(folderItem.total_bytes)}
                      </td>
                      <td className="px-3 py-3">
                        <StatusChip status={statusMeta.status} label={statusMeta.label} />
                      </td>
                      <td className="px-3 py-3 text-soft">
                        {folderItem.deletable_count} / {folderItem.total_count}
                      </td>
                      <td className="px-3 py-3 text-right">
                        <div className="inline-flex items-center justify-end gap-1.5">
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={busy}
                            onPress={() => openFolder(folderItem.name)}
                          >
                            開啟
                          </Button>
                          {folderItem.existing_count > 0 && (
                            <Button
                              size="sm"
                              variant="primary"
                              isDisabled={busy}
                              onPress={() => openFolderProcess(folderItem.name)}
                            >
                              <Upload className="h-3.5 w-3.5" />
                              <span>{hasArchive ? "解壓／上傳" : "上傳資料夾"}</span>
                            </Button>
                          )}
                          <Button
                            size="sm"
                            variant="danger"
                            isDisabled={busy || !canDelete}
                            onPress={() =>
                              askDeleteTargets(
                                folderFiles,
                                `確認刪除資料夾「${displayFolderName(folderItem.name)}」`,
                              )
                            }
                          >
                            刪除
                          </Button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
                {folderSummaries.length === 0 && (
                  <tr>
                    <td colSpan={7} className="px-4 py-8 text-center text-dim">
                      尚無本地檔案。
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </Card.Content>
        </Card>
      ) : (
        <Card className="border border-line bg-panel">
          <Card.Content className="overflow-x-auto p-0">
            <table className="w-full min-w-[780px] table-fixed text-sm">
              <thead className="border-b border-line bg-panel2/60 text-left text-xs text-dim">
                <tr>
                  <th className="w-10 px-3 py-3 text-center">
                    <Checkbox
                      checked={allActiveSelected}
                      disabled={activeItems.length === 0}
                      onCheckedChange={(c) =>
                        setSelectedIDs(c === true ? activeItems.map((f) => f.id) : [])
                      }
                    />
                  </th>
                  <th className="px-3 py-3 font-medium">檔案</th>
                  <th className="w-24 px-3 py-3 font-medium">大小</th>
                  <th className="w-24 px-3 py-3 font-medium">上傳狀態</th>
                  <th className="w-16 px-3 py-3 font-medium">可清理</th>
                  <th className="w-44 px-3 py-3 font-medium">備註</th>
                  <th className="w-44 px-3 py-3 text-right font-medium">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-line">
                {activeItems.map((f) => {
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
                            onPress={() => askDeleteTargets([f])}
                          >
                            刪除
                          </Button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
                {activeItems.length === 0 && (
                  <tr>
                    <td colSpan={7} className="px-4 py-8 text-center text-dim">
                      此資料夾目前沒有檔案。
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </Card.Content>
        </Card>
      )}
    </div>
  );
}
