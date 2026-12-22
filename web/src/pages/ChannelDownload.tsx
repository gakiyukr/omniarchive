import { useEffect, useMemo, useRef, useState } from "react";
import { Download, Radar } from "lucide-react";
import { api, PasswordRow } from "../api";
import {
  buildPasswordPayload,
  EMPTY_PASSWORD_PICKER,
  ExtractPasswordPicker,
  PasswordPickerValue,
} from "../components/ExtractPasswordPicker";
import { Field } from "../components/Modal";
import {
  defaultNodeTarget,
  NodeTargetField,
  NodeTargetValue,
  toNodePayload,
} from "../components/NodeTargetField";
import {
  ExternalProxyEntry,
  parseProxiesFromSettings,
  ProxyMode,
  ProxyModeField,
} from "../components/ProxyModeField";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import {
  buildUploadChoiceOptions,
  DefaultUploadTarget,
  EMPTY_DEFAULT_UPLOAD_TARGET,
  hasDefaultUploadTarget,
  parseDefaultUploadTarget,
  resolveUploadSubmission,
} from "../lib/uploadTarget";

// 後端回報的掃描狀態（與 internal/server/channel_scans.go 的 channelScanView 對應）。
interface ChannelScanView {
  id: string;
  status: "running" | "completed" | "failed" | "cancelled";
  peer_title?: string;
  scanned: number;
  collected: number;
  truncated?: boolean;
  reached_start?: boolean;
  error?: string;
}

type EndpointMode = "since" | "until_id" | "all";

const MEDIA_TYPE_OPTIONS = [
  { key: "photo", label: "圖片" },
  { key: "video", label: "影片" },
  { key: "animation", label: "動圖（GIF）" },
  { key: "video_note", label: "圓形影片" },
];

