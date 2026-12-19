import { useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { Sparkles } from "lucide-react";
import { api, ParseResult, PasswordRow } from "../api";
import {
  buildPasswordPayload,
  EMPTY_PASSWORD_PICKER,
  ExtractPasswordPicker,
  PasswordPickerValue,
} from "../components/ExtractPasswordPicker";
import {
  defaultNodeTarget,
  NodeTargetField,
  NodeTargetValue,
  toNodePayload,
} from "../components/NodeTargetField";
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
import MediaFireDownload from "./MediaFireDownload";

type ExtKind = "mediafire" | "ytdlp" | "direct_link" | "aria2";

export default function ExternalDownload({
  onCreated,
  footerSlot,
}: {
  onCreated: (message?: string) => void;
  footerSlot?: HTMLElement | null;
}) {
  const [kind, setKind] = useState<ExtKind>("mediafire");
  const [urlsText, setUrlsText] = useState("");
  const [destName, setDestName] = useState("");
  const [remotes, setRemotes] = useState<string[]>([]);
  const [defaultTarget, setDefaultTarget] = useState<DefaultUploadTarget>(
    EMPTY_DEFAULT_UPLOAD_TARGET,
  );
  const [uploadChoice, setUploadChoice] = useState<string>("default");
  const [remotePath, setRemotePath] = useState("");
  const [keepLocal, setKeepLocal] = useState(false);
  const [extract, setExtract] = useState(false);
  const [ytdlpFormat, setYtdlpFormat] = useState("");
  const [extractAudio, setExtractAudio] = useState(false);
  const [audioFormat, setAudioFormat] = useState("mp3");
  const [busy, setBusy] = useState(false);
  const [resolving, setResolving] = useState(false);
  const [parsedHint, setParsedHint] = useState("");
  const [customHeaders, setCustomHeaders] = useState<Record<string, string> | undefined>(undefined);
  const [proxies, setProxies] = useState<ExternalProxyEntry[]>([]);
  const [proxyMode, setProxyMode] = useState<ProxyMode>("direct");
  const [proxyID, setProxyID] = useState("");
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  const [pwPicker, setPwPicker] = useState<PasswordPickerValue>(EMPTY_PASSWORD_PICKER);
  const [nodeTarget, setNodeTarget] = useState<NodeTargetValue>(defaultNodeTarget);
  const [splitTasks, setSplitTasks] = useState(false);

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
        if (!hasDefaultUploadTarget(def)) setUploadChoice("none");
        const list = parseProxiesFromSettings(s);
        setProxies(list);
        if (list.length > 0) setProxyID(list[0].id);
      })
      .catch(() => {
        setDefaultTarget(EMPTY_DEFAULT_UPLOAD_TARGET);
        setUploadChoice("none");
        setProxies([]);
      });
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  // 透過已啟用的 JS 解析器插件預先展開單一網址（僅 HTTP 直鏈模式）
  const resolveByPlugin = async () => {
    const firstURL = urlsText
      .split(/\r?\n/)
      .map((s) => s.trim())
      .find(Boolean);
    if (!firstURL) {
      notify.error("請先輸入欲解析的網址");
      return;
    }
    setResolving(true);
    setParsedHint("");
    try {
      const res = await api.post<ParseResult>("/api/parsers/resolve", {
        url: firstURL,
        proxy_mode: proxyMode,
        proxy_id: proxyMode === "direct" ? "" : proxyID,
      });
      if (!res.resources || res.resources.length === 0) {
        notify.error("插件未解析出任何媒體資源");
        return;
      }
      setUrlsText(
        res.resources
          .map((r) => (r.filename ? `${r.url} | ${r.filename}` : r.url))
          .join("\n"),
      );
      if (!destName.trim() && (res.title || res.site)) {
        setDestName(res.title || res.site);
      }
      setCustomHeaders(res.resources[0]?.headers);
      setParsedHint(
        `已由插件「${res.plugin}」解析出 ${res.resources.length} 個直鏈資源`,
      );
      notify.success(`插件 ${res.plugin} 解析成功`);
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setResolving(false);
    }
  };

  const submit = async () => {
    const lines = urlsText
      .split(/\r?\n/)
      .map((s) => s.trim())
      .filter(Boolean);
    if (lines.length === 0) {
      notify.error("請至少輸入一個下載連結或磁力連結");
      return;
    }
    if (!destName.trim()) {
      notify.error("請填寫保存資料夾名");
      return;
    }

    const urls = lines.map((line) => {
      if (kind === "direct_link") {
        const [u, name] = line.split("|").map((s) => s.trim());
        return { url: u, file_name: name || "" };
      }
      return { url: line, file_name: "" };
    });

    const useExtract = kind !== "ytdlp" && extract;
    const useProxy = kind !== "aria2";

    setBusy(true);
    try {
      const pw = useExtract ? buildPasswordPayload(pwPicker) : null;
      const uploadSub = resolveUploadSubmission(uploadChoice, remotePath, defaultTarget);
      const res = await api.post<{ count?: number }>("/api/external/tasks", {
        type: kind,
        dest_name: destName.trim(),
        urls,
        auto_upload: uploadSub.autoUpload,
        ...(uploadSub.targetRemote ? { target_remote: uploadSub.targetRemote } : {}),
        keep_local: uploadSub.autoUpload ? keepLocal : true,
        extract: useExtract,
        ...(pw && pw.password_mode ? { password_mode: pw.password_mode } : {}),
        ...(pw && pw.password_ids.length > 0 ? { password_ids: pw.password_ids } : {}),
        ...(pw && pw.manual_passwords.length > 0 ? { manual_passwords: pw.manual_passwords } : {}),
        ...(pw && pw.save_to_vault
          ? { save_to_vault: true, ...(pw.save_label ? { save_label: pw.save_label } : {}) }
          : {}),
        proxy_mode: useProxy ? proxyMode : "direct",
        proxy_id: useProxy && proxyMode !== "direct" ? proxyID : "",
        ytdlp_format: kind === "ytdlp" ? ytdlpFormat.trim() : "",
        extract_audio: kind === "ytdlp" && extractAudio,
        audio_format: kind === "ytdlp" && extractAudio ? audioFormat : "",
        headers: kind === "direct_link" ? customHeaders : undefined,
        ...toNodePayload(nodeTarget),
        ...(splitTasks && urls.length > 1 ? { split_tasks: true } : {}),
      });
      const msg =
        res?.count && res.count > 1
          ? `已批量拆分建立 ${res.count} 筆外部下載任務，將自動分派至可用節點。`
          : "外部下載任務已建立，調度器將自動執行。";
      onCreated(msg);
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const urlFieldMeta: Record<Exclude<ExtKind, "mediafire">, { label: string; hint?: string; placeholder: string }> = {
    ytdlp: {
      label: "音視頻頁面連結（每行一個）",
      placeholder: "https://www.youtube.com/watch?v=...\nhttps://www.bilibili.com/video/BV...",
    },
    direct_link: {
      label: "HTTP 直鏈清單（每行一個，可用「URL | 檔名」指定檔名）",
      hint: "支援 SSRF 安全校驗與斷點續傳；亦可使用下方 JS 插件展開網頁直鏈",
      placeholder: "https://example.com/file.zip | custom_name.zip",
    },
    aria2: {
      label: "磁力連結或直鏈（每行一個）",
      hint: "交由設定頁指定的 Aria2 JSON-RPC 服務執行下載",
      placeholder: "magnet:?xt=urn:btih:...\nhttps://example.com/archive.7z",
    },
  };

  return (
    <div className="space-y-4 text-sm">
      <Field label="下載引擎">
        <CustomSelect
          value={kind}
          onValueChange={(v) => {
            setKind(v as ExtKind);
            setParsedHint("");
          }}
          options={[
            { value: "mediafire", label: "MediaFire（單檔 / 資料夾解析與下載）" },
            { value: "ytdlp", label: "yt-dlp（YouTube / B站 / X 等千站音視頻）" },
            { value: "direct_link", label: "安全 HTTP 直鏈（支援 JS 插件展開）" },
            { value: "aria2", label: "Aria2 JSON-RPC（磁力連結 / 直鏈）" },
          ]}
        />
      </Field>

      {kind === "mediafire" ? (
        <MediaFireDownload onCreated={onCreated} footerSlot={footerSlot} />
      ) : (
        <>
          <Field
            label={urlFieldMeta[kind].label}
            hint={urlFieldMeta[kind].hint}
          >
            <Textarea
              rows={4}
              className="font-mono text-xs"
              value={urlsText}
              onChange={(e) => setUrlsText(e.target.value)}
              placeholder={urlFieldMeta[kind].placeholder}
            />
          </Field>

          {kind === "direct_link" && (
            <div className="flex flex-wrap items-center gap-2">
              <Button
                size="sm"
                variant="secondary"
                isDisabled={resolving}
                onPress={resolveByPlugin}
              >
                <Sparkles className="h-3.5 w-3.5" />
                <span>{resolving ? "插件解析中…" : "用 JS 插件展開直鏈"}</span>
              </Button>
              {parsedHint && (
                <span className="text-xs text-emerald-600 dark:text-emerald-400">
                  {parsedHint}
                </span>
              )}
            </div>
          )}

          {kind !== "aria2" && (
            <ProxyModeField
              value={proxyMode}
              onChange={setProxyMode}
              proxies={proxies}
              proxyID={proxyID}
              onProxyIDChange={setProxyID}
            />
          )}

          {kind === "ytdlp" && (
            <div className="grid gap-3 rounded-xl border border-line bg-panel2/40 p-3.5 sm:grid-cols-2">
              <Field label="格式選擇器（選填，對應 yt-dlp -f）">
                <Input
                  value={ytdlpFormat}
                  onChange={(e) => setYtdlpFormat(e.target.value)}
                  placeholder="留空預設最佳，或填 bestvideo+bestaudio"
                />
              </Field>
              <div className="space-y-2 pt-1">
                <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                  <Checkbox
                    checked={extractAudio}
                    onCheckedChange={(c) => setExtractAudio(c)}
                  />
                  <span>僅抽取音訊（-x）</span>
                </label>
                {extractAudio && (
                  <CustomSelect
                    value={audioFormat}
                    onValueChange={setAudioFormat}
                    options={[
                      { value: "mp3", label: "mp3" },
                      { value: "m4a", label: "m4a" },
                      { value: "opus", label: "opus" },
                      { value: "flac", label: "flac" },
                    ]}
                  />
                )}
              </div>
            </div>
          )}

          <div className="grid gap-3 sm:grid-cols-2">
            <Field label="保存資料夾名（本機與雲端共用）">
              <Input
                value={destName}
                onChange={(e) => setDestName(e.target.value)}
                placeholder={
                  kind === "ytdlp"
                    ? "例如：yt_archive_2026"
                    : kind === "aria2"
                      ? "例如：aria2_pack"
                      : "例如：direct_files"
                }
              />
            </Field>
            <Field label="上傳目標">
              <CustomSelect
                value={uploadChoice}
                onValueChange={setUploadChoice}
                options={buildUploadChoiceOptions(remotes, defaultTarget, {
                  noneLabel: "不上傳（僅保存本機）",
                  defaultPrefix: "自動上傳至預設目標",
                  showDefaultWhenEmpty: false,
                })}
              />
            </Field>
          </div>

          {uploadChoice !== "none" && (() => {
            const meta = remoteSubPathMeta(uploadChoice, defaultTarget);
            const finalDir = previewFinalUploadDir(
              uploadChoice,
              remotePath,
              defaultTarget,
              destName,
            );
            return (
              <Field
                label={meta.label}
                hint={finalDir ? `最終上傳目錄：${finalDir}` : undefined}
              >
                <Input
                  value={remotePath}
                  onChange={(e) => setRemotePath(e.target.value)}
                  placeholder={meta.placeholder}
                />
              </Field>
            );
          })()}

          <div className="flex flex-wrap gap-4 text-xs text-soft">
            {kind !== "ytdlp" && (
              <label className="flex cursor-pointer items-center gap-2">
                <Checkbox
                  checked={extract}
                  onCheckedChange={(c) => setExtract(c)}
                />
                <span>若為壓縮包自動解壓</span>
              </label>
            )}
            {uploadChoice !== "none" && (
              <label className="flex cursor-pointer items-center gap-2">
                <Checkbox
                  checked={keepLocal}
                  onCheckedChange={(c) => setKeepLocal(c)}
                />
                <span>上傳後保留本機檔案</span>
              </label>
            )}
            <label className="flex cursor-pointer items-center gap-2">
              <Checkbox
                checked={splitTasks}
                onCheckedChange={(c) => setSplitTasks(c)}
              />
              <span>多條連結拆分為獨立任務（利於多子節點並行）</span>
            </label>
          </div>

          <NodeTargetField value={nodeTarget} onChange={setNodeTarget} />

          {kind !== "ytdlp" && extract && (
            <ExtractPasswordPicker
              value={pwPicker}
              onChange={setPwPicker}
              passwords={passwords}
            />
          )}

          {(() => {
            const submitBtn = (
              <Button variant="primary" isDisabled={busy} onPress={submit}>
                {busy ? "建立中…" : "建立外部下載任務"}
              </Button>
            );
            return footerSlot ? (
              createPortal(submitBtn, footerSlot)
            ) : (
              <div className="flex justify-end pt-1">{submitBtn}</div>
            );
          })()}
        </>
      )}
    </div>
  );
}
