import { useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { api } from "../api";
import { Field, inputClass, primaryBtn } from "../components/Modal";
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
import { CustomSelect } from "../components/ui/select";

// Telegraph（telegra.ph）圖片下載表單：貼頁面連結 → 後端解析頁面內容 →
// 列出圖片張數 → 建立 type=telegraph 任務，由 Worker 以 HTTP 逐張下載。
// 不需要 Telegram 帳號；資料夾名與上傳目標規則和其他任務一致。

interface TelegraphImage {
  url: string;
  file_name: string;
}

interface TelegraphPage {
  path: string;
  url: string;
  title: string;
  author?: string;
  image_count: number;
  images: TelegraphImage[];
  suggested_folder: string;
}

export default function TelegraphDownload({
  onChanged,
  onCreated,
  footerSlot,
}: {
  onChanged: () => void;
  onCreated?: () => void;
  footerSlot?: HTMLElement | null;
}) {
  const [url, setUrl] = useState("");
  const [page, setPage] = useState<TelegraphPage | null>(null);
  const [destName, setDestName] = useState("");
  const [remotes, setRemotes] = useState<string[]>([]);
  // 上傳目標："none"=不上傳、"default"=上傳頁預設位置、其他值=具體 Remote 名
  const [uploadChoice, setUploadChoice] = useState<string>("none");
  const [remotePath, setRemotePath] = useState(""); // 僅具體 Remote 時顯示
  const [hasDefaultTarget, setHasDefaultTarget] = useState(false);
  const [proxies, setProxies] = useState<ExternalProxyEntry[]>([]);
  const [proxyMode, setProxyMode] = useState<ProxyMode>("direct");
  const [proxyID, setProxyID] = useState("");
  const [nodeTarget, setNodeTarget] = useState<NodeTargetValue>(defaultNodeTarget);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch(() => setRemotes([]));
    api
      .get<{
        upload?: { default_remote?: string };
        external?: {
          proxies?: ExternalProxyEntry[];
          proxy?: string;
          mediafire_proxy?: string;
        };
      }>("/api/settings")
      .then((s) => {
        setHasDefaultTarget(!!s.upload?.default_remote);
        const list = parseProxiesFromSettings(s);
        setProxies(list);
        if (list.length > 0) setProxyID(list[0].id);
      })
      .catch(() => {
        setHasDefaultTarget(false);
        setProxies([]);
      });
  }, []);

  const resolve = async () => {
    if (!url.trim()) return;
    setBusy(true);
    setError("");
    setMessage("");
    setPage(null);
    try {
      const p = await api.post<TelegraphPage>("/api/telegraph/resolve", {
        url,
        proxy_mode: proxyMode,
        proxy_id: proxyMode === "direct" ? "" : proxyID,
      });
      setPage(p);
      // 預填資料夾名：每次解析新頁面重設為建議資料夾名
      setDestName(p.suggested_folder);
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const submit = async () => {
    if (!page) return;
    if (!destName.trim()) {
      setError("請填寫保存資料夾名");
      return;
    }
    setBusy(true);
    setError("");
    setMessage("");
    try {
      const config: Record<string, unknown> = {
        dest_name: destName.trim(),
        proxy_mode: proxyMode,
        proxy_id: proxyMode === "direct" ? "" : proxyID,
        ...toNodePayload(nodeTarget),
      };
      if (uploadChoice === "default") {
        // 預設位置：不帶 target_remote / auto_upload，由後端套用
        // 上傳頁保存的預設目標並隱含自動上傳。
      } else if (uploadChoice !== "none") {
        config.target_remote =
          uploadChoice + (remotePath ? ":" + remotePath.replace(/^\/+/, "") : ":");
        config.auto_upload = true;
      } else {
        config.auto_upload = false; // 明確不上傳
      }
      const t = await api.post<{ id: number; total_items: number }>("/api/telegraph/tasks", {
        url: page.url,
        config,
      });
      const parts = [`任務 #${t.id} 已建立（${t.total_items} 張圖片）`];
      if (destName.trim()) parts.push(`本地 files/${destName.trim()}/`);
      if (uploadChoice === "default") parts.push("上傳 預設位置");
      else if (uploadChoice !== "none") parts.push(`上傳 ${uploadChoice}`);
      setMessage(`${parts.join("，")}，調度器將自動執行。`);
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const preview = page ? page.images.slice(0, 8) : [];
  const hidden = page ? Math.max(0, page.image_count - preview.length) : 0;

  return (
    <div className="space-y-4">
      <p className="text-xs leading-relaxed text-dim">
        貼上 Telegraph 頁面連結（如 https://telegra.ph/some-page-11-16），解析後下載該頁面
        <span className="text-soft"> 全部圖片 </span>
        （jpg / png / gif / webp）。不需要 Telegram 帳號。
      </p>

      <Field label="Telegraph 連結" hint="telegra.ph/<頁面> 形式；不含圖片的外部頁面無法使用">
        <div className="flex gap-2">
          <input
            className={inputClass}
            placeholder="https://telegra.ph/..."
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && resolve()}
          />
          <button onClick={resolve} disabled={busy || !url.trim()} className={`${primaryBtn} shrink-0`}>
            {busy ? "解析中…" : "解析"}
          </button>
        </div>
      </Field>

      <ProxyModeField
        value={proxyMode}
        onChange={setProxyMode}
        proxies={proxies}
        proxyID={proxyID}
        onProxyIDChange={setProxyID}
      />

      {error && <p className="text-sm text-red-400">{error}</p>}
      {message && <p className="text-sm text-emerald-400">{message}</p>}

      {page && (
        <div className="space-y-4 rounded-xl border border-line bg-panel2/60 p-4">
          <div className="space-y-1">
            <p className="text-sm text-main">{page.title || page.path}</p>
            <p className="text-xs text-dim">
              共 <span className="text-soft">{page.image_count}</span> 張圖片
              {page.author ? ` · 作者 ${page.author}` : ""} ·{" "}
              <span className="font-mono">{page.path}</span>
            </p>
          </div>

          {page.image_count === 0 ? (
            <p className="text-sm text-amber-400">這個頁面沒有圖片可下載。</p>
          ) : (
            <>
              <div className="space-y-1 rounded-lg border border-line bg-panel p-3">
                {preview.map((img, i) => (
                  <p key={img.url} className="truncate font-mono text-xs text-dim" title={img.url}>
                    {String(i + 1).padStart(3, "0")} · {img.file_name}
                  </p>
                ))}
                {hidden > 0 && <p className="text-xs text-dim2">…另有 {hidden} 張</p>}
              </div>

              <Field
                label="保存資料夾名"
                hint="本機與雲端使用同一個資料夾名；預設取頁面標題，可自行修改"
              >
                <input
                  className={inputClass}
                  value={destName}
                  onChange={(e) => setDestName(e.target.value)}
                  placeholder="如 my-telegraph-page"
                />
              </Field>

              <div className="space-y-2">
                <label className="block text-sm text-soft">上傳</label>
                <CustomSelect
                  className="w-full"
                  value={uploadChoice}
                  onValueChange={setUploadChoice}
                  options={[
                    { value: "none", label: "不上傳（僅下載到本機）" },
                    {
                      value: "default",
                      label: `預設位置（使用上傳頁設定的目標）${!hasDefaultTarget ? "——尚未設定" : ""}`,
                      disabled: !hasDefaultTarget,
                    },
                    ...remotes.map((r) => ({ value: r, label: r })),
                  ]}
                />
                {uploadChoice !== "none" && uploadChoice !== "default" && (
                  <input
                    className={`${inputClass} w-full`}
                    placeholder="遠端路徑（可空；留空 = 傳到該 Remote 根目錄下的資料夾）"
                    value={remotePath}
                    onChange={(e) => setRemotePath(e.target.value)}
                  />
                )}
                {uploadChoice === "default" && !hasDefaultTarget && (
                  <p className="text-xs text-dim2">
                    尚未設定預設上傳目標——請先於「上傳」頁選擇 Remote 並保存。
                  </p>
                )}
                {remotes.length === 0 && (
                  <p className="text-xs text-dim2">（無可用 Remote——請檢查 rclone 配置）</p>
                )}
              </div>

              <NodeTargetField value={nodeTarget} onChange={setNodeTarget} />

              <div className="flex items-center justify-between gap-3 border-t border-line pt-3">
                <span className="text-xs text-dim">
                  將建立 1 個任務，逐張下載 {page.image_count} 張圖片
                  {uploadChoice === "default"
                    ? "，完成後上傳到預設位置"
                    : uploadChoice !== "none"
                      ? `，完成後上傳到 ${uploadChoice}`
                      : ""}
                </span>
                {!footerSlot && (
                  <button
                    onClick={submit}
                    disabled={busy || !destName.trim()}
                    className={`${primaryBtn} shrink-0`}
                  >
                    {busy ? "建立中…" : "建立下載任務"}
                  </button>
                )}
              </div>
            </>
          )}
        </div>
      )}

      {footerSlot &&
        createPortal(
          <button
            type="button"
            onClick={submit}
            disabled={busy || !page || page.image_count === 0 || !destName.trim()}
            className={`${primaryBtn} shrink-0`}
          >
            {busy ? "建立中…" : "建立下載任務"}
          </button>,
          footerSlot,
        )}
    </div>
  );
}