// 「頻道歷史」頁籤：從頻道最新往舊掃描到指定終點，再以結果建立下載任務。
// 掃描是背景工作（可能數分鐘），這裡只輪詢進度，不阻塞 HTTP 請求。
export default function ChannelDownload({ onCreated }: { onCreated: (msg: string) => void }) {
  const [peer, setPeer] = useState("");
  const [endpointMode, setEndpointMode] = useState<EndpointMode>("since");
  const [sinceDate, setSinceDate] = useState("");
  const [untilID, setUntilID] = useState("");
  const [mediaTypes, setMediaTypes] = useState<string[]>(
    MEDIA_TYPE_OPTIONS.map((t) => t.key),
  );
  const [maxItems, setMaxItems] = useState("10000");

  const [scan, setScan] = useState<ChannelScanView | null>(null);
  const [scanning, setScanning] = useState(false);
  const [error, setError] = useState("");

  // 任務參數（掃描完成後使用）
  const [destName, setDestName] = useState("");
  const [extract, setExtract] = useState(false);
  const [pwPicker, setPwPicker] = useState<PasswordPickerValue>(EMPTY_PASSWORD_PICKER);
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [remotes, setRemotes] = useState<string[]>([]);
  const [uploadChoice, setUploadChoice] = useState("none");
  const [remotePath, setRemotePath] = useState("");
  const [defaultTarget, setDefaultTarget] = useState<DefaultUploadTarget>(
    EMPTY_DEFAULT_UPLOAD_TARGET,
  );
  const [proxyMode, setProxyMode] = useState<ProxyMode>("direct");
  const [proxies, setProxies] = useState<ExternalProxyEntry[]>([]);
  const [proxyID, setProxyID] = useState("");
  const [nodeTarget, setNodeTarget] = useState<NodeTargetValue>(defaultNodeTarget());
  const [creating, setCreating] = useState(false);
  const pollRef = useRef<number | null>(null);

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch(() => setRemotes([]));
    api
      .get<{
        upload?: { default_remote?: string; default_remote_path?: string };
        external?: {
          proxies?: ExternalProxyEntry[];
          proxy?: string;
          mediafire_proxy?: string;
        };
      }>("/api/settings")
      .then((s) => {
        const def = parseDefaultUploadTarget(s);
        setDefaultTarget(def);
        if (hasDefaultUploadTarget(def)) setUploadChoice("default");
        const list = parseProxiesFromSettings(s);
        setProxies(list);
        if (list.length > 0) {
          setProxyID(list[0].id);
          setProxyMode("resolve_only");
        }
      })
      .catch(() => setProxies([]));
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  // 停止輪詢
  const stopPolling = () => {
    if (pollRef.current !== null) {
      window.clearInterval(pollRef.current);
      pollRef.current = null;
    }
  };
  useEffect(() => stopPolling, []);

  const startScan = async () => {
    setError("");
    setScan(null);
    if (!peer.trim()) {
      setError("請輸入頻道連結、@username 或 channel:<id>");
      return;
    }
    if (endpointMode === "since" && !sinceDate) {
      setError("請選擇掃描終點日期");
      return;
    }
    if (endpointMode === "until_id") {
      const id = Number(untilID);
      if (!Number.isFinite(id) || id <= 0) {
        setError("請輸入有效的訊息 ID");
        return;
      }
    }
    if (mediaTypes.length === 0) {
      setError("請至少勾選一種媒體類型");
      return;
    }
    const limit = Number(maxItems);
    const body: Record<string, unknown> = {
      peer: peer.trim(),
      types: mediaTypes,
      max_items: Number.isFinite(limit) && limit > 0 ? Math.floor(limit) : 0,
    };
    if (endpointMode === "since") body.since = sinceDate;
    if (endpointMode === "until_id") body.until_id = Math.floor(Number(untilID));
    if (endpointMode === "all") body.all = true;

    setScanning(true);
    try {
      const res = await api.post<{ id: string }>("/api/channel-scans", body);
      const id = res.id;
      setScan({ id, status: "running", scanned: 0, collected: 0 });
      stopPolling();
      pollRef.current = window.setInterval(async () => {
        try {
          const st = await api.get<ChannelScanView>(
            `/api/channel-scans/${encodeURIComponent(id)}`,
          );
          setScan(st);
          if (st.status !== "running") {
            stopPolling();
            setScanning(false);
            if (st.status === "completed") {
              notify.success(
                st.collected > 0
                  ? `掃描完成：找到 ${st.collected} 則媒體（共檢視 ${st.scanned} 則）`
                  : "掃描完成，但沒有符合條件的媒體",
              );
              if (st.peer_title) setDestName((cur) => cur || st.peer_title || "");
            } else if (st.status === "failed") {
              notify.error(`掃描失敗：${st.error || "未知錯誤"}`);
            }
          }
        } catch {
          stopPolling();
          setScanning(false);
        }
      }, 1500);
    } catch (e: any) {
      setScanning(false);
      setError(e.message || "啟動掃描失敗");
    }
  };

  const cancelScan = async () => {
    if (!scan) return;
    try {
      await api.post(`/api/channel-scans/${encodeURIComponent(scan.id)}/cancel`);
    } catch (e: any) {
      notify.error(e.message || "取消掃描失敗");
    }
  };

  const createTask = async () => {
    if (!scan || scan.status !== "completed" || scan.collected === 0) return;
    const uploadSub = resolveUploadSubmission(uploadChoice, remotePath, defaultTarget);
    if (uploadSub.autoUpload && !destName.trim()) {
      setError("自動上傳需要填寫資料夾名");
      return;
    }
    const body: Record<string, unknown> = {
      dest_name: destName.trim(),
      extract,
      proxy_mode: proxyMode,
      proxy_id: proxyMode === "direct" ? "" : proxyID,
      ...toNodePayload(nodeTarget),
    };
    if (!uploadSub.autoUpload) {
      body.auto_upload = false;
      body.keep_local = true;
    } else if (uploadSub.targetRemote) {
      body.auto_upload = true;
      body.target_remote = uploadSub.targetRemote;
    }
    if (extract) {
      const pw = buildPasswordPayload(pwPicker);
      if (pw.password_mode) body.password_mode = pw.password_mode;
      if (pw.password_ids.length > 0) body.password_ids = pw.password_ids;
      if (pw.manual_passwords.length > 0) body.manual_passwords = pw.manual_passwords;
      if (pw.save_to_vault) {
        body.save_to_vault = true;
        if (pw.save_label) body.save_label = pw.save_label;
      }
    }
    setCreating(true);
    setError("");
    try {
      const res = await api.post<{ task_id: number; items: number }>(
        `/api/channel-scans/${encodeURIComponent(scan.id)}/task`,
        body,
      );
      onCreated(`頻道歷史任務 #${res.task_id} 已建立：${res.items} 個項目。`);
      setScan(null);
    } catch (e: any) {
      setError(e.message || "建立任務失敗");
    } finally {
      setCreating(false);
    }
  };

  const uploadOptions = useMemo(
    () =>
      buildUploadChoiceOptions(remotes, defaultTarget, {
        noneLabel: "不上傳（僅保存本機）",
        defaultPrefix: "自動上傳至預設目標",
        showDefaultWhenEmpty: false,
      }),
    [remotes, defaultTarget],
  );

  const toggleType = (key: string) => {
    setMediaTypes((cur) =>
      cur.includes(key) ? cur.filter((k) => k !== key) : [...cur, key],
    );
  };

  return (
    <div className="space-y-5">
      <div className="rounded-xl border border-line bg-panel2/40 px-4 py-3 text-xs leading-relaxed text-soft">
        從頻道最新一則往舊掃描，收集圖片與視頻，直到指定終點後建立下載任務。
        必須指定終點；大頻道建議縮小日期範圍，避免 Telegram 限流。此功能只掃頻道主體，不含評論區。
      </div>

      <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
        <div className="md:col-span-2">
          <Field label="頻道">
            <Input
              value={peer}
              onChange={(e) => setPeer(e.target.value)}
              placeholder="@username、t.me/<頻道>、t.me/c/<id> 或 channel:<id>"
            />
          </Field>
        </div>

        <Field label="掃描終點">
          <CustomSelect
            value={endpointMode}
            onValueChange={(v) => setEndpointMode(v as EndpointMode)}
            options={[
              { value: "since", label: "掃到指定日期（含當天）" },
              { value: "until_id", label: "掃到指定訊息 ID（含）" },
              { value: "all", label: "一直掃到最早一則" },
            ]}
          />
        </Field>

        {endpointMode === "since" && (
          <Field label="終點日期（UTC）">
            <Input type="date" value={sinceDate} onChange={(e) => setSinceDate(e.target.value)} />
          </Field>
        )}
        {endpointMode === "until_id" && (
          <Field label="終點訊息 ID">
            <Input
              type="number"
              value={untilID}
              onChange={(e) => setUntilID(e.target.value)}
              placeholder="例如 12345"
            />
          </Field>
        )}
        {endpointMode === "all" && (
          <Field label="終點">
            <p className="text-xs text-dim">將一路掃描到頻道最早一則；大頻道請留意限流。</p>
          </Field>
        )}

        <Field label="收集上限">
          <Input
            type="number"
            value={maxItems}
            onChange={(e) => setMaxItems(e.target.value)}
            placeholder="預設 10000"
          />
        </Field>

        <div className="md:col-span-2">
          <Field label="媒體類型">
            <div className="flex flex-wrap gap-4 pt-1">
              {MEDIA_TYPE_OPTIONS.map((t) => (
                <label key={t.key} className="flex items-center gap-2 text-xs text-soft">
                  <Checkbox
                    checked={mediaTypes.includes(t.key)}
                    onCheckedChange={() => toggleType(t.key)}
                  />
                  {t.label}
                </label>
              ))}
            </div>
          </Field>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="secondary" isDisabled={scanning} onPress={startScan}>
          <Radar className="h-3.5 w-3.5" />
          <span>{scanning ? "掃描中…" : "開始掃描"}</span>
        </Button>
        {scanning && (
          <Button size="sm" variant="secondary" onPress={cancelScan}>
            取消掃描
          </Button>
        )}
        {scan && (
          <span className="text-xs text-soft">
            {scan.status === "running"
              ? `已檢視 ${scan.scanned} 則，收集 ${scan.collected} 則媒體`
              : scan.status === "completed"
                ? `完成：${scan.peer_title || "頻道"} · 檢視 ${scan.scanned} 則 · 收集 ${scan.collected} 則`
                : scan.status === "cancelled"
                  ? "掃描已取消"
                  : `掃描失敗：${scan.error || "未知錯誤"}`}
          </span>
        )}
      </div>

      {scan?.status === "completed" && scan.truncated && (
        <p className="text-xs text-amber-600 dark:text-amber-400">
          已達收集上限，較舊的媒體未包含；如需更早內容請縮小日期範圍後再掃描一次。
        </p>
      )}
      {error && <p className="text-xs text-red-500">{error}</p>}

      {scan?.status === "completed" && scan.collected > 0 && (
        <div className="space-y-5 rounded-xl border border-line p-4">
          <p className="text-xs font-semibold text-main">建立下載任務</p>
          <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
            <Field label="資料夾名（本機與雲端同名）">
              <Input
                value={destName}
                onChange={(e) => setDestName(e.target.value)}
                placeholder="留空則落在 downloads/<任務號>/"
              />
            </Field>
            <Field label="上傳目標">
              <CustomSelect
                value={uploadChoice}
                onValueChange={setUploadChoice}
                options={uploadOptions}
              />
            </Field>
            {uploadChoice !== "none" && (
              <div className="md:col-span-2">
                <Field label="遠端子路徑（選填）">
                  <Input
                    value={remotePath}
                    onChange={(e) => setRemotePath(e.target.value)}
                    placeholder="例如 archive/2026"
                  />
                </Field>
              </div>
            )}
          </div>

          <ProxyModeField
            value={proxyMode}
            onChange={setProxyMode}
            proxies={proxies}
            proxyID={proxyID}
            onProxyIDChange={setProxyID}
          />
          <NodeTargetField value={nodeTarget} onChange={setNodeTarget} />

          <label className="flex items-center gap-2 text-xs text-soft">
            <Checkbox checked={extract} onCheckedChange={(c) => setExtract(c === true)} />
            下載後解壓壓縮包
          </label>
          {extract && (
            <ExtractPasswordPicker
              value={pwPicker}
              onChange={setPwPicker}
              passwords={passwords}
            />
          )}

          <div className="flex justify-end">
            <Button
              variant="primary"
              size="sm"
              isDisabled={creating}
              onPress={createTask}
            >
              <Download className="h-3.5 w-3.5" />
              <span>{creating ? "建立中…" : `建立任務（${scan.collected} 項）`}</span>
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
