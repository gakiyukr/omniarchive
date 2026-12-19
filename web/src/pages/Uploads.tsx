import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { ArrowRightLeft, FolderOpen, RefreshCw, RotateCcw, Upload } from "lucide-react";
import { api, humanBytes, UploadRow } from "../api";
import { StatusChip } from "../components/chip";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import Modal, { Field, inputClass, primaryBtn, secondaryBtn } from "../components/Modal";
import RcloneBrowserModal from "../components/RcloneBrowserModal";
import { Table } from "../components/table-lazy";
import { notify } from "../components/toast-provider";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import { statusLabel } from "../lib/labels";
import RcloneConfigEditor from "./RcloneConfigEditor";

// GET /api/settings 的 upload 片段（後端以 settings 表為準回讀）。
interface UploadSettingsView {
  upload?: {
    default_remote?: string;
    default_remote_path?: string;
    default_folder?: string;
  };
}

// 上傳目標設定（存 settings 表，熱生效；任務建立時自動套用）
function UploadTargetSettings({ reloadKey }: { reloadKey: number }) {
  const [remotes, setRemotes] = useState<string[]>([]);
  const [remote, setRemote] = useState("");
  const [path, setPath] = useState("");
  const [folder, setFolder] = useState("");
  const [busy, setBusy] = useState(false);
  const [browserOpen, setBrowserOpen] = useState(false);
  const [transferOpen, setTransferOpen] = useState(false);
  const [transferSrc, setTransferSrc] = useState("");
  const [transferDst, setTransferDst] = useState("");
  const [transferFilter, setTransferFilter] = useState("");
  const [transferBrowseSide, setTransferBrowseSide] = useState<"src" | "dst" | null>(null);

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch((e) => notify.error(e.message));
    api
      .get<UploadSettingsView>("/api/settings")
      .then((s) => {
        setRemote(s.upload?.default_remote ?? "");
        setPath(s.upload?.default_remote_path ?? "");
        setFolder(s.upload?.default_folder ?? "");
      })
      .catch((e) => notify.error(e.message));
  }, [reloadKey]);

  const save = async () => {
    const cleanRemote = remote.trim();
    const cleanPath = path.trim();
    const cleanFolder = folder.trim();
    setBusy(true);
    try {
      const view = await api.put<UploadSettingsView>("/api/settings", {
        "upload.default_remote": cleanRemote,
        "upload.default_remote_path": cleanPath,
        "upload.default_folder": cleanFolder,
      });
      const savedRemote = view.upload?.default_remote ?? "";
      const savedPath = view.upload?.default_remote_path ?? "";
      const savedFolder = view.upload?.default_folder ?? "";
      setRemote(savedRemote);
      setPath(savedPath);
      setFolder(savedFolder);
      if (savedRemote !== cleanRemote || savedPath !== cleanPath || savedFolder !== cleanFolder) {
        notify.error("保存後回讀值不一致，請檢查服務狀態後重試");
        return;
      }
      notify.success("已保存上傳預設目標（新任務建立時自動套用）");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const remoteOptions = [
    { value: "", label: "無預設 Remote（清除）" },
    ...(remote && !remotes.includes(remote)
      ? [{ value: remote, label: `${remote}（已保存，目前不可用）` }]
      : []),
    ...remotes.map((r) => ({ value: r, label: r })),
  ];

  const createTransfer = async () => {
    if (!transferSrc.trim() || !transferDst.trim()) {
      notify.error("請填寫來源與目的 remote:路徑");
      return;
    }
    setBusy(true);
    try {
      const t = await api.post<{ id: number }>("/api/rclone/transfer", {
        source_remote: transferSrc.trim(),
        target_remote: transferDst.trim(),
        filter: transferFilter.trim(),
      });
      notify.success(`跨雲互傳任務 #${t.id} 已排入佇列`);
      setTransferOpen(false);
      setTransferSrc("");
      setTransferDst("");
      setTransferFilter("");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card className="border border-line bg-panel">
      <Card.Header className="flex flex-row flex-wrap items-center justify-between gap-2">
        <div>
          <Card.Title className="text-sm font-medium">上傳目標（預設）</Card.Title>
          <Card.Description className="text-xs text-dim">
            選擇下方已設定的 rclone Remote 作為新任務與補上傳的預設目標；支援可視化瀏覽遠端目錄與跨 Remote 互傳。
          </Card.Description>
        </div>
        <Button
          variant="secondary"
          size="sm"
          onPress={() => setTransferOpen(true)}
        >
          <ArrowRightLeft className="h-3.5 w-3.5" />
          <span>跨雲互傳（rclone copy）</span>
        </Button>
      </Card.Header>
      <Card.Content className="p-4 text-sm">
        <div className="flex flex-row flex-wrap items-center gap-2">
          <CustomSelect
            className="w-48"
            value={remote}
            options={remoteOptions}
            onValueChange={setRemote}
          />
          <Input
            className="w-56"
            placeholder="遠端路徑（如 archive/media）"
            value={path}
            onChange={(e) => setPath(e.target.value)}
          />
          <Button
            variant="secondary"
            size="sm"
            isDisabled={remotes.length === 0}
            onPress={() => setBrowserOpen(true)}
          >
            <FolderOpen className="h-3.5 w-3.5" />
            <span>瀏覽目錄</span>
          </Button>
          <Input
            className="w-56"
            placeholder="資料夾名（選填；留空 = 與本機同名）"
            value={folder}
            onChange={(e) => setFolder(e.target.value)}
          />
          <Button variant="primary" size="sm" isDisabled={busy} onPress={save}>
            {busy ? "保存中…" : "保存"}
          </Button>
        </div>
      </Card.Content>

      {/* 預設目標目錄瀏覽器 */}
      <RcloneBrowserModal
        open={browserOpen}
        onClose={() => setBrowserOpen(false)}
        remotes={remotes}
        initialRemote={remote || remotes[0] || ""}
        initialPath={path}
        title="選擇預設上傳遠端目錄"
        onSelect={(r, p) => {
          setRemote(r);
          setPath(p);
        }}
      />

      {/* 跨 Remote 互傳彈窗 */}
      <Modal
        open={transferOpen}
        onClose={() => setTransferOpen(false)}
        title="Rclone 跨雲互傳（remote → remote）"
        subtitle="直接以 rclone copy 在兩個遠端儲存之間複製檔案，不經 Telegram 也不佔用磁碟空間。"
        footer={
          <>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => setTransferOpen(false)}
            >
              取消
            </button>
            <button
              type="button"
              disabled={busy}
              className={primaryBtn}
              onClick={createTransfer}
            >
              {busy ? "建立中…" : "開始跨雲互傳"}
            </button>
          </>
        }
      >
        <Field label="來源目標（remote:path）">
          <div className="flex gap-2">
            <input
              className={inputClass}
              value={transferSrc}
              onChange={(e) => setTransferSrc(e.target.value)}
              placeholder="例如：cloudA:archive/source"
            />
            <button
              type="button"
              className={`${secondaryBtn} shrink-0 text-xs`}
              onClick={() => setTransferBrowseSide("src")}
            >
              瀏覽
            </button>
          </div>
        </Field>
        <Field label="目的目標（remote:path）">
          <div className="flex gap-2">
            <input
              className={inputClass}
              value={transferDst}
              onChange={(e) => setTransferDst(e.target.value)}
              placeholder="例如：cloudB:backup/target"
            />
            <button
              type="button"
              className={`${secondaryBtn} shrink-0 text-xs`}
              onClick={() => setTransferBrowseSide("dst")}
            >
              瀏覽
            </button>
          </div>
        </Field>
        <Field
          label="檔名正則過濾（選填，對應 rclone --include-from / 正則篩選）"
          hint="留空代表複製來源目錄內全部檔案"
        >
          <input
            className={inputClass}
            value={transferFilter}
            onChange={(e) => setTransferFilter(e.target.value)}
            placeholder={`例如：\\.(mp4|mkv)$`}
          />
        </Field>
      </Modal>

      <RcloneBrowserModal
        open={transferBrowseSide !== null}
        onClose={() => setTransferBrowseSide(null)}
        remotes={remotes}
        title={transferBrowseSide === "src" ? "選擇來源遠端目錄" : "選擇目的遠端目錄"}
        onSelect={(r, p) => {
          const val = `${r}:${p}`;
          if (transferBrowseSide === "src") setTransferSrc(val);
          if (transferBrowseSide === "dst") setTransferDst(val);
        }}
      />
    </Card>
  );
}

// 上傳記錄列表獨立為子元件：讓 3 秒進度輪詢僅重繪記錄表，
// 絕不波及上方的預設目標表單與 rclone 可視化／原始 INI 編輯器。
function UploadRecordsSection() {
  const [rows, setRows] = useState<UploadRow[]>([]);
  const [filter, setFilter] = useState("");
  const [page, setPage] = useState(1);
  const [total, setTotal] = useState(0);
  const pageSize = 50;
  const reqIdRef = useRef(0);

  const load = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    try {
      const data = await api.get<{ items: UploadRow[]; total: number }>(
        `/api/uploads?status=${filter}&page=${page}&page_size=${pageSize}`,
      );
      if (reqId !== reqIdRef.current) return;
      setRows(data.items ?? []);
      setTotal(data.total ?? 0);
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      notify.error(e.message);
    }
  }, [filter, page]);

  const pages = Math.max(1, Math.ceil(total / pageSize));

  const uploadSourceTask = async (sourceTaskID: number) => {
    try {
      const t = await api.post<{ id: number }>(
        `/api/tasks/${sourceTaskID}/upload`,
        {},
      );
      notify.success(
        `上傳任務 #${t.id} 已建立（僅上傳，絕不重新下載），調度器將自動執行。`,
      );
      await load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  useEffect(() => {
    load();
    const timer = setInterval(load, 3000);
    return () => clearInterval(timer);
  }, [load]);

  const retry = async (id: number) => {
    try {
      await api.post(`/api/uploads/${id}/retry`);
      notify.success(`已排入單項上傳重試 #${id}`);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2 pt-2">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="text-base font-semibold">上傳記錄</h2>
          {["", "pending", "uploading", "success", "failed"].map((s) => (
            <Button
              key={s || "all"}
              size="sm"
              variant={filter === s ? "primary" : "secondary"}
              onPress={() => {
                setFilter(s);
                setPage(1);
              }}
            >
              {s ? statusLabel(s) : "全部"}
            </Button>
          ))}
        </div>
        <Button size="sm" variant="secondary" onPress={() => load()}>
          <RefreshCw className="h-3.5 w-3.5" />
          <span>重新整理</span>
        </Button>
      </div>

      <Card className="border border-line bg-panel">
        <Card.Content className="p-0">
          <Table>
            <Table.ScrollContainer className="overflow-x-auto">
              <Table.Content aria-label="上傳記錄" className="min-w-[880px] table-fixed">
                <Table.Header>
                  <Table.Column isRowHeader className="w-16">
                    ID
                  </Table.Column>
                  <Table.Column className="w-20">任務</Table.Column>
                  <Table.Column className="w-28">遠端</Table.Column>
                  <Table.Column>目標</Table.Column>
                  <Table.Column className="w-28">狀態</Table.Column>
                  <Table.Column className="w-36">進度</Table.Column>
                  <Table.Column className="w-24">速度</Table.Column>
                  <Table.Column className="w-36">操作</Table.Column>
                </Table.Header>
                <Table.Body>
                  {rows.map((r) => (
                    <Table.Row key={r.id}>
                      <Table.Cell className="font-mono text-dim">{r.id}</Table.Cell>
                      <Table.Cell className="font-mono text-soft">
                        #{r.task_id}
                      </Table.Cell>
                      <Table.Cell className="truncate">{r.remote_name}</Table.Cell>
                      <Table.Cell className="text-soft">
                        <div className="truncate" title={r.remote_path}>
                          {r.remote_path}
                        </div>
                        {(r.error_code || r.error) && (
                          <div className="mt-0.5 flex min-w-0 items-center gap-1.5 overflow-hidden">
                            {r.error_code && (
                              <ErrorCodeBadge code={r.error_code} compact />
                            )}
                            {r.error && (
                              <span
                                className="min-w-0 flex-1 truncate text-[11px] text-red-500"
                                title={r.error}
                              >
                                {r.error}
                              </span>
                            )}
                          </div>
                        )}
                      </Table.Cell>
                      <Table.Cell>
                        <StatusChip status={r.status} />
                      </Table.Cell>
                      <Table.Cell className="text-xs text-soft">
                        {humanBytes(r.bytes_done)} / {humanBytes(r.bytes_total)}
                      </Table.Cell>
                      <Table.Cell className="text-xs text-soft">
                        {r.speed_bps > 0
                          ? humanBytes(Math.round(r.speed_bps)) + "/s"
                          : "-"}
                      </Table.Cell>
                      <Table.Cell>
                        <div className="flex items-center gap-1.5">
                          {r.status === "failed" && (
                            <Button
                              size="sm"
                              variant="secondary"
                              onPress={() => retry(r.id)}
                            >
                              <RotateCcw className="h-3 w-3" />
                              <span>重試</span>
                            </Button>
                          )}
                          {(r.status === "failed" || r.status === "success") && (
                            <Button
                              size="sm"
                              variant="secondary"
                              onPress={() => uploadSourceTask(r.task_id)}
                            >
                              <Upload className="h-3 w-3" />
                              <span>補上傳</span>
                            </Button>
                          )}
                        </div>
                      </Table.Cell>
                    </Table.Row>
                  ))}
                </Table.Body>
              </Table.Content>
            </Table.ScrollContainer>
          </Table>
          {rows.length === 0 && (
            <p className="py-6 text-center text-sm text-dim">尚無上傳記錄。</p>
          )}
        </Card.Content>
      </Card>

      {pages > 1 && (
        <div className="flex items-center justify-between text-xs text-dim">
          <span>
            共 {total} 筆 · 第 {page}/{pages} 頁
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
    </div>
  );
}

// Uploads 頁：預設目標 + rclone 配置編輯器 + 獨立輪詢的上傳記錄表。
export default function Uploads() {
  const [remotesVersion, setRemotesVersion] = useState(0);
  const bumpRemotes = useCallback(() => setRemotesVersion((v) => v + 1), []);

  return (
    <div className="space-y-4">
      <h1 className="text-lg font-semibold">上傳</h1>
      <UploadTargetSettings reloadKey={remotesVersion} />
      <RcloneConfigEditor onChanged={bumpRemotes} />
      <UploadRecordsSection />
    </div>
  );
}
