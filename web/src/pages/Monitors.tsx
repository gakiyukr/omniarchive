import { useCallback, useEffect, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Pencil, Play, Plus, RefreshCw, Trash2 } from "lucide-react";
import { api, fmtTime, MonitorRow, PasswordRow } from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import Modal from "../components/Modal";
import { Table } from "../components/table-lazy";
import { notify } from "../components/toast-provider";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { CustomSelect } from "../components/ui/select";
import {
  buildUploadChoiceOptions,
  DefaultUploadTarget,
  defaultUploadOptionLabel,
  EMPTY_DEFAULT_UPLOAD_TARGET,
  hasDefaultUploadTarget,
  parseDefaultUploadTarget,
  previewFinalUploadDir,
  remoteSubPathMeta,
  resolveUploadSubmission,
} from "../lib/uploadTarget";

const INTERVAL_PRESETS = [
  { value: "60", label: "每 1 分鐘" },
  { value: "180", label: "每 3 分鐘" },
  { value: "300", label: "每 5 分鐘" },
  { value: "600", label: "每 10 分鐘" },
  { value: "1800", label: "每 30 分鐘" },
  { value: "3600", label: "每 1 小時" },
  { value: "custom", label: "自訂秒數" },
];

const MEDIA_KIND_OPTIONS = [
  { key: "photo", label: "圖片" },
  { key: "video", label: "影片" },
  { key: "document", label: "文件" },
  { key: "archive", label: "壓縮包" },
];

function formatInterval(sec: number): string {
  if (sec >= 3600 && sec % 3600 === 0) return `每 ${sec / 3600} 小時`;
  if (sec >= 60 && sec % 60 === 0) return `每 ${sec / 60} 分鐘`;
  return `每 ${sec} 秒`;
}

