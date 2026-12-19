import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import {
  AlertTriangle,
  CheckCircle2,
  Copy,
  Eye,
  EyeOff,
  FileCode2,
  Pencil,
  PlugZap,
  Plus,
  RefreshCw,
  Server,
  Trash2,
  XCircle,
} from "lucide-react";
import {
  api,
  RcloneConfigSnapshot,
  RcloneRawConfig,
  RcloneRemoteView,
  RcloneTestResult,
} from "../api";
import { ConfirmDialog } from "../components/confirm-dialog";
import { ErrorCodeBadge } from "../components/ErrorCodeBadge";
import Modal, { Field, inputClass, primaryBtn, secondaryBtn } from "../components/Modal";
import { notify } from "../components/toast-provider";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import { Textarea } from "../components/ui/textarea";

// ── 常用 rclone 雲端後端模板定義 ──

interface TemplateField {
  key: string;
  label: string;
  placeholder?: string;
  hint?: string;
  required?: boolean;
  sensitive?: boolean;
  obscure?: boolean;
  multiline?: boolean;
  defaultValue?: string;
}

interface BackendTemplate {
  id: string;
  rcloneType: string;
  label: string;
  badge: string;
  description: string;
  fields: TemplateField[];
}

const BACKEND_TEMPLATES: BackendTemplate[] = [
  {
    id: "s3_r2",
    rcloneType: "s3",
    label: "Cloudflare R2（S3 相容）",
    badge: "Cloudflare R2",
    description: "零出口流量的 S3 相容物件儲存；Endpoint 格式為 https://<account_id>.r2.cloudflarestorage.com",
    fields: [
      { key: "provider", label: "供應商 (provider)", defaultValue: "Cloudflare", placeholder: "Cloudflare" },
      { key: "access_key_id", label: "Access Key ID", sensitive: true, required: true, placeholder: "R2 API Token 的 Access Key ID" },
      { key: "secret_access_key", label: "Secret Access Key", sensitive: true, required: true, placeholder: "R2 API Token 的 Secret Access Key" },
      { key: "endpoint", label: "Endpoint URL", required: true, placeholder: "https://<account_id>.r2.cloudflarestorage.com" },
      { key: "region", label: "區域 (region)", defaultValue: "auto", placeholder: "auto" },
      { key: "no_check_bucket", label: "略過建桶檢查 (no_check_bucket)", defaultValue: "true", placeholder: "true" },
    ],
  },
  {
    id: "s3",
    rcloneType: "s3",
    label: "S3 相容儲存（AWS / MinIO / COS / B2 S3）",
    badge: "S3",
    description: "通用 S3 協定，支援 AWS S3、MinIO、阿里雲 OSS、騰訊雲 COS 等物件儲存。",
    fields: [
      { key: "provider", label: "供應商 (provider)", defaultValue: "Other", placeholder: "AWS / Minio / Cloudflare / Other" },
      { key: "access_key_id", label: "Access Key ID", sensitive: true, required: true },
      { key: "secret_access_key", label: "Secret Access Key", sensitive: true, required: true },
      { key: "endpoint", label: "Endpoint（非 AWS 必填）", placeholder: "https://s3.example.com" },
      { key: "region", label: "區域 (region)", placeholder: "us-east-1" },
      { key: "acl", label: "ACL 權限（選填）", placeholder: "private" },
    ],
  },
  {
    id: "pikpak",
    rcloneType: "pikpak",
    label: "PikPak 網盤",
    badge: "PikPak",
    description: "以帳號密碼登入 PikPak；密碼預設自動經 rclone obscure 混淆後寫入。",
    fields: [
      { key: "user", label: "帳號 / Email (user)", required: true, placeholder: "your@email.com" },
      { key: "pass", label: "密碼 (pass)", sensitive: true, obscure: true, required: true, placeholder: "明文密碼（保存時自動混淆）" },
      { key: "device_id", label: "裝置 ID（選填，登入後 rclone 自動回填）", placeholder: "留空由 rclone 管理" },
      { key: "use_trash", label: "刪除進回收桶 (use_trash)", defaultValue: "true", placeholder: "true / false" },
    ],
  },
  {
    id: "webdav",
    rcloneType: "webdav",
    label: "WebDAV（OpenList / AList / Nextcloud）",
    badge: "WebDAV",
    description: "通用 WebDAV 介面；若使用 OpenList / AList，URL 通常為 https://host/dav。",
    fields: [
      { key: "url", label: "WebDAV 位址 (url)", required: true, placeholder: "https://example.com/dav" },
      { key: "vendor", label: "伺服器類型 (vendor)", defaultValue: "other", placeholder: "other / nextcloud / owncloud / sharepoint" },
      { key: "user", label: "使用者名稱 (user)", placeholder: "username" },
      { key: "pass", label: "密碼 (pass)", sensitive: true, obscure: true, placeholder: "明文密碼（保存時自動混淆）" },
    ],
  },
  {
    id: "drive",
    rcloneType: "drive",
    label: "Google Drive",
    badge: "Google Drive",
    description: "OAuth Token 可在本機執行 `rclone authorize \"drive\"` 後將 JSON 貼入下方 token 欄位。",
    fields: [
      { key: "scope", label: "授權範圍 (scope)", defaultValue: "drive", placeholder: "drive / drive.file" },
      { key: "client_id", label: "Client ID（選填）", placeholder: "自建 OAuth 應用 ID" },
      { key: "client_secret", label: "Client Secret（選填）", sensitive: true },
      { key: "root_folder_id", label: "根資料夾 ID（選填）", placeholder: "限定操作特定資料夾" },
      { key: "token", label: "OAuth Token JSON (token)", sensitive: true, multiline: true, placeholder: "{\"access_token\":\"...\",\"token_type\":\"Bearer\",...}" },
    ],
  },
  {
    id: "onedrive",
    rcloneType: "onedrive",
    label: "Microsoft OneDrive",
    badge: "OneDrive",
    description: "OAuth Token 可透過本機 `rclone authorize \"onedrive\"` 取得並貼入。",
    fields: [
      { key: "drive_type", label: "磁碟類型 (drive_type)", defaultValue: "personal", placeholder: "personal / business / documentLibrary" },
      { key: "drive_id", label: "Drive ID", placeholder: "可由本機 rclone config 取得" },
      { key: "token", label: "OAuth Token JSON (token)", sensitive: true, multiline: true, placeholder: "{\"access_token\":\"...\",...}" },
    ],
  },
  {
    id: "b2",
    rcloneType: "b2",
    label: "Backblaze B2",
    badge: "Backblaze B2",
    description: "原生 Backblaze B2 API（使用 Account ID / Application Key ID 與 Application Key）。",
    fields: [
      { key: "account", label: "Account ID / Key ID (account)", sensitive: true, required: true },
      { key: "key", label: "Application Key (key)", sensitive: true, required: true },
      { key: "hard_delete", label: "永久刪除 (hard_delete)", defaultValue: "false", placeholder: "true / false" },
    ],
  },
  {
    id: "sftp",
    rcloneType: "sftp",
    label: "SFTP / SSH 伺服器",
    badge: "SFTP",
    description: "透過 SSH/SFTP 上傳至遠端伺服器；可用密碼或伺服器本機私鑰檔認證。",
    fields: [
      { key: "host", label: "主機位址 (host)", required: true, placeholder: "sftp.example.com" },
      { key: "port", label: "埠號 (port)", defaultValue: "22", placeholder: "22" },
      { key: "user", label: "帳號 (user)", required: true, placeholder: "root" },
      { key: "pass", label: "密碼 (pass，使用金鑰可留空)", sensitive: true, obscure: true },
      { key: "key_file", label: "私鑰路徑 (key_file，選填)", placeholder: "/etc/tg-archive/id_ed25519" },
    ],
  },
  {
    id: "ftp",
    rcloneType: "ftp",
    label: "FTP / FTPS",
    badge: "FTP",
    description: "傳統 FTP / Explicit TLS 伺服器。",
    fields: [
      { key: "host", label: "主機位址 (host)", required: true, placeholder: "ftp.example.com" },
      { key: "port", label: "埠號 (port)", defaultValue: "21", placeholder: "21" },
      { key: "user", label: "帳號 (user)", required: true },
      { key: "pass", label: "密碼 (pass)", sensitive: true, obscure: true },
      { key: "explicit_tls", label: "啟用 Explicit TLS (explicit_tls)", defaultValue: "true", placeholder: "true / false" },
    ],
  },
  {
    id: "custom",
    rcloneType: "",
    label: "自訂後端（任意 rclone type）",
    badge: "自訂",
    description: "適用於其他 rclone 支援的後端（如 dropbox、box、smb、crypt、union 等），下方自由增減鍵值對。",
    fields: [],
  },
];

