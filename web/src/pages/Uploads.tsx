import { useCallback, useEffect, useState } from "react";
import { Button } from "@heroui/react/button";
import { Card } from "@heroui/react/card";
import { RefreshCw, RotateCcw, Upload } from "lucide-react";
import { api, humanBytes, UploadRow } from "../api";
import { StatusChip } from "../components/chip";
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
    setBusy(true);
    try {
      const view = await api.put<UploadSettingsView>("/api/settings", {
        "upload.default_remote": remote,
        "upload.default_remote_path": path,
        "upload.default_folder": folder,
      });
      const savedRemote = view.upload?.default_remote ?? "";
      const savedPath = view.upload?.default_remote_path ?? "";
      const savedFolder = view.upload?.default_folder ?? "";
      if (savedRemote !== remote || savedPath !== path || savedFolder !== folder) {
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

  return (
    <Card className="border border-line bg-panel">
      <Card.Header>
        <Card.Title className="text-sm font-medium">上傳目標（預設）</Card.Title>
        <Card.Description className="text-xs text-dim">
          選擇下方已設定的 rclone Remote 作為新任務與補上傳的預設目標；上傳時會建立與本機下載資料夾同名的目錄，不另加任務號層級。
        </Card.Description>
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
    </Card>
  );
}

// Uploads 頁：上傳記錄、速度、重試（架構 §9.1）。
export default function Uploads() {
  const [rows, setRows] = useState<UploadRow[]>([]);
  const [filter, setFilter] = useState("");
  const [page, setPage] = useState(1);
  const [total, setTotal] = useState(0);
  const [remotesVersion, setRemotesVersion] = useState(0);
  const pageSize = 50;

  const load = useCallback(async () => {
    try {
      const data = await api.get<{ items: UploadRow[]; total: number }>(
        `/api/uploads?status=${filter}&page=${page}&page_size=${pageSize}`,
      );
      setRows(data.items ?? []);
      setTotal(data.total ?? 0);
    } catch (e: any) {
      notify.error(e.message);
    }
  }, [filter, page]);

  useEffect(() => {
    setPage(1);
  }, [filter]);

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
      <h1 className="text-lg font-semibold">上傳</h1>
      <UploadTargetSettings reloadKey={remotesVersion} />
      <RcloneConfigEditor onChanged={() => setRemotesVersion((v) => v + 1)} />

      <div className="flex flex-wrap items-center justify-between gap-2 pt-2">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="text-base font-semibold">上傳記錄</h2>
          {["", "pending", "uploading", "success", "failed"].map((s) => (
            <Button
              key={s || "all"}
              size="sm"
              variant={filter === s ? "primary" : "secondary"}
              onPress={() => setFilter(s)}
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
                      <Table.Cell className="truncate text-soft">
                        <span title={r.remote_path}>{r.remote_path}</span>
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
