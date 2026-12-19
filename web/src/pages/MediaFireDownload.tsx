import { useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { Download, FolderSearch } from "lucide-react";
import { api, humanBytes, PasswordRow } from "../api";
import { Field } from "../components/Modal";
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
import { Textarea } from "../components/ui/textarea";
import { navigatePath } from "../lib/router";

interface MediaFireFile {
  quick_key: string;
  file_name: string;
  size: number;
  page_url: string;
  sub_path?: string;
}

interface MediaFireResolveResult {
  kind: string;
  title: string;
  suggested_folder: string;
  total_size: number;
  items: MediaFireFile[];
}

export default function MediaFireDownload({
  onCreated,
  footerSlot,
}: {
  onCreated: () => void;
  footerSlot?: HTMLElement | null;
}) {
  const [urlsText, setUrlsText] = useState("");
  const [resolved, setResolved] = useState<MediaFireResolveResult | null>(null);
  const [selectedKeys, setSelectedKeys] = useState<string[]>([]);
  const [destName, setDestName] = useState("");
  const [remotes, setRemotes] = useState<string[]>([]);
  const [hasDefaultTarget, setHasDefaultTarget] = useState(false);
  const [uploadChoice, setUploadChoice] = useState<string>("default");
  const [remotePath, setRemotePath] = useState("");
  const [keepLocal, setKeepLocal] = useState(false);
  const [extract, setExtract] = useState(false);
  const [proxies, setProxies] = useState<ExternalProxyEntry[]>([]);
  const [proxyMode, setProxyMode] = useState<ProxyMode>("direct");
  const [proxyID, setProxyID] = useState("");
  const [pwMode, setPwMode] = useState<"none" | "vault">("none");
  const [pwIDs, setPwIDs] = useState<number[]>([]);
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [resolving, setResolving] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // 本次任務的 MediaFire 下載引擎與 Chrome 下載方式（初始從設定頁帶入預設值，可逐任務獨立調整）
  const [engine, setEngine] = useState("chrome");
  const [chromeMode, setChromeMode] = useState("browser");

  const handleProxyModeChange = (next: ProxyMode) => {
    setProxyMode(next);
    // 選「僅解析走代理，下載轉直連」時自動切為取直鏈後 HTTP 下載，使省代理流量自然生效
    if (next === "resolve_only") {
      setChromeMode("hybrid");
    }
  };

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
          mediafire_engine?: string;
          mediafire_chrome_mode?: string;
        };
      }>("/api/settings")
      .then((s) => {
        const hasDef = !!s.upload?.default_remote;
        setHasDefaultTarget(hasDef);
        if (!hasDef) setUploadChoice("none");
        setEngine(s.external?.mediafire_engine || "chrome");
        const list = parseProxiesFromSettings(s);
        setProxies(list);
        if (list.length > 0) {
          setProxyID(list[0].id);
          setProxyMode("resolve_only");
          setChromeMode("hybrid");
        } else {
          setChromeMode(s.external?.mediafire_chrome_mode || "browser");
        }
      })
      .catch(() => {
        setHasDefaultTarget(false);
        setUploadChoice("none");
        setProxies([]);
      });
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  const resolve = async () => {
    const raw = urlsText.trim();
    if (!raw) {
      notify.error("請輸入 MediaFire 檔案或資料夾連結");
      return;
    }
    setResolving(true);
    setError("");
    setResolved(null);
    try {
      const res = await api.post<MediaFireResolveResult>("/api/mediafire/resolve", {
        url: raw,
        proxy_mode: proxyMode,
        proxy_id: proxyMode === "direct" ? "" : proxyID,
        engine,
      });
      const items = res.items ?? [];
      setResolved({ ...res, items });
      setSelectedKeys(items.map((it) => it.quick_key || it.page_url));
      setDestName((cur) => cur.trim() || res.suggested_folder || "mediafire");
      const hasArchive = items.some((it) => /\.(zip|7z|rar|tar|gz|xz)$/i.test(it.file_name));
      if (hasArchive) {
        setExtract(true);
      }
      notify.success(`解析成功：共找到 ${items.length} 個檔案`);
    } catch (e: any) {
      setError(e.message || "解析 MediaFire 連結失敗");
    } finally {
      setResolving(false);
    }
  };

  const toggleItem = (key: string, checked: boolean) => {
    setSelectedKeys((prev) =>
      checked ? (prev.includes(key) ? prev : [...prev, key]) : prev.filter((k) => k !== key),
    );
  };

  const submit = async () => {
    const cleanDest = destName.trim();
    if (!cleanDest) {
      notify.error("請填寫保存資料夾名");
      return;
    }

    let payloadURLs: { url: string; file_name: string }[] = [];
    if (resolved) {
      const picked = resolved.items.filter((it) =>
        selectedKeys.includes(it.quick_key || it.page_url),
      );
      if (picked.length === 0) {
        notify.error("請至少勾選一個要下載的檔案");
        return;
      }
      payloadURLs = picked.map((it) => ({
        url: it.page_url,
        file_name: it.file_name,
      }));
    } else {
      const lines = urlsText
        .split(/\r?\n/)
        .map((s) => s.trim())
        .filter(Boolean);
      if (lines.length === 0) {
        notify.error("請輸入 MediaFire 連結");
        return;
      }
      payloadURLs = lines.map((u) => ({ url: u, file_name: "" }));
    }

    const body: Record<string, unknown> = {
      type: "mediafire",
      title: resolved ? `MediaFire: ${resolved.title}` : `MediaFire: ${cleanDest}`,
      dest_name: cleanDest,
      urls: payloadURLs,
      keep_local: keepLocal,
      extract,
      proxy_mode: proxyMode,
      proxy_id: proxyMode === "direct" ? "" : proxyID,
      mediafire_engine: engine,
      ...(engine !== "http" ? { mediafire_chrome_mode: chromeMode } : {}),
    };

    if (uploadChoice === "none") {
      body.auto_upload = false;
      body.keep_local = true;
    } else if (uploadChoice !== "default") {
      body.auto_upload = true;
      body.target_remote =
        uploadChoice + (remotePath ? ":" + remotePath.replace(/^\/+/, "") : ":");
    }
    if (extract && pwMode === "vault" && pwIDs.length > 0) {
      body.password_mode = "vault";
      body.password_ids = pwIDs;
    }

    setBusy(true);
    setError("");
    try {
      await api.post("/api/external/tasks", body);
      notify.success("MediaFire 下載任務已建立");
      onCreated();
    } catch (e: any) {
      setError(e.message || "建立 MediaFire 任務失敗");
    } finally {
      setBusy(false);
    }
  };

  const uploadOptions = [
    { value: "none", label: "不上傳（僅保存本機）" },
    ...(hasDefaultTarget ? [{ value: "default", label: "自動上傳至預設目標" }] : []),
    ...remotes.map((r) => ({ value: r, label: `上傳至 ${r}:` })),
  ];

  const allSelected =
    resolved !== null &&
    resolved.items.length > 0 &&
    selectedKeys.length === resolved.items.length;

  return (
    <div className="space-y-4 text-sm">
      <p className="text-xs leading-relaxed text-dim">
        支援 MediaFire 單檔（<code className="rounded bg-panel2 px-1">/file/...</code>）、資料夾（
        <code className="rounded bg-panel2 px-1">/folder/...</code>）以及瀏覽器取得的{" "}
        <code className="rounded bg-panel2 px-1">download*.mediafire.com</code>{" "}
        直鏈；本次任務的下載引擎、下載方式與出口代理皆可直接於下方獨立選擇。
      </p>

      <Field
        label="MediaFire 分享連結（支援單檔、資料夾或多行混合）"
        hint="先點「解析連結」預覽展開的檔案清單，或直接填資料夾名建立任務"
      >
        <Textarea
          rows={3}
          className="font-mono text-xs"
          value={urlsText}
          onChange={(e) => {
            setUrlsText(e.target.value);
            if (resolved) setResolved(null);
          }}
          placeholder={"https://www.mediafire.com/file/xxxxxxxxxxxxxxx/archive.7z/file\nhttps://www.mediafire.com/folder/xxxxxxxxxxxxx/my_folder"}
        />
      </Field>

      <ProxyModeField
        value={proxyMode}
        onChange={handleProxyModeChange}
        proxies={proxies}
        proxyID={proxyID}
        onProxyIDChange={setProxyID}
      />

      <div className="space-y-1.5">
        <div className={`grid gap-3 ${engine !== "http" ? "sm:grid-cols-2" : ""}`}>
          <div className="min-w-0 space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <label className="text-xs font-medium text-main">本次下載引擎</label>
              <button
                type="button"
                className="text-[11px] text-dim hover:text-main hover:underline"
                onClick={() => navigatePath("/settings/mediafire")}
              >
                設定 Chrome
              </button>
            </div>
            <CustomSelect
              value={engine}
              onValueChange={setEngine}
              options={[
                { value: "chrome", label: "Chrome 瀏覽器" },
                { value: "auto", label: "自動（HTTP 失敗切 Chrome）" },
                { value: "http", label: "僅 HTTP（不用瀏覽器）" },
              ]}
            />
          </div>

          {engine !== "http" && (
            <div className="min-w-0 space-y-1.5">
              <label className="block text-xs font-medium text-main">Chrome 下載方式</label>
              <CustomSelect
                value={chromeMode}
                onValueChange={setChromeMode}
                options={[
                  { value: "hybrid", label: "取直鏈後 HTTP 下載（省代理流量／可續傳）" },
                  { value: "browser", label: "Chrome 直接下載（最穩）" },
                ]}
              />
            </div>
          )}
        </div>
        <p className="text-[11px] leading-relaxed text-dim">
          {engine === "http"
            ? "僅以 HTTP 請求解析與下載，不啟動瀏覽器；若遇人機驗證請切換為 Chrome 或自動。"
            : chromeMode === "hybrid"
              ? "由 Chrome 取得直鏈、Cookie 與 UA 後交由 HTTP 續傳下載（選「僅解析走代理」時大檔改走本機直連）；直鏈被拒時自動改由 Chrome 直接下載。"
              : proxyMode === "resolve_only"
                ? "注意：Chrome 直接下載無法在下載階段切換出口，實際檔案流量仍會經過所選代理；若要省代理流量請選「取直鏈後 HTTP 下載」。"
                : "由 Chrome 瀏覽器直接下載整個檔案，穩定度最高。"}
        </p>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <Button
          size="sm"
          variant="secondary"
          isDisabled={resolving || !urlsText.trim()}
          onPress={resolve}
        >
          <FolderSearch className="h-3.5 w-3.5" />
          <span>{resolving ? "解析展開中…" : "解析連結預覽"}</span>
        </Button>
        {resolved && (
          <span className="text-xs text-soft">
            已展開 {resolved.items.length} 個檔案 · 合計{" "}
            {resolved.total_size > 0 ? humanBytes(resolved.total_size) : "未知大小"}
          </span>
        )}
      </div>

      {error && <p className="text-xs text-red-500">{error}</p>}

      {resolved && (
        <div className="space-y-2 rounded-xl border border-line bg-panel2/50 p-3">
          <div className="flex items-center justify-between gap-2 text-xs">
            <label className="flex cursor-pointer items-center gap-2 font-medium text-main">
              <Checkbox
                checked={allSelected}
                onCheckedChange={(c) =>
                  setSelectedKeys(
                    c ? resolved.items.map((it) => it.quick_key || it.page_url) : [],
                  )
                }
              />
              <span>
                全選（已選 {selectedKeys.length}/{resolved.items.length}）
              </span>
            </label>
            <span className="text-dim">{resolved.title}</span>
          </div>
          <div className="max-h-44 space-y-1 overflow-y-auto pr-1">
            {resolved.items.map((it) => {
              const key = it.quick_key || it.page_url;
              return (
                <label
                  key={key}
                  className="flex cursor-pointer items-center justify-between gap-2 rounded-md border border-line/70 bg-panel px-2.5 py-1.5 text-xs hover:bg-panel2/60"
                >
                  <span className="flex min-w-0 items-center gap-2">
                    <Checkbox
                      checked={selectedKeys.includes(key)}
                      onCheckedChange={(c) => toggleItem(key, c)}
                    />
                    <span className="truncate font-mono text-main">
                      {it.sub_path ? `${it.sub_path}/${it.file_name}` : it.file_name}
                    </span>
                  </span>
                  <span className="shrink-0 text-dim">
                    {it.size > 0 ? humanBytes(it.size) : "-"}
                  </span>
                </label>
              );
            })}
          </div>
        </div>
      )}

      <div className="grid gap-3 sm:grid-cols-2">
        <Field label="保存資料夾名（本機與雲端共用）">
          <Input
            value={destName}
            onChange={(e) => setDestName(e.target.value)}
            placeholder="例如：mediafire_pack"
          />
        </Field>
        <Field label="上傳目標">
          <CustomSelect
            value={uploadChoice}
            onValueChange={setUploadChoice}
            options={uploadOptions}
          />
        </Field>
      </div>

      {uploadChoice !== "none" && uploadChoice !== "default" && (
        <Field label="遠端目標路徑（選填）">
          <Input
            value={remotePath}
            onChange={(e) => setRemotePath(e.target.value)}
            placeholder="例如：archive/mediafire"
          />
        </Field>
      )}

      <div className="flex flex-wrap gap-4 text-xs text-soft">
        <label className="flex cursor-pointer items-center gap-2">
          <Checkbox checked={extract} onCheckedChange={setExtract} />
          <span>下載後自動解壓壓縮包</span>
        </label>
        {uploadChoice !== "none" && (
          <label className="flex cursor-pointer items-center gap-2">
            <Checkbox checked={keepLocal} onCheckedChange={setKeepLocal} />
            <span>上傳後保留本機檔案</span>
          </label>
        )}
      </div>

      {extract && (
        <div className="space-y-2 rounded-xl border border-line bg-panel2/40 p-3">
          <label className="block text-xs font-medium text-main">解壓密碼</label>
          <CustomSelect
            value={pwMode}
            onValueChange={(v) => setPwMode(v === "vault" ? "vault" : "none")}
            options={[
              { value: "none", label: "不使用密碼" },
              { value: "vault", label: "從密碼庫選擇" },
            ]}
          />
          {pwMode === "vault" &&
            (passwords.length === 0 ? (
              <p className="text-xs text-dim">
                密碼庫為空——請先至「壓縮包與密碼」頁新增密碼。
              </p>
            ) : (
              <div className="max-h-36 space-y-1.5 overflow-y-auto rounded-lg border border-line bg-panel p-2.5">
                {passwords.map((p) => (
                  <label
                    key={p.id}
                    className="flex cursor-pointer items-center gap-2 text-xs text-soft"
                  >
                    <Checkbox
                      checked={pwIDs.includes(p.id)}
                      onCheckedChange={(c) =>
                        setPwIDs((prev) =>
                          c ? [...prev, p.id] : prev.filter((x) => x !== p.id),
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
            ))}
        </div>
      )}

      {(() => {
        const submitBtn = (
          <Button
            variant="primary"
            isDisabled={busy || (!resolved && !urlsText.trim())}
            onPress={submit}
          >
            <Download className="h-3.5 w-3.5" />
            <span>{busy ? "建立任務中…" : "建立 MediaFire 下載任務"}</span>
          </Button>
        );
        return footerSlot ? (
          createPortal(submitBtn, footerSlot)
        ) : (
          <div className="flex justify-end pt-1">{submitBtn}</div>
        );
      })()}
    </div>
  );
}
