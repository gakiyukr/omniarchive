import { useCallback, useEffect, useState } from "react";
import { createPortal } from "react-dom";
import { api, humanBytes, PasswordRow } from "../api";
import {
  buildPasswordPayload,
  EMPTY_PASSWORD_PICKER,
  ExtractPasswordPicker,
  PasswordPickerValue,
} from "../components/ExtractPasswordPicker";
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
import { Checkbox } from "../components/ui/checkbox";
import { CustomSelect } from "../components/ui/select";
import { mediaTypeLabel, peerTypeLabel } from "../lib/labels";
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

// 連結下載表單（由「新增任務」彈窗承載）：貼 t.me 連結 → 解析 → 由使用者
// 手動勾選要下載的內容（訊息媒體 / 評論區 / 兩者 / 壓縮文件），程式不自行
// 判斷該下哪一種。建立成功後關閉彈窗，任務由 scheduler 自動分派。

interface ForwardedInfo {
  channel_id?: number;
  channel_post?: number;
  chat_id?: number;
  user_id?: number;
  from_name?: string;
  title?: string;
  username?: string;
}

interface LinkScanResult {
  peer_ref: string;
  message_id: number;
  text?: string;
  media_type?: string;
  file_name?: string;
  file_size?: number;
  comment_id?: number;
  discussion?: { peer_ref: string; anchor_id: number } | null;
  forwarded?: ForwardedInfo | null;
  album_ids?: number[] | null;
}

interface ForwardInspection {
  source?: ForwardedInfo | null;
  original: {
    found: boolean;
    peer_ref?: string;
    message_id?: number;
    title?: string;
    username?: string;
    text?: string;
    media_type?: string;
    file_name?: string;
    file_size?: number;
    album_ids?: number[] | null;
    note?: string;
  };
  discussion?: { peer_ref: string; anchor_id: number } | null;
  comments?: ScanCommentsResult | null;
  comments_note?: string;
}

interface ScanCommentsResult {
  total: number;
  with_media: number;
  by_kind: Record<string, number>;
  media_ids?: number[];
}

type Choice = "message" | "comments" | "both" | "archive";

const MEDIA_FILTER = "photo,video,animation";