function detectTemplateId(remote: RcloneRemoteView): string {
  const t = remote.type.toLowerCase();
  if (t === "s3") {
    const provider = remote.fields.find((f) => f.key === "provider")?.value?.toLowerCase();
    if (provider === "cloudflare") return "s3_r2";
    return "s3";
  }
  const found = BACKEND_TEMPLATES.find((tpl) => tpl.rcloneType === t && tpl.id !== "s3_r2");
  return found ? found.id : "custom";
}

function backendBadgeLabel(remote: RcloneRemoteView): string {
  const tpl = BACKEND_TEMPLATES.find((x) => x.id === detectTemplateId(remote));
  if (tpl && tpl.id !== "custom") return tpl.badge;
  return remote.type || "未知類型";
}

// ── 單個 Remote 可視化新增／編輯彈窗 ──

interface ExtraKV {
  id: number;
  key: string;
  value: string;
  sensitive: boolean;
  hasExisting: boolean;
  obscure: boolean;
}

function RemoteFormModal({
  open,
  mode,
  initial,
  onClose,
  onSaved,
}: {
  open: boolean;
  mode: "create" | "edit" | "duplicate";
  initial?: RcloneRemoteView | null;
  onClose: () => void;
  onSaved: (snap: RcloneConfigSnapshot) => void;
}) {
  const [templateId, setTemplateId] = useState("s3_r2");
  const [name, setName] = useState("");
  const [customType, setCustomType] = useState("");
  const [values, setValues] = useState<Record<string, string>>({});
  const [existingSecrets, setExistingSecrets] = useState<Record<string, boolean>>({});
  const [obscureFlags, setObscureFlags] = useState<Record<string, boolean>>({});
  const [revealed, setRevealed] = useState<Record<string, boolean>>({});
  const [extras, setExtras] = useState<ExtraKV[]>([]);
  const [busy, setBusy] = useState(false);

  const template = useMemo(
    () => BACKEND_TEMPLATES.find((t) => t.id === templateId) ?? BACKEND_TEMPLATES[BACKEND_TEMPLATES.length - 1],
    [templateId],
  );

  // 每次開啟彈窗時依模式初始化欄位
  useEffect(() => {
    if (!open) return;
    setRevealed({});
    if (initial && (mode === "edit" || mode === "duplicate")) {
      const tplId = detectTemplateId(initial);
      const tpl = BACKEND_TEMPLATES.find((t) => t.id === tplId) ?? BACKEND_TEMPLATES[BACKEND_TEMPLATES.length - 1];
      setTemplateId(tplId);
      setName(mode === "duplicate" ? `${initial.name}_copy` : initial.name);
      setCustomType(initial.type);

      const tplKeys = new Set(tpl.fields.map((f) => f.key));
      const nextVals: Record<string, string> = {};
      const nextSecrets: Record<string, boolean> = {};
      const nextObscure: Record<string, boolean> = {};
      const nextExtras: ExtraKV[] = [];

      for (const tf of tpl.fields) {
        if (tf.obscure) nextObscure[tf.key] = true;
      }
      let seq = 1;
      for (const f of initial.fields) {
        if (tplKeys.has(f.key)) {
          nextVals[f.key] = f.sensitive ? "" : f.value;
          if (f.sensitive && f.has_value && mode === "edit") {
            nextSecrets[f.key] = true;
          }
          if (f.obscure) nextObscure[f.key] = true;
        } else {
          nextExtras.push({
            id: seq++,
            key: f.key,
            value: f.sensitive ? "" : f.value,
            sensitive: f.sensitive,
            hasExisting: f.sensitive && f.has_value && mode === "edit",
            obscure: f.obscure,
          });
        }
      }
      setValues(nextVals);
      setExistingSecrets(nextSecrets);
      setObscureFlags(nextObscure);
      setExtras(nextExtras);
    } else {
      const tpl = BACKEND_TEMPLATES[0];
      setTemplateId(tpl.id);
      setName("");
      setCustomType(tpl.rcloneType);
      const nextVals: Record<string, string> = {};
      const nextObscure: Record<string, boolean> = {};
      for (const tf of tpl.fields) {
        if (tf.defaultValue) nextVals[tf.key] = tf.defaultValue;
        if (tf.obscure) nextObscure[tf.key] = true;
      }
      setValues(nextVals);
      setExistingSecrets({});
      setObscureFlags(nextObscure);
      setExtras([]);
    }
  }, [open, mode, initial]);

  const handleTemplateChange = (nextId: string) => {
    setTemplateId(nextId);
    const tpl = BACKEND_TEMPLATES.find((t) => t.id === nextId);
    if (!tpl) return;
    if (tpl.rcloneType) {
      setCustomType(tpl.rcloneType);
    }
    setValues((prev) => {
      const merged = { ...prev };
      for (const tf of tpl.fields) {
        if (tf.defaultValue && !merged[tf.key]) {
          merged[tf.key] = tf.defaultValue;
        }
      }
      return merged;
    });
    setObscureFlags((prev) => {
      const merged = { ...prev };
      for (const tf of tpl.fields) {
        if (tf.obscure && merged[tf.key] === undefined) {
          merged[tf.key] = true;
        }
      }
      return merged;
    });
  };

  const addExtra = () => {
    setExtras((prev) => [
      ...prev,
      { id: Date.now() + Math.random(), key: "", value: "", sensitive: false, hasExisting: false, obscure: false },
    ]);
  };

  const updateExtra = (id: number, patch: Partial<ExtraKV>) => {
    setExtras((prev) => prev.map((it) => (it.id === id ? { ...it, ...patch } : it)));
  };

  const removeExtra = (id: number) => {
    setExtras((prev) => prev.filter((it) => it.id !== id));
  };

  const submit = async () => {
    const trimmedName = name.trim();
    const rcloneType = (template.id === "custom" ? customType : template.rcloneType).trim();
    if (!trimmedName) {
      notify.error("請輸入 Remote 名稱");
      return;
    }
    if (!rcloneType) {
      notify.error("請輸入 rclone 後端類型（type）");
      return;
    }

    // 組裝 fields、keep_secrets 與 obscure_keys
    const fields: { key: string; value: string }[] = [];
    const keepSecrets: string[] = [];
    const obscureKeys: string[] = [];

    for (const tf of template.fields) {
      const val = (values[tf.key] ?? "").trim();
      if (val === "") {
        if (existingSecrets[tf.key]) {
          fields.push({ key: tf.key, value: "" });
          keepSecrets.push(tf.key);
        } else if (tf.required) {
          notify.error(`請填寫必填欄位：${tf.label}`);
          return;
        }
        continue;
      }
      fields.push({ key: tf.key, value: val });
      if (tf.obscure && obscureFlags[tf.key]) {
        obscureKeys.push(tf.key);
      }
    }

    for (const ex of extras) {
      const k = ex.key.trim();
      const v = ex.value.trim();
      if (!k) continue;
      if (v === "") {
        if (ex.hasExisting) {
          fields.push({ key: k, value: "" });
          keepSecrets.push(k);
        }
        continue;
      }
      fields.push({ key: k, value: v });
      if (ex.obscure) {
        obscureKeys.push(k);
      }
    }

    setBusy(true);
    try {
      let snap: RcloneConfigSnapshot;
      if (mode === "edit" && initial) {
        snap = await api.put<RcloneConfigSnapshot>(
          `/api/rclone/config/remotes/${encodeURIComponent(initial.name)}`,
          {
            name: trimmedName,
            type: rcloneType,
            fields,
            keep_secrets: keepSecrets,
            obscure_keys: obscureKeys,
          },
        );
        notify.success(`已更新 Remote「${trimmedName}」`);
      } else {
        snap = await api.post<RcloneConfigSnapshot>("/api/rclone/config/remotes", {
          name: trimmedName,
          type: rcloneType,
          fields,
          obscure_keys: obscureKeys,
        });
        notify.success(`已新增 Remote「${trimmedName}」`);
      }
      onSaved(snap);
      onClose();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const title =
    mode === "edit"
      ? `編輯 Remote：${initial?.name ?? ""}`
      : mode === "duplicate"
        ? `複製並建立 Remote`
        : "新增 rclone Remote";

  return (
    <Modal
      open={open}
      onClose={() => !busy && onClose()}
      title={title}
      subtitle="配置將以 0600 權限原子寫入 rclone.conf 並自動建立 .bak 備份，保存後即時生效"
      size="lg"
      footer={
        <>
          <button type="button" className={secondaryBtn} disabled={busy} onClick={onClose}>
            取消
          </button>
          <button type="button" className={primaryBtn} disabled={busy} onClick={submit}>
            {busy ? "保存中…" : mode === "edit" ? "保存變更" : "建立 Remote"}
          </button>
        </>
      }
    >
      <div className="space-y-4">
        {mode === "duplicate" && (
          <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-soft">
            基於安全考量，複製 Remote 時不會複製原本的敏感金鑰／密碼，請重新填入相關憑證欄位。
          </div>
        )}

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field
            label="Remote 名稱 *"
            hint={
              mode === "edit"
                ? "僅允許英數、底線、點與連字號；若改名且為預設目標將同步更新"
                : "例如 R2、gdrive、pikpak（不可用 '-' 開頭）"
            }
          >
            <input
              className={inputClass}
              placeholder="例如 R2"
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </Field>

          <Field label="雲端類型模板" hint={template.description}>
            <CustomSelect
              value={templateId}
              onValueChange={handleTemplateChange}
              options={BACKEND_TEMPLATES.map((t) => ({ value: t.id, label: t.label }))}
            />
          </Field>
        </div>

        {template.id === "custom" && (
          <Field label="rclone 後端類型（type）*" hint="與 rclone 官方後端名稱一致，如 dropbox、smb、crypt、union">
            <input
              className={inputClass}
              placeholder="例如 dropbox"
              value={customType}
              onChange={(e) => setCustomType(e.target.value)}
            />
          </Field>
        )}

        {template.fields.length > 0 && (
          <div className="space-y-3 rounded-lg border border-line bg-panel2/40 p-3">
            <div className="text-xs font-medium text-soft">主要參數</div>
            {template.fields.map((tf) => {
              const isExistingSecret = !!existingSecrets[tf.key];
              const placeholder = isExistingSecret
                ? "已保存（留空保留原值，輸入新值則覆蓋）"
                : tf.placeholder ?? "";
              const isRevealed = !!revealed[tf.key];
              return (
                <div key={tf.key} className="space-y-1.5">
                  <div className="flex items-center justify-between">
                    <label className="text-xs font-medium text-soft">
                      {tf.label}
                      {tf.required && !isExistingSecret && (
                        <span className="ml-1 text-red-400">*</span>
                      )}
                    </label>
                    <span className="font-mono text-[11px] text-dim">{tf.key}</span>
                  </div>

                  {tf.multiline ? (
                    <Textarea
                      rows={3}
                      className="font-mono text-xs"
                      placeholder={placeholder}
                      value={values[tf.key] ?? ""}
                      onChange={(e) =>
                        setValues((prev) => ({ ...prev, [tf.key]: e.target.value }))
                      }
                    />
                  ) : (
                    <div className="relative flex items-center gap-1.5">
                      <input
                        type={tf.sensitive && !isRevealed ? "password" : "text"}
                        autoComplete="off"
                        className={`${inputClass} ${tf.sensitive ? "pr-9" : ""}`}
                        placeholder={placeholder}
                        value={values[tf.key] ?? ""}
                        onChange={(e) =>
                          setValues((prev) => ({ ...prev, [tf.key]: e.target.value }))
                        }
                      />
                      {tf.sensitive && (
                        <button
                          type="button"
                          onClick={() =>
                            setRevealed((prev) => ({ ...prev, [tf.key]: !prev[tf.key] }))
                          }
                          className="absolute right-2 rounded p-1 text-dim hover:text-main"
                          aria-label={isRevealed ? "隱藏明文" : "顯示明文"}
                        >
                          {isRevealed ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
                        </button>
                      )}
                    </div>
                  )}

                  {tf.obscure && (
                    <label className="flex cursor-pointer items-center gap-2 text-xs text-dim">
                      <Checkbox
                        checked={!!obscureFlags[tf.key]}
                        onCheckedChange={(v) =>
                          setObscureFlags((prev) => ({ ...prev, [tf.key]: v === true }))
                        }
                      />
                      <span>透過 rclone obscure 自動混淆密碼（若貼入已混淆字串請取消勾選）</span>
                    </label>
                  )}
                  {tf.hint && <p className="text-[11px] text-dim">{tf.hint}</p>}
                </div>
              );
            })}
          </div>
        )}

        {/* 自訂額外 Key-Value 參數區（支援任何進階或非模板內鍵） */}
        <div className="space-y-2 rounded-lg border border-line bg-panel2/30 p-3">
          <div className="flex items-center justify-between">
            <div>
              <div className="text-xs font-medium text-soft">進階／自訂參數</div>
              <p className="text-[11px] text-dim">
                可自由增減 rclone 支援的任意鍵值對（例如 chunk_size、upload_cutoff、force_path_style）。
              </p>
            </div>
            <Button size="sm" variant="secondary" onPress={addExtra}>
              <Plus className="h-3.5 w-3.5" />
              <span>新增參數</span>
            </Button>
          </div>

          {extras.length === 0 ? (
            <p className="py-1 text-xs text-dim">尚無額外參數。</p>
          ) : (
            <div className="space-y-2">
              {extras.map((ex) => (
                <div key={ex.id} className="flex flex-wrap items-center gap-2">
                  <Input
                    className="w-40 font-mono text-xs"
                    placeholder="鍵名 (key)"
                    value={ex.key}
                    onChange={(e) => updateExtra(ex.id, { key: e.target.value })}
                  />
                  <Input
                    type={ex.sensitive ? "password" : "text"}
                    className="min-w-[180px] flex-1 font-mono text-xs"
                    placeholder={
                      ex.hasExisting
                        ? "已保存（留空保留原值）"
                        : "值 (value)"
                    }
                    value={ex.value}
                    onChange={(e) => updateExtra(ex.id, { value: e.target.value })}
                  />
                  <label className="flex cursor-pointer items-center gap-1.5 text-[11px] text-dim">
                    <Checkbox
                      checked={ex.obscure}
                      onCheckedChange={(v) => updateExtra(ex.id, { obscure: v === true })}
                    />
                    <span>混淆</span>
                  </label>
                  <Button
                    size="sm"
                    variant="ghost"
                    isIconOnly
                    aria-label="移除參數"
                    onPress={() => removeExtra(ex.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5 text-dim" />
                  </Button>
                </div>
              ))}
            </div>
          )}
        </div>
      </div>
    </Modal>
  );
}

// ── 進階原始 INI 編輯彈窗 ──

function RawIniModal({
  open,
  onClose,
  onSaved,
}: {
  open: boolean;
  onClose: () => void;
  onSaved: (snap: RcloneConfigSnapshot) => void;
}) {
  const [content, setContent] = useState("");
  const [configPath, setConfigPath] = useState("");
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  // 僅在彈窗開啟時讀取一次原始 INI；絕不依賴父層回調引用，避免背景輪詢把使用者編輯內容清空。
  useEffect(() => {
    if (!open) return;
    let alive = true;
    setLoading(true);
    api
      .get<RcloneRawConfig>("/api/rclone/config/raw")
      .then((res) => {
        if (!alive) return;
        setContent(res.content ?? "");
        setConfigPath(res.config_path ?? "");
      })
      .catch((e: any) => {
        if (!alive) return;
        notify.error(e.message);
        onCloseRef.current();
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [open]);

  const save = async () => {
    setSaving(true);
    try {
      const snap = await api.put<RcloneConfigSnapshot>("/api/rclone/config/raw", {
        content,
      });
      notify.success("已保存原始 rclone.conf 並自動備份舊檔");
      onSaved(snap);
      onClose();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal
      open={open}
      onClose={() => !saving && onClose()}
      title="編輯原始 rclone.conf（INI 模式）"
      subtitle={configPath || "直接編輯完整 INI 內容，適合批次貼入 OAuth Token 或多組配置"}
      size="xl"
      footer={
        <>
          <button type="button" className={secondaryBtn} disabled={saving} onClick={onClose}>
            取消
          </button>
          <button type="button" className={primaryBtn} disabled={loading || saving} onClick={save}>
            {saving ? "校驗並保存中…" : "驗證並保存"}
          </button>
        </>
      }
    >
      <div className="space-y-3">
        <div className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-soft">
          此視窗顯示完整明文／混淆憑證，請注意周圍螢幕隱私。保存前伺服器會檢查 INI 語法並自動備份原檔至 <code className="font-mono">.bak</code>。
        </div>
        {loading ? (
          <div className="py-12 text-center text-sm text-dim">讀取配置檔中…</div>
        ) : (
          <Textarea
            rows={18}
            spellCheck={false}
            className="font-mono text-xs leading-relaxed"
            placeholder={"[R2]\ntype = s3\nprovider = Cloudflare\n..."}
            value={content}
            onChange={(e) => setContent(e.target.value)}
          />
        )}
      </div>
    </Modal>
  );
}

// ── 主元件：可視化 rclone 配置編輯器 ──

export default function RcloneConfigEditor({
  onChanged,
}: {
  onChanged?: () => void;
}) {
  const [snap, setSnap] = useState<RcloneConfigSnapshot | null>(null);
  const [loading, setLoading] = useState(true);
  const [formOpen, setFormOpen] = useState(false);
  const [formMode, setFormMode] = useState<"create" | "edit" | "duplicate">("create");
  const [editing, setEditing] = useState<RcloneRemoteView | null>(null);
  const [rawOpen, setRawOpen] = useState(false);
  const [deleting, setDeleting] = useState<RcloneRemoteView | null>(null);
  const [deleteBusy, setDeleteBusy] = useState(false);
  const [testing, setTesting] = useState<Record<string, boolean>>({});
  const [testResults, setTestResults] = useState<Record<string, RcloneTestResult>>({});

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const data = await api.get<RcloneConfigSnapshot>("/api/rclone/config");
      setSnap(data);
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const handleSaved = (next: RcloneConfigSnapshot) => {
    setSnap(next);
    setTestResults({});
    onChanged?.();
  };

  const closeForm = useCallback(() => setFormOpen(false), []);
  const closeRaw = useCallback(() => setRawOpen(false), []);

  const openCreate = () => {
    setFormMode("create");
    setEditing(null);
    setFormOpen(true);
  };

  const openEdit = (r: RcloneRemoteView) => {
    setFormMode("edit");
    setEditing(r);
    setFormOpen(true);
  };

  const openDuplicate = (r: RcloneRemoteView) => {
    setFormMode("duplicate");
    setEditing(r);
    setFormOpen(true);
  };

  const confirmDelete = async () => {
    if (!deleting) return;
    setDeleteBusy(true);
    try {
      const next = await api.del<RcloneConfigSnapshot>(
        `/api/rclone/config/remotes/${encodeURIComponent(deleting.name)}`,
      );
      notify.success(`已刪除 Remote「${deleting.name}」`);
      setDeleting(null);
      handleSaved(next);
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setDeleteBusy(false);
    }
  };

  const runTest = async (remoteName: string) => {
    setTesting((prev) => ({ ...prev, [remoteName]: true }));
    try {
      const res = await api.post<RcloneTestResult>(
        `/api/rclone/config/remotes/${encodeURIComponent(remoteName)}/test`,
      );
      setTestResults((prev) => ({ ...prev, [remoteName]: res }));
      if (res.ok) {
        notify.success(
          `Remote「${remoteName}」連線正常（${res.latency_ms} ms，頂層 ${res.entries} 項）`,
        );
      } else {
        notify.error(`Remote「${remoteName}」連線失敗：${res.error || "未知錯誤"}`);
      }
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setTesting((prev) => ({ ...prev, [remoteName]: false }));
    }
  };

  const editable = !!snap?.editable;
  const remotes = snap?.remotes ?? [];

  return (
    <Card className="border border-line bg-panel">
      <Card.Header className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <Card.Title className="flex items-center gap-2 text-sm font-medium">
            <Server className="h-4 w-4 text-dim" />
            <span>rclone 配置管理（可視化編輯器）</span>
          </Card.Title>
          <Card.Description className="mt-0.5 text-xs text-dim">
            {snap?.config_path ? (
              <>
                配置檔：<code className="font-mono text-soft">{snap.config_path}</code>
                {!snap.exists && "（尚未建立，新增首個 Remote 時自動建立）"}
              </>
            ) : (
              "管理雲端 Remote 連線參數與連通性測試；敏感憑證自動脫敏並支援 rclone obscure 混淆。"
            )}
          </Card.Description>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" variant="primary" isDisabled={!editable} onPress={openCreate}>
            <Plus className="h-3.5 w-3.5" />
            <span>新增 Remote</span>
          </Button>
          <Button
            size="sm"
            variant="secondary"
            isDisabled={!editable}
            onPress={() => setRawOpen(true)}
          >
            <FileCode2 className="h-3.5 w-3.5" />
            <span>原始 INI</span>
          </Button>
          <Button size="sm" variant="secondary" isDisabled={loading} onPress={load}>
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            <span>重整</span>
          </Button>
        </div>
      </Card.Header>

      <Card.Content className="space-y-3 p-4 text-sm">
        {snap?.notice && (
          <div className="flex items-start gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-soft">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
            <span>{snap.notice}</span>
          </div>
        )}

        {loading && !snap ? (
          <div className="py-8 text-center text-xs text-dim">載入 rclone 配置中…</div>
        ) : remotes.length === 0 ? (
          <div className="rounded-lg border border-dashed border-line py-8 text-center text-xs text-dim">
            尚未設定任何 rclone Remote。
            {editable && "點右上角「新增 Remote」或「原始 INI」即可快速建立雲端目標。"}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
            {remotes.map((r) => {
              const res = testResults[r.name];
              const isTesting = !!testing[r.name];
              return (
                <div
                  key={r.name}
                  className="flex min-w-0 flex-col justify-between overflow-hidden rounded-xl border border-line bg-panel2/40 p-3.5"
                >
                  <div className="min-w-0 space-y-2.5">
                    <div className="flex min-w-0 items-start justify-between gap-2">
                      <div className="min-w-0 flex-1">
                        <div className="flex min-w-0 items-center gap-2">
                          <span className="min-w-0 truncate font-mono text-sm font-semibold text-main">
                            {r.name}
                          </span>
                          <span className="shrink-0 rounded-md border border-line bg-panel px-1.5 py-0.5 text-[11px] text-soft">
                            {backendBadgeLabel(r)}
                          </span>
                        </div>
                        <div className="mt-0.5 truncate font-mono text-[11px] text-dim">
                          type = {r.type || "-"}
                        </div>
                      </div>
                    </div>

                    {/* 脫敏參數預覽（最多顯示 6 項；強制 min-w-0 杜絕長字串撐爆 Grid 欄位） */}
                    {r.fields.length > 0 && (
                      <dl className="min-w-0 space-y-1 overflow-hidden rounded-lg bg-panel/80 p-2.5 text-xs">
                        {r.fields.slice(0, 6).map((f) => (
                          <div key={f.key} className="flex min-w-0 items-center justify-between gap-3">
                            <dt className="max-w-[42%] shrink-0 truncate font-mono text-[11px] text-dim" title={f.key}>
                              {f.key}
                            </dt>
                            <dd className="min-w-0 flex-1 truncate text-right font-mono text-[11px] text-soft">
                              {f.sensitive ? (
                                <span className="text-dim">••••••••（已設定）</span>
                              ) : (
                                <span title={f.value}>{f.value || "-"}</span>
                              )}
                            </dd>
                          </div>
                        ))}
                        {r.fields.length > 6 && (
                          <div className="pt-0.5 text-[11px] text-dim">
                            …其餘 {r.fields.length - 6} 個參數（點編輯查看）
                          </div>
                        )}
                      </dl>
                    )}

                    {/* 連通性測試結果 */}
                    {res && (
                      <div
                        className={`flex items-start gap-1.5 rounded-lg px-2.5 py-1.5 text-xs ${
                          res.ok
                            ? "border border-emerald-500/30 bg-emerald-500/10 text-emerald-400"
                            : "border border-red-500/30 bg-red-500/10 text-red-400"
                        }`}
                      >
                        {res.ok ? (
                          <>
                            <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            <span>
                              連線成功 · {res.latency_ms} ms · 頂層 {res.entries} 個項目
                            </span>
                          </>
                        ) : (
                          <>
                            <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            <div className="min-w-0 space-y-1">
                              {res.error_code && (
                                <ErrorCodeBadge code={res.error_code} compact />
                              )}
                              <div className="break-all">
                                連線失敗（{res.latency_ms} ms）：{res.error || "未知錯誤"}
                              </div>
                            </div>
                          </>
                        )}
                      </div>
                    )}
                  </div>

                  {/* 操作列 */}
                  <div className="mt-3 flex flex-wrap items-center gap-1.5 border-t border-line/60 pt-2.5">
                    <Button
                      size="sm"
                      variant="secondary"
                      isDisabled={isTesting}
                      onPress={() => runTest(r.name)}
                    >
                      <PlugZap className="h-3.5 w-3.5" />
                      <span>{isTesting ? "測試中…" : "測試連線"}</span>
                    </Button>
                    <Button
                      size="sm"
                      variant="secondary"
                      isDisabled={!editable}
                      onPress={() => openEdit(r)}
                    >
                      <Pencil className="h-3.5 w-3.5" />
                      <span>編輯</span>
                    </Button>
                    <Button
                      size="sm"
                      variant="secondary"
                      isDisabled={!editable}
                      onPress={() => openDuplicate(r)}
                    >
                      <Copy className="h-3.5 w-3.5" />
                      <span>複製</span>
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      isDisabled={!editable}
                      onPress={() => setDeleting(r)}
                    >
                      <Trash2 className="h-3.5 w-3.5 text-red-400" />
                      <span className="text-red-400">刪除</span>
                    </Button>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </Card.Content>

      <RemoteFormModal
        open={formOpen}
        mode={formMode}
        initial={editing}
        onClose={closeForm}
        onSaved={handleSaved}
      />

      <RawIniModal
        open={rawOpen}
        onClose={closeRaw}
        onSaved={handleSaved}
      />

      <ConfirmDialog
        open={!!deleting}
        title={`刪除 Remote「${deleting?.name ?? ""}」`}
        description="將從 rclone.conf 移除此 Remote 區段（會自動保留 .bak 備份）。若有既有任務或頻道監聽仍指向此名稱，後續上傳將失敗。"
        confirmLabel="確認刪除"
        busy={deleteBusy}
        onConfirm={confirmDelete}
        onClose={() => setDeleting(null)}
      />
    </Card>
  );
}