export default function MonitorsPage() {
  const [monitors, setMonitors] = useState<MonitorRow[]>([]);
  const [remotes, setRemotes] = useState<string[]>([]);
  const [defaultTarget, setDefaultTarget] = useState<DefaultUploadTarget>(
    EMPTY_DEFAULT_UPLOAD_TARGET,
  );
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [busy, setBusy] = useState(false);

  // 新增／編輯彈窗狀態
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<MonitorRow | null>(null);
  const [target, setTarget] = useState("");
  const [intervalPreset, setIntervalPreset] = useState("300");
  const [customSeconds, setCustomSeconds] = useState("300");
  const [destName, setDestName] = useState("");
  const [uploadChoice, setUploadChoice] = useState("default");
  const [remotePath, setRemotePath] = useState("");
  const [keepLocal, setKeepLocal] = useState(true);
  const [extract, setExtract] = useState(false);
  const [pwMode, setPwMode] = useState<"none" | "vault">("none");
  const [pwIDs, setPwIDs] = useState<number[]>([]);
  const [mediaKinds, setMediaKinds] = useState<string[]>([]);
  const [messageRegex, setMessageRegex] = useState("");
  const [realtime, setRealtime] = useState(false);
  const [startFromLatest, setStartFromLatest] = useState(true);

  const [deleteTarget, setDeleteTarget] = useState<MonitorRow | null>(null);

  const load = useCallback(async () => {
    try {
      const data = await api.get<{ items: MonitorRow[] }>("/api/monitors");
      setMonitors(data.items ?? []);
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
    const timer = setInterval(load, 5000);
    return () => clearInterval(timer);
  }, [load]);

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch(() => setRemotes([]));
    api
      .get<{ upload?: { default_remote?: string; default_remote_path?: string } }>("/api/settings")
      .then((s) => setDefaultTarget(parseDefaultUploadTarget(s)))
      .catch(() => setDefaultTarget(EMPTY_DEFAULT_UPLOAD_TARGET));
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  const openCreate = () => {
    setEditing(null);
    setTarget("");
    setIntervalPreset("300");
    setCustomSeconds("300");
    setDestName("");
    setUploadChoice(hasDefaultUploadTarget(defaultTarget) ? "default" : "none");
    setRemotePath("");
    setKeepLocal(true);
    setExtract(false);
    setPwMode("none");
    setPwIDs([]);
    setMediaKinds([]);
    setMessageRegex("");
    setRealtime(false);
    setStartFromLatest(true);
    setModalOpen(true);
  };

  const openEdit = (m: MonitorRow) => {
    setEditing(m);
    setTarget(m.username ? `@${m.username}` : `${m.peer_type}:${m.peer_id}`);
    const presetMatch = INTERVAL_PRESETS.find(
      (p) => p.value === String(m.interval_seconds),
    );
    setIntervalPreset(presetMatch ? presetMatch.value : "custom");
    setCustomSeconds(String(m.interval_seconds));
    setDestName(m.dest_name);
    if (!m.auto_upload) {
      setUploadChoice("none");
      setRemotePath("");
    } else if (!m.target_remote) {
      setUploadChoice("default");
      setRemotePath("");
    } else {
      const idx = m.target_remote.indexOf(":");
      setUploadChoice(idx >= 0 ? m.target_remote.slice(0, idx) : m.target_remote);
      setRemotePath(idx >= 0 ? m.target_remote.slice(idx + 1) : "");
    }
    setKeepLocal(m.keep_local);
    setExtract(m.extract);
    setPwMode(m.password_mode === "vault" ? "vault" : "none");
    setPwIDs(m.password_ids ?? []);
    setMediaKinds(m.media_kinds ?? []);
    setMessageRegex(m.message_regex ?? "");
    setRealtime(Boolean(m.realtime));
    setModalOpen(true);
  };

  const saveMonitor = async () => {
    const secs =
      intervalPreset === "custom"
        ? Number(customSeconds)
        : Number(intervalPreset);
    if (!Number.isFinite(secs) || secs < 30) {
      notify.error("監聽頻率不可低於 30 秒");
      return;
    }

    const uploadSub = resolveUploadSubmission(uploadChoice, remotePath, defaultTarget);
    const autoUpload = uploadSub.autoUpload;
    const targetRemote = uploadSub.targetRemote ?? "";

    setBusy(true);
    try {
      if (editing) {
        await api.put(`/api/monitors/${editing.id}`, {
          interval_seconds: secs,
          dest_name: destName.trim(),
          target_remote: targetRemote,
          auto_upload: autoUpload,
          keep_local: keepLocal,
          extract,
          password_mode: extract ? pwMode : "none",
          password_ids: extract && pwMode === "vault" ? pwIDs : [],
          media_kinds: mediaKinds,
          message_regex: messageRegex.trim(),
          realtime,
        });
        notify.success("已更新頻道監聽設定");
      } else {
        if (!target.trim()) {
          notify.error("請輸入頻道連結或 @username");
          setBusy(false);
          return;
        }
        await api.post("/api/monitors", {
          target: target.trim(),
          interval_seconds: secs,
          dest_name: destName.trim(),
          target_remote: targetRemote,
          auto_upload: autoUpload,
          keep_local: keepLocal,
          extract,
          password_mode: extract ? pwMode : "none",
          password_ids: extract && pwMode === "vault" ? pwIDs : [],
          media_kinds: mediaKinds,
          message_regex: messageRegex.trim(),
          realtime,
          start_from_latest: startFromLatest,
        });
        notify.success("已新增頻道監聽");
      }
      setModalOpen(false);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const toggleMonitor = async (m: MonitorRow) => {
    setBusy(true);
    try {
      await api.post(`/api/monitors/${m.id}/toggle`, { enabled: !m.enabled });
      notify.info(m.enabled ? `已停用「${m.title || m.username}」` : `已啟用「${m.title || m.username}」`);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const checkNow = async (m: MonitorRow) => {
    setBusy(true);
    try {
      const res = await api.post<{ new_messages: number; task_id?: number }>(
        `/api/monitors/${m.id}/check`,
      );
      if (res.new_messages > 0 && res.task_id) {
        notify.success(
          `發現 ${res.new_messages} 則新媒體，已建立任務 #${res.task_id}`,
        );
      } else {
        notify.info("檢查完成，目前無新媒體更新");
      }
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget) return;
    setBusy(true);
    try {
      await api.del(`/api/monitors/${deleteTarget.id}`);
      notify.info(`已移除監聽「${deleteTarget.title || deleteTarget.username}」`);
      setDeleteTarget(null);
      await load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const enabledCount = monitors.filter((m) => m.enabled).length;

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold">頻道監聽</h1>
          <p className="mt-1 text-xs text-dim">
            定期檢查頻道最新訊息，有新媒體時自動增量下載並上傳至遠端
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="secondary" isDisabled={busy} onPress={() => load()}>
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重新整理</span>
          </Button>
          <Button size="sm" variant="primary" onPress={openCreate}>
            <Plus className="h-3.5 w-3.5" />
            <span>新增監聽</span>
          </Button>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-4 sm:grid-cols-3">
        <Card className="border border-line bg-panel">
          <Card.Content className="p-4">
            <p className="text-xs text-dim">監聽頻道總數</p>
            <p className="mt-1 text-2xl font-semibold">{monitors.length}</p>
          </Card.Content>
        </Card>
        <Card className="border border-line bg-panel">
          <Card.Content className="p-4">
            <p className="text-xs text-dim">啟用中</p>
            <p className="mt-1 text-2xl font-semibold">{enabledCount}</p>
          </Card.Content>
        </Card>
        <Card className="border border-line bg-panel">
          <Card.Content className="p-4">
            <p className="text-xs text-dim">最近異常</p>
            <p className="mt-1 text-2xl font-semibold">
              {monitors.filter((m) => !!m.last_error).length}
            </p>
          </Card.Content>
        </Card>
      </div>

      <Card className="border border-line bg-panel">
        <Card.Content className="p-0">
          <Table>
            <Table.ScrollContainer className="overflow-x-auto">
              <Table.Content aria-label="頻道監聽列表" className="min-w-[980px] table-fixed">
                <Table.Header>
                  <Table.Column isRowHeader className="w-48">
                    頻道
                  </Table.Column>
                  <Table.Column className="w-24">狀態</Table.Column>
                  <Table.Column className="w-24">頻率</Table.Column>
                  <Table.Column className="w-28">游標 ID</Table.Column>
                  <Table.Column className="w-36">保存資料夾</Table.Column>
                  <Table.Column className="w-36">上傳目標</Table.Column>
                  <Table.Column className="w-36">上次檢查</Table.Column>
                  <Table.Column className="w-56">操作</Table.Column>
                </Table.Header>
                <Table.Body>
                  {monitors.map((m) => (
                    <Table.Row key={m.id}>
                      <Table.Cell>
                        <div className="min-w-0">
                          <div className="truncate font-medium text-main" title={m.title}>
                            {m.title || `${m.peer_type}:${m.peer_id}`}
                          </div>
                          <div className="truncate text-xs text-dim">
                            {m.username ? `@${m.username}` : `${m.peer_type}:${m.peer_id}`}
                          </div>
                          {m.last_error && (
                            <div
                              className="truncate text-xs text-red-500"
                              title={m.last_error}
                            >
                              {m.last_error}
                            </div>
                          )}
                        </div>
                      </Table.Cell>
                      <Table.Cell>
                        <StatusChip status={m.enabled ? "enabled" : "disabled"} />
                      </Table.Cell>
                      <Table.Cell className="text-soft">
                        {formatInterval(m.interval_seconds)}
                      </Table.Cell>
                      <Table.Cell className="font-mono text-xs text-soft">
                        #{m.last_message_id}
                        {m.last_task_id > 0 && (
                          <span className="block text-[11px] text-dim">
                            任務 #{m.last_task_id}
                          </span>
                        )}
                      </Table.Cell>
                      <Table.Cell className="truncate text-soft">
                        <span title={m.dest_name}>{m.dest_name}</span>
                      </Table.Cell>
                      <Table.Cell className="truncate text-soft">
                        {!m.auto_upload
                          ? "不上傳"
                          : m.target_remote ||
                            defaultUploadOptionLabel(defaultTarget, "預設目標")}
                      </Table.Cell>
                      <Table.Cell className="text-xs text-dim">
                        {m.last_checked_at ? fmtTime(m.last_checked_at) : "尚未檢查"}
                      </Table.Cell>
                      <Table.Cell>
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={busy}
                            onPress={() => checkNow(m)}
                          >
                            <Play className="h-3 w-3" />
                            <span>立即檢查</span>
                          </Button>
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={busy}
                            onPress={() => openEdit(m)}
                          >
                            <Pencil className="h-3 w-3" />
                            <span>編輯</span>
                          </Button>
                          <Button
                            size="sm"
                            variant="secondary"
                            isDisabled={busy}
                            onPress={() => toggleMonitor(m)}
                          >
                            {m.enabled ? "停用" : "啟用"}
                          </Button>
                          <Button
                            size="sm"
                            variant="danger"
                            isDisabled={busy}
                            onPress={() => setDeleteTarget(m)}
                          >
                            <Trash2 className="h-3 w-3" />
                          </Button>
                        </div>
                      </Table.Cell>
                    </Table.Row>
                  ))}
                </Table.Body>
              </Table.Content>
            </Table.ScrollContainer>
          </Table>
          {monitors.length === 0 && (
            <p className="py-10 text-center text-sm text-dim">
              尚未建立任何頻道監聽，點右上角「新增監聽」開始。
            </p>
          )}
        </Card.Content>
      </Card>

      <Modal
        open={modalOpen}
        onClose={() => !busy && setModalOpen(false)}
        title={editing ? "編輯頻道監聽" : "新增頻道監聽"}
        subtitle="每次檢查到新媒體訊息會自動建立任務進行下載與上傳"
        size="lg"
        footer={
          <>
            <Button
              variant="secondary"
              isDisabled={busy}
              onPress={() => setModalOpen(false)}
            >
              取消
            </Button>
            <Button variant="primary" isDisabled={busy} onPress={saveMonitor}>
              {busy ? "處理中…" : editing ? "保存設定" : "建立監聽"}
            </Button>
          </>
        }
      >
        <div className="space-y-4">
          <div className="space-y-1.5">
            <Label>頻道目標</Label>
            <Input
              value={target}
              disabled={!!editing}
              onChange={(e) => setTarget(e.target.value)}
              placeholder="@channel_name、https://t.me/channel_name 或 channel:123456"
            />
          </div>

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label>檢查頻率</Label>
              <CustomSelect
                className="w-full"
                value={intervalPreset}
                options={INTERVAL_PRESETS}
                onValueChange={setIntervalPreset}
              />
            </div>
            {intervalPreset === "custom" ? (
              <div className="space-y-1.5">
                <Label>自訂間隔（秒，最低 30 秒）</Label>
                <Input
                  type="number"
                  min={30}
                  value={customSeconds}
                  onChange={(e) => setCustomSeconds(e.target.value)}
                />
              </div>
            ) : (
              <div className="space-y-1.5">
                <Label>保存資料夾名</Label>
                <Input
                  value={destName}
                  onChange={(e) => setDestName(e.target.value)}
                  placeholder="留空自動取頻道 username"
                />
              </div>
            )}
          </div>

          {intervalPreset === "custom" && (
            <div className="space-y-1.5">
              <Label>保存資料夾名</Label>
              <Input
                value={destName}
                onChange={(e) => setDestName(e.target.value)}
                placeholder="留空自動取頻道 username"
              />
            </div>
          )}

          <div className="space-y-1.5">
            <Label>自動上傳目標</Label>
            <CustomSelect
              className="w-full"
              value={uploadChoice}
              onValueChange={setUploadChoice}
              options={buildUploadChoiceOptions(remotes, defaultTarget, {
                noneLabel: "不上傳（僅下載到本機）",
                defaultPrefix: "預設位置",
              })}
            />
            {uploadChoice !== "none" && (() => {
              const meta = remoteSubPathMeta(uploadChoice, defaultTarget);
              const finalDir = previewFinalUploadDir(
                uploadChoice,
                remotePath,
                defaultTarget,
                destName,
              );
              return (
                <div className="space-y-1 pt-1">
                  <Label className="text-xs text-dim">{meta.label}</Label>
                  <Input
                    placeholder={meta.placeholder}
                    value={remotePath}
                    onChange={(e) => setRemotePath(e.target.value)}
                  />
                  {finalDir && (
                    <p className="break-all text-xs text-dim">
                      最終上傳目錄：<span className="font-mono text-soft">{finalDir}</span>
                    </p>
                  )}
                </div>
              );
            })()}
          </div>

          <div className="space-y-2">
            <Label>篩選媒體類型（全不勾 = 全部下載）</Label>
            <div className="flex flex-wrap gap-4">
              {MEDIA_KIND_OPTIONS.map((k) => (
                <label
                  key={k.key}
                  className="flex cursor-pointer items-center gap-2 text-xs text-soft"
                >
                  <Checkbox
                    checked={mediaKinds.includes(k.key)}
                    onCheckedChange={(c) =>
                      setMediaKinds((prev) =>
                        c === true
                          ? [...prev, k.key]
                          : prev.filter((x) => x !== k.key),
                      )
                    }
                  />
                  <span>{k.label}</span>
                </label>
              ))}
            </div>
          </div>

          <div className="space-y-2">
            <Label htmlFor="mon-msg-regex">正文正則過濾（選填）</Label>
            <Input
              id="mon-msg-regex"
              placeholder="例如：#收藏|1080p（留空代表不過濾正文）"
              value={messageRegex}
              onChange={(e) => setMessageRegex(e.target.value)}
            />
          </div>

          <div className="space-y-2 border-t border-line pt-3">
            <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
              <Checkbox
                checked={realtime}
                onCheckedChange={(c) => setRealtime(c === true)}
              />
              <span>啟用即時 MTProto 推送監聽（收到新媒體後 5 秒防抖立即歸檔，仍保留定時輪詢雙保險）</span>
            </label>
            <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
              <Checkbox
                checked={keepLocal}
                onCheckedChange={(c) => setKeepLocal(c === true)}
              />
              <span>上傳完成後保留本機檔案（建議開啟，確認無誤後再到「本地檔案」清理）</span>
            </label>
            <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
              <Checkbox
                checked={extract}
                onCheckedChange={(c) => setExtract(c === true)}
              />
              <span>自動解壓壓縮包（按 Magic Bytes 驗證）</span>
            </label>
            {!editing && (
              <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                <Checkbox
                  checked={startFromLatest}
                  onCheckedChange={(c) => setStartFromLatest(c === true)}
                />
                <span>從最新訊息開始監聽（僅下載建立後的新更新，不回溯歷史）</span>
              </label>
            )}
          </div>

          {extract && (
            <div className="space-y-2 rounded-lg border border-line bg-panel2/40 p-3">
              <Label>解壓密碼</Label>
              <CustomSelect
                className="w-full"
                value={pwMode}
                onValueChange={(v) => setPwMode(v === "vault" ? "vault" : "none")}
                options={[
                  { value: "none", label: "不使用密碼" },
                  { value: "vault", label: "從密碼庫選擇" },
                ]}
              />
              {pwMode === "vault" && passwords.length > 0 && (
                <div className="space-y-1.5 pt-1">
                  {passwords.map((p) => (
                    <label
                      key={p.id}
                      className="flex cursor-pointer items-center gap-2 text-xs text-soft"
                    >
                      <Checkbox
                        checked={pwIDs.includes(p.id)}
                        onCheckedChange={(c) =>
                          setPwIDs((prev) =>
                            c === true
                              ? [...prev, p.id]
                              : prev.filter((x) => x !== p.id),
                          )
                        }
                      />
                      <span className="font-medium text-main">{p.label}</span>
                      {p.password && (
                        <code className="rounded bg-panel2 px-1.5 py-0.5 font-mono text-[11px] text-main">
                          {p.password}
                        </code>
                      )}
                    </label>
                  ))}
                </div>
              )}
            </div>
          )}
        </div>
      </Modal>

      <ConfirmDialog
        open={deleteTarget !== null}
        title="移除頻道監聽"
        description={`確定要移除「${deleteTarget?.title || deleteTarget?.username || ""}」的監聽嗎？已建立的下載任務與檔案不會被刪除。`}
        confirmLabel="確認移除"
        busy={busy}
        onConfirm={confirmDelete}
        onClose={() => setDeleteTarget(null)}
      />
    </div>
  );
}