function extractMediaFireLinks(...texts: (string | undefined)[]): string[] {
  const re = /https?:\/\/(?:www\.|m\.|app\.)?mediafire\.com\/[^\s<>"'\])]+/gi;
  const seen = new Set<string>();
  const out: string[] = [];
  for (const t of texts) {
    if (!t) continue;
    for (const m of t.matchAll(re)) {
      const clean = m[0].replace(/[.,;:!?。，；：！？）】」』>]+$/, "");
      if (!seen.has(clean)) {
        seen.add(clean);
        out.push(clean);
      }
    }
  }
  return out;
}

function formatForwardSource(f: ForwardedInfo): string {
  let label = "";
  if (f.title && f.username) {
    label = `${f.title} (@${f.username})`;
  } else if (f.title) {
    label = f.title;
  } else if (f.username) {
    label = `@${f.username}`;
  } else if (f.channel_id) {
    label = `${peerTypeLabel("channel")} #${f.channel_id}`;
  } else if (f.chat_id) {
    label = `${peerTypeLabel("chat")} #${f.chat_id}`;
  } else if (f.user_id) {
    label = `${peerTypeLabel("user")} #${f.user_id}`;
  } else {
    label = f.from_name || "未知來源";
  }
  return f.channel_post ? `${label} #${f.channel_post}` : label;
}

function uninspectableForwardReason(f: ForwardedInfo): string {
  if (f.from_name && !f.channel_id && !f.chat_id && !f.user_id) {
    return "來源開啟了轉發隱私保護（僅顯示名稱，無原頻道 ID），依 Telegram 協議無法反查原消息。";
  }
  if (f.user_id) {
    return "來源為用戶私聊，目前僅支援頻道貼文反查。";
  }
  if (f.chat_id) {
    return "來源為普通群組（無原貼文 ID），依 Telegram 協議無法反查原消息。";
  }
  if (f.channel_id && !f.channel_post) {
    return "轉發來源未包含原頻道貼文 ID（可能來自超級群組），無法反查原消息。";
  }
  return "此轉發來源不支援反查原消息。";
}

// 由連結本身推導資料夾名（不是隨機命名）：t.me/<username>/<msg_id>
// → <username>-<msg_id>；私有連結 c/<chat>/<id> → chat-<chat>-<id>；
// 指向評論區時加後綴。使用者可在表單裡直接改。
function defaultFolderFromLink(raw: string): string {
  try {
    const s = raw.trim();
    const withProto = /^https?:\/\//i.test(s) ? s : `https://${s}`;
    const u = new URL(withProto);
    const parts = u.pathname.split("/").filter(Boolean);
    let name = "";
    if (parts[0] === "c" && parts.length >= 3) {
      // 私有連結 c/<chat>/<msg> 或話題群 c/<chat>/<topic>/<msg>
      name = `chat-${parts[1]}-${parts[parts.length - 1]}`;
    } else if (parts.length >= 3) {
      // 公開話題群 <group>/<topic>/<msg>：取群名與最後的 msg_id
      name = `${parts[0]}-${parts[parts.length - 1]}`;
    } else if (parts.length === 2) {
      name = `${parts[0]}-${parts[1]}`;
    } else if (parts.length === 1) {
      name = parts[0];
    }
    if (name && (u.searchParams.has("comment") || u.searchParams.has("reply"))) {
      name += "-評論";
    }
    return name;
  } catch {
    return "";
  }
}

// 解析後的預設勾選：僅作預設值，使用者隨即可改。壓縮包候選預設選「壓縮文件」。
function defaultChoice(r: LinkScanResult): Choice | null {
  if (!r.media_type && !r.discussion) return null;
  if (r.media_type === "archive") return "archive";
  if (r.media_type) return "message";
  return r.discussion ? "comments" : null;
}

export default function LinkDownload({
  onChanged,
  onCreated,
  footerSlot,
}: {
  onChanged: () => void;
  onCreated?: () => void;
  footerSlot?: HTMLElement | null;
}) {
  const [link, setLink] = useState("");
  const [result, setResult] = useState<LinkScanResult | null>(null);
  const [nodeTarget, setNodeTarget] = useState<NodeTargetValue>(defaultNodeTarget);
  const [choice, setChoice] = useState<Choice | null>(null);
  const [commentStats, setCommentStats] = useState<ScanCommentsResult | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [destName, setDestName] = useState("");
  const [remotes, setRemotes] = useState<string[]>([]);
  // 上傳目標："none"=不上傳、"default"=上傳頁預設位置、其他值=具體 Remote 名
  const [uploadChoice, setUploadChoice] = useState<string>("none");
  const [remotePath, setRemotePath] = useState("");
  const [defaultTarget, setDefaultTarget] = useState<DefaultUploadTarget>(
    EMPTY_DEFAULT_UPLOAD_TARGET,
  );
  // 解壓密碼：支援手動輸入（可多行／同步保存密碼庫）與密碼庫勾選併用
  const [pwPicker, setPwPicker] = useState<PasswordPickerValue>(EMPTY_PASSWORD_PICKER);
  const [passwords, setPasswords] = useState<PasswordRow[]>([]);
  // 轉發反查與相冊組
  const [fwdResult, setFwdResult] = useState<ForwardInspection | null>(null);
  const [inspecting, setInspecting] = useState(false);
  const [wholeAlbum, setWholeAlbum] = useState(true);
  const [origWholeAlbum, setOrigWholeAlbum] = useState(true);
  // 進階歸檔選項（流式直傳 / 元資料 Sidecar / 衝突策略 / 檔名模板）
  const [streamMode, setStreamMode] = useState(false);
  const [saveMetadata, setSaveMetadata] = useState(false);
  const [conflictPolicy, setConflictPolicy] = useState("");
  const [filenameTemplate, setFilenameTemplate] = useState("");
  // 貼文正文偵測到 MediaFire 連結時的單次代理模式與選定代理
  const [proxies, setProxies] = useState<ExternalProxyEntry[]>([]);
  const [mfProxyMode, setMfProxyMode] = useState<ProxyMode>("direct");
  const [mfProxyID, setMfProxyID] = useState("");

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
        setDefaultTarget(parseDefaultUploadTarget(s));
        const list = parseProxiesFromSettings(s);
        setProxies(list);
        if (list.length > 0) {
          setMfProxyID(list[0].id);
          setMfProxyMode("resolve_only");
        }
      })
      .catch(() => {
        setDefaultTarget(EMPTY_DEFAULT_UPLOAD_TARGET);
        setProxies([]);
      });
    api
      .get<{ items: PasswordRow[] }>("/api/passwords")
      .then((d) => setPasswords(d.items ?? []))
      .catch(() => setPasswords([]));
  }, []);

  const resolve = useCallback(async () => {
    if (!link.trim()) return;
    setBusy(true);
    setError("");
    setMessage("");
    setResult(null);
    setChoice(null);
    setCommentStats(null);
    setFwdResult(null);
    setWholeAlbum(true);
    setOrigWholeAlbum(true);
    try {
      const r = await api.post<LinkScanResult>("/api/telegram/resolve-link", {
        link,
      });
      setResult(r);
      setChoice(defaultChoice(r));
      // 預填資料夾名：每次解析新連結時重設為新連結建議資料夾名
      setDestName(defaultFolderFromLink(link));
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  }, [link]);

  useEffect(() => {
    if (choice === "archive" || uploadChoice === "none") {
      setStreamMode(false);
    }
  }, [choice, uploadChoice]);

  const baseConfig = (forArchive = false): Record<string, unknown> => {
    const cfg: Record<string, unknown> = { dest_name: destName.trim() };
    const uploadSub = resolveUploadSubmission(uploadChoice, remotePath, defaultTarget);
    if (!uploadSub.autoUpload) {
      cfg.auto_upload = false; // 明確不上傳（避免被後端預設目標覆蓋）
    } else if (uploadSub.targetRemote) {
      cfg.target_remote = uploadSub.targetRemote;
      cfg.auto_upload = true;
    }
    if (!forArchive && streamMode && uploadChoice !== "none") {
      cfg.stream = true;
      cfg.keep_local = false;
    }
    if (saveMetadata) {
      cfg.save_metadata = true;
    }
    if (conflictPolicy) {
      cfg.conflict_policy = conflictPolicy;
    }
    if (filenameTemplate.trim()) {
      cfg.filename_template = filenameTemplate.trim();
    }
    Object.assign(cfg, toNodePayload(nodeTarget));
    return cfg;
  };

  // 反查轉發副本的原始消息與原帖評論區（手動觸發；原頻道可達時才出結果）
  const inspectForward = async () => {
    if (!result) return;
    setInspecting(true);
    setError("");
    setFwdResult(null);
    setOrigWholeAlbum(true);
    try {
      const r = await api.post<ForwardInspection>("/api/telegram/inspect-forward", {
        peer_ref: result.peer_ref,
        message_id: result.message_id,
        media_types: MEDIA_FILTER.split(","),
      });
      setFwdResult(r);
    } catch (e: any) {
      setError(e.message);
    } finally {
      setInspecting(false);
    }
  };

  const idsForOriginal = (): number[] => {
    if (!fwdResult?.original.found || !fwdResult.original.message_id) return [];
    if (
      origWholeAlbum &&
      fwdResult.original.album_ids &&
      fwdResult.original.album_ids.length > 1
    ) {
      return fwdResult.original.album_ids;
    }
    return [fwdResult.original.message_id];
  };

  // 從反查結果下載原消息（相冊組或單條）
  const downloadOriginal = async () => {
    const ids = idsForOriginal();
    if (!fwdResult?.original.found || !fwdResult.original.peer_ref || ids.length === 0) return;
    setBusy(true);
    setError("");
    try {
      const t = await api.post<{ id: number; total_items: number }>("/api/tasks", {
        type: "media_download",
        peer_ref: fwdResult.original.peer_ref,
        message_ids: ids,
        config: { ...baseConfig() },
      });
      setMessage(
        `原消息任務 #${t.id} 已建立（${t.total_items} 個項目），調度器將自動執行。`,
      );
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  // 從反查結果以壓縮包模式下載原消息並自動解壓
  const downloadOriginalArchive = async () => {
    const ids = idsForOriginal();
    if (!fwdResult?.original.found || !fwdResult.original.peer_ref || ids.length === 0) return;
    setBusy(true);
    setError("");
    try {
      const extra: Record<string, unknown> = { extract: true };
      const pw = buildPasswordPayload(pwPicker);
      if (pw.password_mode) extra.password_mode = pw.password_mode;
      if (pw.password_ids.length > 0) extra.password_ids = pw.password_ids;
      if (pw.manual_passwords.length > 0) extra.manual_passwords = pw.manual_passwords;
      if (pw.save_to_vault) {
        extra.save_to_vault = true;
        if (pw.save_label) extra.save_label = pw.save_label;
      }
      const t = await api.post<{ id: number; total_items: number }>("/api/tasks", {
        type: "archive",
        peer_ref: fwdResult.original.peer_ref,
        message_ids: ids,
        config: { ...baseConfig(true), ...extra },
      });
      setMessage(
        `原消息壓縮包任務 #${t.id} 已建立（${t.total_items} 個項目），下載後將自動解壓。`,
      );
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  // 從反查結果下載原帖評論區媒體（已掃描落庫，直接以 media_ids 建任務）
  const downloadOriginalComments = async () => {
    const commentIDs = fwdResult?.comments?.media_ids ?? [];
    if (commentIDs.length === 0 || !fwdResult?.discussion) return;
    setBusy(true);
    setError("");
    try {
      const t = await api.post<{ id: number; total_items: number }>("/api/tasks", {
        type: "media_download",
        peer_ref: fwdResult.discussion.peer_ref,
        message_ids: commentIDs,
        config: { ...baseConfig() },
      });
      setMessage(
        `評論區媒體任務 #${t.id} 已建立（${t.total_items} 個項目），調度器將自動執行。`,
      );
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  // 從反查結果建立單一混合任務：原消息 + 原帖評論區（落同一資料夾）
  const downloadOriginalAndComments = async () => {
    const origIds = idsForOriginal();
    const commentIDs = fwdResult?.comments?.media_ids ?? [];
    if (
      !fwdResult?.original.found ||
      !fwdResult.original.peer_ref ||
      origIds.length === 0 ||
      !fwdResult.discussion ||
      commentIDs.length === 0
    ) {
      return;
    }
    setBusy(true);
    setError("");
    try {
      const t = await api.post<{ id: number; total_items: number }>("/api/tasks", {
        type: "media_download",
        peer_ref: fwdResult.original.peer_ref,
        message_ids: [],
        groups: [
          { peer_ref: fwdResult.original.peer_ref, message_ids: origIds },
          { peer_ref: fwdResult.discussion.peer_ref, message_ids: commentIDs },
        ],
        config: { ...baseConfig() },
      });
      setMessage(
        `原消息與評論區合併任務 #${t.id} 已建立（${t.total_items} 個項目），調度器將自動執行。`,
      );
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  // 「訊息本身的媒體」的下載 ID：勾選整組相冊時用全組消息 ID
  const idsForMessage = (): number[] => {
    if (!result) return [];
    if (wholeAlbum && result.album_ids && result.album_ids.length > 1) {
      return result.album_ids;
    }
    return [result.message_id];
  };

  const submit = async () => {
    if (!result || !choice) return;
    setBusy(true);
    setError("");
    setMessage("");
    const created: string[] = [];

    const postTask = async (
      peerRef: string,
      ids: number[],
      type: string,
      extra: Record<string, unknown> = {},
      groups?: { peer_ref: string; message_ids: number[] }[],
    ) => {
      const t = await api.post<{ id: number; total_items: number }>("/api/tasks", {
        type,
        peer_ref: peerRef,
        message_ids: ids,
        ...(groups ? { groups } : {}),
        config: { ...baseConfig(type === "archive"), ...extra },
      });
      created.push(`#${t.id}`);
      return t;
    };

    try {
      switch (choice) {
        case "archive": {
          const extra: Record<string, unknown> = { extract: true };
          const pw = buildPasswordPayload(pwPicker);
          if (pw.password_mode) extra.password_mode = pw.password_mode;
          if (pw.password_ids.length > 0) extra.password_ids = pw.password_ids;
          if (pw.manual_passwords.length > 0) extra.manual_passwords = pw.manual_passwords;
          if (pw.save_to_vault) {
            extra.save_to_vault = true;
            if (pw.save_label) extra.save_label = pw.save_label;
          }
          await postTask(result.peer_ref, idsForMessage(), "archive", extra);
          break;
        }

        case "message":
          await postTask(result.peer_ref, idsForMessage(), "media_download");
          break;

        case "comments":
        case "both": {
          const disc = result.discussion;
          if (!disc) throw new Error("此訊息沒有評論區");
          const stats = await api.post<ScanCommentsResult>(
            "/api/telegram/scan-comments",
            {
              disc_peer_ref: disc.peer_ref,
              anchor_id: disc.anchor_id,
              media_types: MEDIA_FILTER.split(","),
            },
          );
          setCommentStats(stats);
          const commentIDs = stats.media_ids ?? [];
          if (commentIDs.length === 0) {
            throw new Error("評論區沒有圖片 / 視頻 / GIF 媒體");
          }
          if (choice === "both") {
            // 單一任務混合兩個 peer：items 各自帶 peer，產物落同一資料夾
            await postTask(result.peer_ref, [], "media_download", {}, [
              { peer_ref: result.peer_ref, message_ids: idsForMessage() },
              { peer_ref: disc.peer_ref, message_ids: commentIDs },
            ]);
          } else {
            await postTask(disc.peer_ref, commentIDs, "media_download");
          }
          break;
        }
      }

      const parts = [`任務 ${created.join("、")} 已建立`];
      if (destName.trim()) parts.push(`本地 files/${destName.trim()}/`);
      const previewDst = previewFinalUploadDir(uploadChoice, remotePath, defaultTarget, destName);
      if (previewDst) parts.push(`上傳 ${previewDst}`);
      setMessage(`${parts.join("，")}，調度器將自動執行。`);
      onChanged();
      onCreated?.();
    } catch (e: any) {
      const suffix = created.length ? `（已建立 ${created.join("、")}）` : "";
      setError(`${e.message}${suffix}`);
    } finally {
      setBusy(false);
    }
  };

  const downloadMediaFireFromPost = async (urls: string[], withExtract: boolean) => {
    if (urls.length === 0) return;
    const folder = destName.trim() || defaultFolderFromLink(link) || `mediafire-${Date.now()}`;
    setBusy(true);
    setError("");
    setMessage("");
    try {
      const body: Record<string, unknown> = {
        type: "mediafire",
        title: `MediaFire: ${folder}`,
        dest_name: folder,
        urls: urls.map((u) => ({ url: u, file_name: "" })),
        extract: withExtract,
        proxy_mode: mfProxyMode,
        proxy_id: mfProxyMode === "direct" ? "" : mfProxyID,
        ...(mfProxyMode === "resolve_only" ? { mediafire_chrome_mode: "hybrid" } : {}),
        ...toNodePayload(nodeTarget),
      };
      const uploadSub = resolveUploadSubmission(uploadChoice, remotePath, defaultTarget);
      if (!uploadSub.autoUpload) {
        body.auto_upload = false;
        body.keep_local = true;
      } else if (uploadSub.targetRemote) {
        body.auto_upload = true;
        body.target_remote = uploadSub.targetRemote;
      }
      if (withExtract) {
        const pw = buildPasswordPayload(pwPicker);
        if (pw.password_mode) {
          body.password_mode = pw.password_mode;
          if (pw.password_ids.length > 0) body.password_ids = pw.password_ids;
          if (pw.manual_passwords.length > 0) body.manual_passwords = pw.manual_passwords;
          if (pw.save_to_vault) {
            body.save_to_vault = true;
            if (pw.save_label) body.save_label = pw.save_label;
          }
        } else if (passwords.length > 0) {
          // 快捷解壓且未手動指定密碼時，預設帶入密碼庫全部條目方便自動嘗試
          body.password_mode = "vault";
          body.password_ids = passwords.map((p) => p.id);
        }
      }
      const t = await api.post<{ id: number; total_items: number }>("/api/external/tasks", body);
      setMessage(
        `MediaFire 任務 #${t.id} 已建立（展開 ${t.total_items} 個檔案，資料夾 ${folder}），調度器將自動執行。`,
      );
      onChanged();
      onCreated?.();
    } catch (e: any) {
      setError(e.message || "建立 MediaFire 任務失敗");
    } finally {
      setBusy(false);
    }
  };

  const isArchive = result?.media_type === "archive";
  const detectedMFLinks = extractMediaFireLinks(result?.text, fwdResult?.original.text);
  const hasMedia = !!result?.media_type;
  const hasComments = !!result?.discussion && !result?.comment_id;
  const albumCount = result?.album_ids && result.album_ids.length > 1 ? result.album_ids.length : 0;
  const origAlbumCount =
    fwdResult?.original.album_ids && fwdResult.original.album_ids.length > 1
      ? fwdResult.original.album_ids.length
      : 0;
  const canInspectForward = !!(result?.forwarded?.channel_id && result?.forwarded?.channel_post);
  const origCommentIDs = fwdResult?.comments?.media_ids ?? [];

  const options: { key: Choice; title: string; hint: string; enabled: boolean; reason?: string }[] =
    result
      ? [
          {
            key: "message",
            title: "訊息本身的媒體",
            hint: hasMedia
              ? `${mediaTypeLabel(result.media_type ?? "")}${albumCount > 1 ? ` · 相冊共 ${albumCount} 個` : ""} · ${result.file_name || "未命名"} · ${humanBytes(result.file_size ?? 0)}`
              : "圖片 / 視頻 / GIF / 檔案",
            enabled: hasMedia,
            reason: "此訊息不含媒體",
          },
          {
            key: "comments",
            title: "評論區媒體",
            hint: "掃描討論群裡的圖片 / 視頻 / GIF",
            enabled: hasComments,
            reason: result.comment_id
              ? "此連結指向單條評論，沒有獨立評論區"
              : "此帖沒有評論區",
          },
          {
            key: "both",
            title: "訊息 + 評論區",
            hint:
              albumCount > 1
                ? `建立 1 個任務：相冊（${albumCount} 個）與評論區媒體一起下載、落同一資料夾`
                : "建立 1 個任務：訊息與評論區媒體一起下載、落同一資料夾",
            enabled: hasMedia && hasComments,
            reason: "需要訊息媒體與評論區同時存在",
          },
          {
            key: "archive",
            title: "這是壓縮文件",
            hint: isArchive
              ? albumCount > 1
                ? `已識別為壓縮包（相冊共 ${albumCount} 個），下載後自動解壓（支援密碼庫）`
                : "已識別為壓縮包，下載後自動解壓（支援密碼庫）"
              : `下載後按壓縮包處理並解壓（目前解析為 ${result.media_type ? mediaTypeLabel(result.media_type) : "無媒體"}${albumCount > 1 ? ` · 相冊共 ${albumCount} 個` : ""}）`,
            enabled: hasMedia,
            reason: "此訊息不含檔案",
          },
        ]
      : [];

  return (
    <div className="space-y-4">
      <p className="text-xs leading-relaxed text-dim">
        貼上 t.me 連結（如 https://t.me/example_channel/1001），解析後由你勾選要下載的內容——
        程式不會自行決定下訊息、評論區還是壓縮包。
      </p>

      <Field label="Telegram 連結" hint="支援訊息連結、頻道帖連結與單條評論連結">
        <div className="flex gap-2">
          <input
            className={inputClass}
            placeholder="https://t.me/..."
            value={link}
            onChange={(e) => setLink(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && resolve()}
          />
          <button
            onClick={resolve}
            disabled={busy || !link.trim()}
            className={`${primaryBtn} shrink-0`}
          >
            {busy ? "解析中…" : "解析"}
          </button>
        </div>
      </Field>

      {error && <p className="text-sm text-red-400">{error}</p>}
      {message && <p className="text-sm text-emerald-400">{message}</p>}

      {result && (
        <div className="space-y-4 rounded-xl border border-line bg-panel2/60 p-4">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm text-soft">
            <span>
              目標：<span className="font-mono text-main">{result.peer_ref}</span> #
              {result.message_id}
            </span>
            {(result.comment_id ?? 0) > 0 && (
              <span className="text-xs text-dim">單條評論 #{result.comment_id}</span>
            )}
            {result.forwarded && (
              <span className="text-xs text-violet-400">
                轉發自 <span className="font-mono">{formatForwardSource(result.forwarded)}</span>
              </span>
            )}
          </div>

          {detectedMFLinks.length > 0 && (
            <div className="space-y-2 rounded-lg border border-sky-500/40 bg-sky-500/5 p-3 text-xs">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="font-medium text-main">
                  偵測到貼文正文包含 {detectedMFLinks.length} 個 MediaFire 連結
                </p>
                <div className="flex flex-wrap gap-1.5">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => downloadMediaFireFromPost(detectedMFLinks, false)}
                    className="rounded bg-sky-600 px-2.5 py-1 text-white hover:bg-sky-500 disabled:opacity-50"
                  >
                    {busy ? "建立中…" : "一鍵下載 MediaFire"}
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => downloadMediaFireFromPost(detectedMFLinks, true)}
                    className="rounded bg-amber-600 px-2.5 py-1 text-white hover:bg-amber-500 disabled:opacity-50"
                  >
                    下載並自動解壓
                  </button>
                </div>
              </div>
              <ul className="space-y-0.5 font-mono text-[11px] text-soft">
                {detectedMFLinks.map((u) => (
                  <li key={u} className="truncate" title={u}>
                    {u}
                  </li>
                ))}
              </ul>
              <ProxyModeField
                compact
                label="MediaFire 代理模式"
                value={mfProxyMode}
                onChange={setMfProxyMode}
                proxies={proxies}
                proxyID={mfProxyID}
                onProxyIDChange={setMfProxyID}
              />
            </div>
          )}

          {result.forwarded && (
            <div className="flex flex-wrap items-center gap-2 text-xs">
              {canInspectForward ? (
                <>
                  <button
                    onClick={inspectForward}
                    disabled={inspecting || busy}
                    className="rounded border border-violet-500/50 px-2 py-1 text-violet-400 hover:bg-violet-500/10 disabled:opacity-50"
                  >
                    {inspecting ? "反查中…" : "反查原消息與評論區"}
                  </button>
                  <span className="text-dim">
                    原頻道可達（已加入或公開）時，可分析原消息類型、相冊組與原帖評論區。
                  </span>
                </>
              ) : (
                <span className="text-dim">{uninspectableForwardReason(result.forwarded)}</span>
              )}
            </div>
          )}

          {fwdResult && (
            <div className="space-y-2 rounded-lg border border-violet-500/40 bg-panel p-3 text-xs">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="font-medium text-main">反查結果</p>
                {fwdResult.source && (
                  <span className="font-mono text-violet-400">
                    {formatForwardSource(fwdResult.source)}
                  </span>
                )}
              </div>
              {fwdResult.original.found ? (
                <>
                  <p className="text-soft">
                    原消息（<span className="font-mono">{fwdResult.original.peer_ref}</span> #
                    {fwdResult.original.message_id}）：
                    <span>
                      {fwdResult.original.media_type
                        ? mediaTypeLabel(fwdResult.original.media_type)
                        : "無媒體（純文字）"}
                    </span>
                    {fwdResult.original.file_name ? ` · ${fwdResult.original.file_name}` : ""}
                    {fwdResult.original.file_size
                      ? ` · ${humanBytes(fwdResult.original.file_size)}`
                      : ""}
                    {origAlbumCount > 1 && ` · 相冊組共 ${origAlbumCount} 張`}
                  </p>
                  {fwdResult.original.text && (
                    <p className="line-clamp-2 rounded bg-panel2/60 px-2 py-1 text-[11px] text-dim">
                      {fwdResult.original.text}
                    </p>
                  )}
                  {!fwdResult.original.media_type ? (
                    <p className="text-dim">原消息不含媒體（純文字）</p>
                  ) : (
                    <div className="space-y-2">
                      {origAlbumCount > 1 && (
                        <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                          <Checkbox
                            checked={origWholeAlbum}
                            onCheckedChange={(c) => setOrigWholeAlbum(c === true)}
                          />
                          原消息下載整組相冊（共 {origAlbumCount} 張；取消勾選僅下載本條）
                        </label>
                      )}
                      <div className="flex flex-wrap gap-2">
                        <button
                          onClick={downloadOriginal}
                          disabled={busy}
                          className="rounded bg-violet-600 px-2.5 py-1 text-white hover:bg-violet-500 disabled:opacity-50"
                        >
                          {origAlbumCount > 1 && origWholeAlbum
                            ? `下載原消息整組（${origAlbumCount} 個）`
                            : "下載原消息"}
                        </button>
                        {fwdResult.original.media_type === "archive" && (
                          <button
                            onClick={downloadOriginalArchive}
                            disabled={busy}
                            className="rounded bg-amber-600 px-2.5 py-1 text-white hover:bg-amber-500 disabled:opacity-50"
                          >
                            下載原壓縮包並解壓
                          </button>
                        )}
                        {fwdResult.discussion && origCommentIDs.length > 0 && (
                          <button
                            onClick={downloadOriginalAndComments}
                            disabled={busy}
                            className="rounded bg-emerald-600 px-2.5 py-1 text-white hover:bg-emerald-500 disabled:opacity-50"
                          >
                            原消息 + 原帖評論區（單任務）
                          </button>
                        )}
                      </div>
                    </div>
                  )}
                </>
              ) : (
                <p className="text-amber-400">{fwdResult.original.note}</p>
              )}
              {origCommentIDs.length > 0 ? (
                <div className="space-y-1 border-t border-line pt-2">
                  <p className="text-soft">
                    原帖評論區：媒體 {fwdResult.comments?.with_media ?? origCommentIDs.length} 個
                    （{Object.entries(fwdResult.comments?.by_kind ?? {})
                      .map(([k, v]) => `${mediaTypeLabel(k)}×${v}`)
                      .join("、") || "無"}）
                  </p>
                  <button
                    onClick={downloadOriginalComments}
                    disabled={busy}
                    className="rounded bg-sky-600 px-2.5 py-1 text-white hover:bg-sky-500 disabled:opacity-50"
                  >
                    下載原帖評論區媒體（{origCommentIDs.length} 個）
                  </button>
                </div>
              ) : (
                fwdResult.comments_note && (
                  <p className="border-t border-line pt-2 text-dim">{fwdResult.comments_note}</p>
                )
              )}
            </div>
          )}

          <div className="space-y-2">
            <p className="text-xs font-medium text-soft">下載內容（單選）</p>
            <div className="space-y-2">
              {options.map((o) => (
                <label
                  key={o.key}
                  className={`flex gap-3 rounded-lg border p-3 transition ${
                    choice === o.key
                      ? "border-sky-500 bg-sky-500/5"
                      : "border-line bg-panel"
                  } ${
                    o.enabled
                      ? "cursor-pointer hover:bg-panel2"
                      : "cursor-not-allowed opacity-50"
                  }`}
                >
                  <input
                    type="radio"
                    name="download-choice"
                    className="mt-0.5 h-4 w-4 shrink-0 accent-sky-600"
                    checked={choice === o.key}
                    disabled={!o.enabled || busy}
                    onChange={() => setChoice(o.key)}
                  />
                  <span className="min-w-0">
                    <span className="block text-sm text-main">{o.title}</span>
                    <span className="mt-0.5 block text-xs leading-relaxed text-dim">
                      {o.enabled ? o.hint : o.reason}
                    </span>
                  </span>
                </label>
              ))}
            </div>
            {(choice === "message" || choice === "both" || choice === "archive") &&
              albumCount > 1 && (
                <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
                  <Checkbox
                    checked={wholeAlbum}
                    onCheckedChange={(c) => setWholeAlbum(c === true)}
                  />
                  下載整組相冊（共 {albumCount} 張；取消勾選僅下載本條）
                </label>
              )}
          </div>

          <Field
            label="保存資料夾名"
            hint="本機與雲端使用同一個資料夾名；自動上傳時必填，避免檔案直接散落在目標根目錄"
          >
            <input
              className={inputClass}
              placeholder="如 example_channel-1001"
              value={destName}
              onChange={(e) => setDestName(e.target.value)}
            />
          </Field>

          {(choice === "archive" || fwdResult?.original.media_type === "archive") && (
            <ExtractPasswordPicker
              value={pwPicker}
              onChange={setPwPicker}
              passwords={passwords}
            />
          )}

          <div className="space-y-2">
            <label className="block text-sm text-soft">上傳</label>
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
                <div className="space-y-1">
                  <label className="block text-xs text-dim">{meta.label}</label>
                  <input
                    className={`${inputClass} w-full`}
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
            {uploadChoice === "default" && !hasDefaultUploadTarget(defaultTarget) && (
              <p className="text-xs text-dim2">
                尚未設定預設上傳目標——請先於「上傳」頁選擇 Remote 並保存。
              </p>
            )}
            {remotes.length === 0 && (
              <p className="text-xs text-dim2">（無可用 Remote——請檢查 rclone 配置）</p>
            )}
          </div>

          {/* 進階歸檔選項 */}
          <details className="rounded-lg border border-line bg-panel2/40 px-3 py-2 text-xs">
            <summary className="cursor-pointer select-none font-medium text-soft">
              進階歸檔選項（流式直傳、.meta.json、命名模板、衝突策略）
            </summary>
            <div className="mt-3 space-y-2.5">
              <div className="flex flex-wrap gap-4 text-soft">
                <label className="flex cursor-pointer items-center gap-1.5">
                  <Checkbox
                    checked={streamMode}
                    disabled={uploadChoice === "none" || choice === "archive"}
                    onCheckedChange={(c) => setStreamMode(c === true)}
                  />
                  <span>流式直傳雲端（邊下邊傳 rclone rcat，不落盤；需啟用上傳且非解壓任務）</span>
                </label>
                <label className="flex cursor-pointer items-center gap-1.5">
                  <Checkbox
                    checked={saveMetadata}
                    onCheckedChange={(c) => setSaveMetadata(c === true)}
                  />
                  <span>輸出元資料 Sidecar（.meta.json）並同步上傳</span>
                </label>
              </div>
              <div className="grid gap-2 sm:grid-cols-2">
                <input
                  className={inputClass}
                  value={filenameTemplate}
                  onChange={(e) => setFilenameTemplate(e.target.value)}
                  placeholder="檔名模板（留空用全域，如 {date}_{msg_id}_{name}{ext}）"
                />
                <CustomSelect
                  value={conflictPolicy}
                  onValueChange={setConflictPolicy}
                  options={[
                    { value: "", label: "衝突策略：沿用全域預設" },
                    { value: "rename", label: "自動重命名" },
                    { value: "overwrite", label: "覆蓋既有檔案" },
                    { value: "skip", label: "跳過已存在檔案" },
                  ]}
                />
              </div>
            </div>
          </details>

          <NodeTargetField
            value={nodeTarget}
            onChange={setNodeTarget}
            showAccountPicker
          />

          {commentStats && (
            <p className="text-xs text-soft">
              評論區統計：{commentStats.total} 條評論，媒體 {commentStats.with_media} 個
              （{Object.entries(commentStats.by_kind)
                .map(([k, v]) => `${mediaTypeLabel(k)}×${v}`)
                .join("、") || "無"}）
            </p>
          )}

          <div className="flex items-center justify-between gap-3 border-t border-line pt-3">
            <span className="text-xs text-dim">
              {choice === "archive"
                ? "下載後會進入解壓階段（ZIP / 7Z / RAR）"
                : choice === "both"
                  ? "將建立 1 個任務，訊息與評論區媒體落同一資料夾"
                  : choice === "comments"
                    ? "將先掃描評論區，再建立評論媒體任務"
                    : choice
                      ? "僅下載訊息本身的媒體"
                      : "請先選擇要下載的內容"}
            </span>
            {!footerSlot && (
              <button
                onClick={submit}
                disabled={busy || !choice}
                className={`${primaryBtn} shrink-0`}
              >
                {busy ? "建立中…" : "建立下載任務"}
              </button>
            )}
          </div>
        </div>
      )}

      {footerSlot &&
        createPortal(
          <button
            type="button"
            onClick={submit}
            disabled={busy || !result || !choice}
            className={`${primaryBtn} shrink-0`}
          >
            {busy ? "建立中…" : "建立下載任務"}
          </button>,
          footerSlot,
        )}
    </div>
  );
}
