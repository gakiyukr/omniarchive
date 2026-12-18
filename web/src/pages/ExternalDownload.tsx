import { useState } from "react";
import { Sparkles } from "lucide-react";
import { api, ParseResult } from "../api";
import {
  Field,
  inputClass,
  primaryBtn,
  secondaryBtn,
  selectClass,
} from "../components/Modal";
import { notify } from "../components/toast-provider";

type ExtKind = "ytdlp" | "direct_link" | "aria2";

export default function ExternalDownload({
  onCreated,
}: {
  onCreated: () => void;
}) {
  const [kind, setKind] = useState<ExtKind>("ytdlp");
  const [urlsText, setUrlsText] = useState("");
  const [destName, setDestName] = useState("");
  const [autoUpload, setAutoUpload] = useState(true);
  const [keepLocal, setKeepLocal] = useState(false);
  const [extract, setExtract] = useState(false);
  const [ytdlpFormat, setYtdlpFormat] = useState("");
  const [extractAudio, setExtractAudio] = useState(false);
  const [audioFormat, setAudioFormat] = useState("mp3");
  const [busy, setBusy] = useState(false);
  const [resolving, setResolving] = useState(false);
  const [parsedHint, setParsedHint] = useState("");
  const [customHeaders, setCustomHeaders] = useState<Record<string, string> | undefined>(undefined);

  // 透過已啟用的 JS 解析器插件預先展開單一網址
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
      });
      if (!res.resources || res.resources.length === 0) {
        notify.error("插件未解析出任何媒體資源");
        return;
      }
      setKind("direct_link");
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
        `已由插件「${res.plugin}」解析出 ${res.resources.length} 個資源並切換為 HTTP 直鏈模式`,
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
      const [u, name] = line.split("|").map((s) => s.trim());
      return { url: u, file_name: name || "" };
    });

    setBusy(true);
    try {
      await api.post("/api/external/tasks", {
        type: kind,
        dest_name: destName.trim(),
        urls,
        auto_upload: autoUpload,
        keep_local: keepLocal,
        extract,
        ytdlp_format: kind === "ytdlp" ? ytdlpFormat.trim() : "",
        extract_audio: kind === "ytdlp" && extractAudio,
        audio_format: kind === "ytdlp" && extractAudio ? audioFormat : "",
        headers: kind === "direct_link" ? customHeaders : undefined,
      });
      notify.success("外部下載任務已建立");
      onCreated();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-3 text-sm">
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label="下載引擎">
          <select
            className={selectClass}
            value={kind}
            onChange={(e) => setKind(e.target.value as ExtKind)}
          >
            <option value="ytdlp">yt-dlp（YouTube / B站 / X 等千站音視頻）</option>
            <option value="direct_link">安全 HTTP 直鏈（SSRF 防護 + 斷點續傳）</option>
            <option value="aria2">Aria2 JSON-RPC（磁力連結 / 多執行緒直鏈）</option>
          </select>
        </Field>
        <Field label="保存資料夾名（本機與雲端共用）">
          <input
            className={inputClass}
            value={destName}
            onChange={(e) => setDestName(e.target.value)}
            placeholder="例如：yt_archive_2026"
          />
        </Field>
      </div>

      <Field
        label="下載網址清單（每行一個；直鏈模式可用「URL | 檔名」指定檔名）"
        hint="可點擊下方按鈕先交由已啟用的 JS 解析器插件自動抓取媒體直鏈"
      >
        <textarea
          rows={4}
          className={`${inputClass} font-mono text-xs`}
          value={urlsText}
          onChange={(e) => setUrlsText(e.target.value)}
          placeholder={
            kind === "aria2"
              ? "magnet:?xt=urn:btih:... 或 https://..."
              : "https://www.youtube.com/watch?v=..."
          }
        />
      </Field>

      {parsedHint && (
        <p className="rounded-lg border border-emerald-500/30 bg-emerald-500/10 px-3 py-1.5 text-xs text-emerald-400">
          {parsedHint}
        </p>
      )}

      {kind === "ytdlp" && (
        <div className="grid gap-3 rounded-lg border border-line bg-panel2/40 p-3 sm:grid-cols-2">
          <Field label="格式選擇器（選填，對應 yt-dlp -f）">
            <input
              className={inputClass}
              value={ytdlpFormat}
              onChange={(e) => setYtdlpFormat(e.target.value)}
              placeholder="留空預設最佳，或填 bestvideo+bestaudio"
            />
          </Field>
          <div className="space-y-2 pt-1">
            <label className="flex items-center gap-2 text-xs text-soft">
              <input
                type="checkbox"
                checked={extractAudio}
                onChange={(e) => setExtractAudio(e.target.checked)}
              />
              僅抽取音訊（-x）
            </label>
            {extractAudio && (
              <select
                className={selectClass}
                value={audioFormat}
                onChange={(e) => setAudioFormat(e.target.value)}
              >
                <option value="mp3">mp3</option>
                <option value="m4a">m4a</option>
                <option value="opus">opus</option>
                <option value="flac">flac</option>
              </select>
            )}
          </div>
        </div>
      )}

      <div className="flex flex-wrap gap-4 text-xs text-soft">
        <label className="flex items-center gap-1.5">
          <input
            type="checkbox"
            checked={autoUpload}
            onChange={(e) => setAutoUpload(e.target.checked)}
          />
          下載後自動上傳預設 Rclone 目標
        </label>
        <label className="flex items-center gap-1.5">
          <input
            type="checkbox"
            checked={keepLocal}
            onChange={(e) => setKeepLocal(e.target.checked)}
          />
          上傳後保留本機檔案
        </label>
        <label className="flex items-center gap-1.5">
          <input
            type="checkbox"
            checked={extract}
            onChange={(e) => setExtract(e.target.checked)}
          />
          若為壓縮包自動解壓
        </label>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 pt-2">
        <button
          type="button"
          disabled={resolving}
          className={`${secondaryBtn} inline-flex items-center gap-1.5 text-xs`}
          onClick={resolveByPlugin}
        >
          <Sparkles className="h-3.5 w-3.5" />
          {resolving ? "插件解析中…" : "用 JS 插件展開直鏈"}
        </button>

        <button
          type="button"
          disabled={busy}
          className={primaryBtn}
          onClick={submit}
        >
          {busy ? "建立中…" : "建立外部下載任務"}
        </button>
      </div>
    </div>
  );
}
