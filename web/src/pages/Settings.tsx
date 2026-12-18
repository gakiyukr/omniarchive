import { useCallback, useEffect, useState } from "react";
import { RefreshCw } from "lucide-react";
import { api } from "../api";
import { StatusChip } from "../components/chip";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import { Textarea } from "../components/ui/textarea";
import { navigatePath, parseRoute, subscribeRoute } from "../lib/router";
import { cn } from "../lib/utils";

interface SettingsView {
  upload: { config_mode: string; transfers: number; bwlimit: string };
  extract: { sevenzip_path: string; max_extract_size: number; max_file_count: number };
  limits: {
    download_workers: number;
    min_free_space_mb: number;
    events_retention_days: number;
  };
  telegram: { credentials_set: boolean };
  archive: {
    save_metadata: boolean;
    filename_template: string;
    conflict_policy: string;
  };
  relay: {
    channel_id: string;
    min_size_mb: number;
    keep_messages: boolean;
  };
  external: {
    ytdlp_path: string;
    ytdlp_proxies: string;
    aria2_rpc_url: string;
    aria2_has_secret: boolean;
    mediafire_proxy: string;
    mediafire_proxy_download: boolean;
  };
}

type SectionKey =
  | "core"
  | "archive"
  | "rclone"
  | "extract"
  | "aria2"
  | "ytdlp"
  | "mediafire"
  | "telegram";

const SECTIONS: { key: SectionKey; label: string }[] = [
  { key: "core", label: "核心" },
  { key: "archive", label: "歸檔與元資料" },
  { key: "rclone", label: "上傳（rclone）" },
  { key: "extract", label: "解壓（7zz）" },
  { key: "aria2", label: "Aria2" },
  { key: "ytdlp", label: "yt-dlp" },
  { key: "mediafire", label: "MediaFire" },
  { key: "telegram", label: "Telegram 憑證" },
];

function sectionFromURL(): SectionKey {
  const seg = parseRoute(window.location.pathname).subPath.split("/")[0]?.toLowerCase() as
    | SectionKey
    | undefined;
  return seg && SECTIONS.some((s) => s.key === seg) ? seg : "core";
}

function SettingField({
  label,
  hint,
  spanFull = false,
  children,
}: {
  label: string;
  hint?: string;
  spanFull?: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className={cn("min-w-0 space-y-1.5", spanFull && "md:col-span-2")}>
      <label className="block text-xs font-medium text-main">{label}</label>
      {children}
      {hint && <p className="text-[11px] leading-relaxed text-dim">{hint}</p>}
    </div>
  );
}

// 仿 SaveAny-Bot 雙欄設定頁：左側分組導覽 + 右側卡片雙欄表單 + 統一受控草稿與「保存」按鈕。
export default function SettingsPage() {
  const [section, setSection] = useState<SectionKey>(sectionFromURL);
  const [settings, setSettings] = useState<SettingsView | null>(null);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  // 全數改為受控草稿 State，杜絕失焦保存失敗或後端正規化後輸入框不同步
  const [draft, setDraft] = useState({
    download_workers: "3",
    min_free_space_mb: "1024",
    events_retention_days: "30",
    relay_channel_id: "",
    relay_min_size_mb: "50",
    relay_keep_messages: false,

    save_metadata: false,
    filename_template: "",
    conflict_policy: "rename",

    config_mode: "user_config",
    transfers: "4",
    bwlimit: "",

    sevenzip_path: "7zz",
    max_extract_size: "10737418240",
    max_file_count: "10000",

    aria2_rpc_url: "",
    aria2_secret: "",

    ytdlp_path: "yt-dlp",
    ytdlp_proxies: "",

    mediafire_proxy: "",
    mediafire_proxy_download: false,
  });

  useEffect(() => {
    return subscribeRoute(() => setSection(sectionFromURL()));
  }, []);

  const hydrate = (s: SettingsView) => {
    setSettings(s);
    setDraft({
      download_workers: String(s.limits.download_workers),
      min_free_space_mb: String(s.limits.min_free_space_mb),
      events_retention_days: String(s.limits.events_retention_days),
      relay_channel_id: s.relay?.channel_id ?? "",
      relay_min_size_mb: String(s.relay?.min_size_mb ?? 50),
      relay_keep_messages: Boolean(s.relay?.keep_messages),

      save_metadata: Boolean(s.archive?.save_metadata),
      filename_template: s.archive?.filename_template ?? "",
      conflict_policy: s.archive?.conflict_policy || "rename",

      config_mode: s.upload.config_mode || "user_config",
      transfers: String(s.upload.transfers),
      bwlimit: s.upload.bwlimit ?? "",

      sevenzip_path: s.extract.sevenzip_path ?? "",
      max_extract_size: String(s.extract.max_extract_size),
      max_file_count: String(s.extract.max_file_count),

      aria2_rpc_url: s.external?.aria2_rpc_url ?? "",
      aria2_secret: "",

      ytdlp_path: s.external?.ytdlp_path ?? "yt-dlp",
      ytdlp_proxies: s.external?.ytdlp_proxies ?? "",

      mediafire_proxy: s.external?.mediafire_proxy ?? "",
      mediafire_proxy_download: Boolean(s.external?.mediafire_proxy_download),
    });
  };

  const loadSettings = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const s = await api.get<SettingsView>("/api/settings");
      hydrate(s);
    } catch (e: any) {
      setError(e.message || "讀取設定失敗");
      notify.error(e.message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadSettings();
  }, [loadSettings]);

  const switchSection = (next: SectionKey) => {
    setSection(next);
    navigatePath(`/settings/${next}`);
  };

  const parseIntStrict = (raw: string, label: string): number | null => {
    const trimmed = raw.trim();
    if (trimmed === "" || !/^-?\d+$/.test(trimmed)) {
      notify.error(`「${label}」必須為有效整數`);
      return null;
    }
    return Number(trimmed);
  };

  const saveCurrentSection = async () => {
    const payload: Record<string, unknown> = {};
    switch (section) {
      case "core": {
        const workers = parseIntStrict(draft.download_workers, "任務併發數");
        const minSpace = parseIntStrict(draft.min_free_space_mb, "最低磁碟空間");
        const retention = parseIntStrict(draft.events_retention_days, "事件保留天數");
        const relayMin = parseIntStrict(draft.relay_min_size_mb, "Relay 最小檔案大小");
        if (workers === null || minSpace === null || retention === null || relayMin === null) {
          return;
        }
        payload["limits.download_workers"] = workers;
        payload["limits.min_free_space_mb"] = minSpace;
        payload["limits.events_retention_days"] = retention;
        payload["relay.channel_id"] = draft.relay_channel_id.trim();
        payload["relay.min_size_mb"] = relayMin;
        payload["relay.keep_messages"] = String(draft.relay_keep_messages);
        break;
      }
      case "archive": {
        payload["archive.save_metadata"] = String(draft.save_metadata);
        payload["archive.filename_template"] = draft.filename_template.trim();
        payload["archive.conflict_policy"] = draft.conflict_policy;
        break;
      }
      case "rclone": {
        const transfers = parseIntStrict(draft.transfers, "並傳檔案數");
        if (transfers === null) return;
        payload["upload.config_mode"] = draft.config_mode;
        payload["upload.transfers"] = transfers;
        payload["upload.bwlimit"] = draft.bwlimit.trim();
        break;
      }
      case "extract": {
        const maxBytes = parseIntStrict(draft.max_extract_size, "解壓總大小上限");
        const maxFiles = parseIntStrict(draft.max_file_count, "檔案數上限");
        if (maxBytes === null || maxFiles === null) return;
        payload["extract.sevenzip_path"] = draft.sevenzip_path.trim();
        payload["extract.max_extract_size"] = maxBytes;
        payload["extract.max_file_count"] = maxFiles;
        break;
      }
      case "aria2": {
        payload["aria2.rpc_url"] = draft.aria2_rpc_url.trim();
        if (draft.aria2_secret.trim() !== "") {
          payload["aria2.secret"] = draft.aria2_secret.trim();
        }
        break;
      }
      case "ytdlp": {
        payload["ytdlp.path"] = draft.ytdlp_path.trim();
        payload["ytdlp.proxies"] = draft.ytdlp_proxies;
        break;
      }
      case "mediafire": {
        payload["mediafire.proxy"] = draft.mediafire_proxy.trim();
        payload["mediafire.proxy_download"] = String(draft.mediafire_proxy_download);
        break;
      }
      default:
        return;
    }

    setSaving(true);
    try {
      const fresh = await api.put<SettingsView>("/api/settings", payload);
      hydrate(fresh);
      notify.success("設定已保存");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  const clearAria2Secret = async () => {
    setSaving(true);
    try {
      const fresh = await api.put<SettingsView>("/api/settings", { "aria2.secret": "" });
      hydrate(fresh);
      notify.success("已清除 Aria2 RPC Secret");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  const currentSectionMeta = SECTIONS.find((s) => s.key === section)!;

  return (
    <div className="space-y-6">
      {/* 頁面大標題 + 右上角重新載入 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight text-main">設定</h1>
        <Button size="sm" variant="secondary" isDisabled={loading} onPress={loadSettings}>
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          <span>重新載入</span>
        </Button>
      </div>

      {error && !settings ? (
        <Card>
          <Card.Content className="py-8 text-center text-sm text-red-500">
            {error}
          </Card.Content>
        </Card>
      ) : !settings ? (
        <p className="text-sm text-dim">載入設定中…</p>
      ) : (
        <div className="flex flex-col gap-6 md:flex-row md:items-start">
          {/* 左側固定子分頁清單（仿 SaveAny-Bot 設定頁） */}
          <aside className="flex shrink-0 gap-1 overflow-x-auto pb-1 md:w-44 md:flex-col md:overflow-visible md:pb-0">
            {SECTIONS.map((item) => {
              const active = section === item.key;
              return (
                <a
                  key={item.key}
                  href={`/settings/${item.key}`}
                  onClick={(e) => {
                    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                      return;
                    }
                    e.preventDefault();
                    switchSection(item.key);
                  }}
                  className={cn(
                    "whitespace-nowrap rounded-lg px-3 py-2 text-sm transition-colors",
                    active
                      ? "border border-line bg-panel font-medium text-main shadow-2xs"
                      : "text-soft hover:bg-panel2/70 hover:text-main",
                  )}
                >
                  {item.label}
                </a>
              );
            })}
          </aside>

          {/* 右側單一大卡片內容區 */}
          <Card className="min-w-0 flex-1">
            <Card.Header className="border-b border-line/70 pb-4">
              <Card.Title className="text-base font-semibold">
                {currentSectionMeta.label}
              </Card.Title>
            </Card.Header>

            <Card.Content className="pt-5">
              {section === "core" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="任務併發數"
                    hint="同時處理的任務數；修改後需於「系統」頁重啟進程生效。"
                  >
                    <Input
                      type="number"
                      value={draft.download_workers}
                      onChange={(e) =>
                        setDraft({ ...draft, download_workers: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="最低磁碟可用空間（MB）"
                    hint="低於此閾值時任務自動暫停（非失敗），騰出空間後可無損恢復。"
                  >
                    <Input
                      type="number"
                      value={draft.min_free_space_mb}
                      onChange={(e) =>
                        setDraft({ ...draft, min_free_space_mb: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="事件日誌保留天數"
                    hint="超過天數的系統事件記錄將定期清理，維持 SQLite 輕量。"
                  >
                    <Input
                      type="number"
                      value={draft.events_retention_days}
                      onChange={(e) =>
                        setDraft({ ...draft, events_retention_days: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="Relay 最小檔案大小（MB）"
                    hint="小於此門檻的檔案不使用輔助 Helper Bots 分塊加速，預設 50 MB。"
                  >
                    <Input
                      type="number"
                      value={draft.relay_min_size_mb}
                      onChange={(e) =>
                        setDraft({ ...draft, relay_min_size_mb: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="中轉頻道 ID（Relay Channel）"
                    hint="私有中轉頻道 ID（如 -1001234567890）；需將 Helper Bots 加入為管理員。"
                    spanFull
                  >
                    <Input
                      value={draft.relay_channel_id}
                      onChange={(e) =>
                        setDraft({ ...draft, relay_channel_id: e.target.value })
                      }
                      placeholder="-1001234567890"
                    />
                  </SettingField>

                  <div className="md:col-span-2">
                    <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                      <Checkbox
                        checked={draft.relay_keep_messages}
                        onCheckedChange={(c) =>
                          setDraft({ ...draft, relay_keep_messages: c })
                        }
                      />
                      <span>下載完成後保留中轉頻道內的轉發訊息（預設自動清理）</span>
                    </label>
                  </div>
                </div>
              )}

              {section === "archive" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="同名檔案衝突策略"
                    hint="控制本機落地與 Rclone 上傳遇到同名檔案時的處理行為（即時生效）。"
                  >
                    <CustomSelect
                      value={draft.conflict_policy}
                      onValueChange={(v) => setDraft({ ...draft, conflict_policy: v })}
                      options={[
                        { value: "rename", label: "自動重命名（_1 / _2 保留雙方）" },
                        { value: "overwrite", label: "覆蓋既有檔案（overwrite）" },
                        { value: "skip", label: "跳過已存在檔案（skip）" },
                      ]}
                    />
                  </SettingField>

                  <SettingField
                    label="全域檔名模板"
                    hint="支援 {date}、{time}、{msg_id}、{name}、{ext}、{caption}；留空沿用原檔名。"
                  >
                    <Input
                      value={draft.filename_template}
                      onChange={(e) =>
                        setDraft({ ...draft, filename_template: e.target.value })
                      }
                      placeholder="{date}_{msg_id}_{name}{ext}"
                    />
                  </SettingField>

                  <div className="md:col-span-2">
                    <label className="flex cursor-pointer items-center gap-2 text-sm text-soft">
                      <Checkbox
                        checked={draft.save_metadata}
                        onCheckedChange={(c) => setDraft({ ...draft, save_metadata: c })}
                      />
                      <span>預設輸出元資料 Sidecar（.meta.json，含來源訊息、原帖連結與 #標籤）並同步上傳</span>
                    </label>
                  </div>
                </div>
              )}

              {section === "rclone" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="rclone 配置模式"
                    hint="user_config 使用宿主 rclone.conf；isolated 使用程序獨立設定檔。"
                  >
                    <CustomSelect
                      value={draft.config_mode}
                      onValueChange={(v) => setDraft({ ...draft, config_mode: v })}
                      options={[
                        { value: "user_config", label: "user_config（系統使用者配置）" },
                        { value: "isolated", label: "isolated（獨立隔離配置）" },
                      ]}
                    />
                  </SettingField>

                  <SettingField
                    label="並傳檔案數（transfers）"
                    hint="單次 rclone 並發傳輸上限（1–16），修改後即時對後續上傳生效。"
                  >
                    <Input
                      type="number"
                      value={draft.transfers}
                      onChange={(e) => setDraft({ ...draft, transfers: e.target.value })}
                    />
                  </SettingField>

                  <SettingField
                    label="上傳限速（bwlimit）"
                    hint="留空代表不限速；支援 rclone 速率語法（例如 10M、500K）。"
                    spanFull
                  >
                    <Input
                      value={draft.bwlimit}
                      onChange={(e) => setDraft({ ...draft, bwlimit: e.target.value })}
                      placeholder="例如 10M（留空不限速）"
                    />
                  </SettingField>
                </div>
              )}

              {section === "extract" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="7zz 執行檔路徑"
                    hint="解壓 ZIP / 7Z / RAR5 所使用的 7-Zip 二進位路徑。"
                    spanFull
                  >
                    <Input
                      value={draft.sevenzip_path}
                      onChange={(e) =>
                        setDraft({ ...draft, sevenzip_path: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="解壓總大小上限（bytes）"
                    hint="防止 Zip Bomb 撐爆磁碟的安全硬上限。"
                  >
                    <Input
                      type="number"
                      value={draft.max_extract_size}
                      onChange={(e) =>
                        setDraft({ ...draft, max_extract_size: e.target.value })
                      }
                    />
                  </SettingField>

                  <SettingField
                    label="單包檔案數上限"
                    hint="超過此數量的壓縮包將被安全拒絕解壓。"
                  >
                    <Input
                      type="number"
                      value={draft.max_file_count}
                      onChange={(e) =>
                        setDraft({ ...draft, max_file_count: e.target.value })
                      }
                    />
                  </SettingField>
                </div>
              )}

              {section === "aria2" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="Aria2 JSON-RPC 位址"
                    hint="填寫 Aria2 RPC 端點，支援直鏈與磁力連結下載。"
                    spanFull
                  >
                    <Input
                      value={draft.aria2_rpc_url}
                      onChange={(e) =>
                        setDraft({ ...draft, aria2_rpc_url: e.target.value })
                      }
                      placeholder="http://127.0.0.1:6800/jsonrpc"
                    />
                  </SettingField>

                  <SettingField
                    label="Aria2 RPC Secret"
                    hint={
                      settings.external?.aria2_has_secret
                        ? "目前已設定密鑰（留空保存將維持不變；可點右側按鈕清除）。"
                        : "若 Aria2 啟用了 rpc-secret，請在此填入。"
                    }
                    spanFull
                  >
                    <div className="flex flex-wrap items-center gap-2">
                      <Input
                        type="password"
                        className="flex-1"
                        value={draft.aria2_secret}
                        onChange={(e) =>
                          setDraft({ ...draft, aria2_secret: e.target.value })
                        }
                        placeholder={
                          settings.external?.aria2_has_secret
                            ? "••••••••（已設定，留空保持不變）"
                            : "選填"
                        }
                      />
                      {settings.external?.aria2_has_secret && (
                        <Button
                          size="sm"
                          variant="secondary"
                          isDisabled={saving}
                          onPress={clearAria2Secret}
                        >
                          清除密鑰
                        </Button>
                      )}
                    </div>
                  </SettingField>
                </div>
              )}

              {section === "ytdlp" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="yt-dlp 執行檔路徑"
                    hint="系統 PATH 內的 yt-dlp 或完整絕對路徑。"
                    spanFull
                  >
                    <Input
                      value={draft.ytdlp_path}
                      onChange={(e) => setDraft({ ...draft, ytdlp_path: e.target.value })}
                      placeholder="yt-dlp"
                    />
                  </SettingField>

                  <SettingField
                    label="代理輪換清單（每行一個）"
                    hint="留空代表直連；填寫多行時若下載失敗將自動依序輪換下一個代理重試。"
                    spanFull
                  >
                    <Textarea
                      rows={4}
                      className="font-mono text-xs"
                      value={draft.ytdlp_proxies}
                      onChange={(e) =>
                        setDraft({ ...draft, ytdlp_proxies: e.target.value })
                      }
                      placeholder={"http://127.0.0.1:7890\nsocks5://127.0.0.1:1080"}
                    />
                  </SettingField>
                </div>
              )}

              {section === "mediafire" && (
                <div className="grid gap-x-6 gap-y-5 md:grid-cols-2">
                  <SettingField
                    label="MediaFire 出口代理（選填）"
                    hint="支援 http://、https://、socks5://、socks5h://（可帶帳密）。留空代表直連；設定後即時生效免重啟。"
                    spanFull
                  >
                    <Input
                      className="font-mono text-xs"
                      value={draft.mediafire_proxy}
                      onChange={(e) =>
                        setDraft({ ...draft, mediafire_proxy: e.target.value })
                      }
                      placeholder="socks5://127.0.0.1:1080 或 http://user:pass@host:port"
                    />
                  </SettingField>

                  <SettingField
                    label="代理使用範圍（流量控制）"
                    hint={
                      draft.mediafire_proxy_download
                        ? "目前為全程代理：解析分享頁與下載檔案本體都會透過上方代理（適合直鏈綁定來源 IP 或本機直連較慢時）。"
                        : "目前為省流量模式：僅解析分享頁取得 download*.mediafire.com 直鏈時走代理，拿到直鏈後立即切回伺服器本機直連下載，不消耗代理流量。"
                    }
                    spanFull
                  >
                    <CustomSelect
                      value={draft.mediafire_proxy_download ? "both" : "resolve_only"}
                      onValueChange={(v) =>
                        setDraft({
                          ...draft,
                          mediafire_proxy_download: v === "both",
                        })
                      }
                      options={[
                        {
                          value: "resolve_only",
                          label: "僅解析直鏈走代理，下載轉本機直連（省代理流量・推薦）",
                        },
                        {
                          value: "both",
                          label: "解析直鏈與檔案下載全程走代理",
                        },
                      ]}
                    />
                  </SettingField>
                </div>
              )}

              {section === "telegram" && (
                <div className="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-line bg-panel2/40 p-4">
                  <div className="space-y-1">
                    <div className="flex items-center gap-2">
                      <span className="text-sm font-medium text-main">
                        全域 Telegram API 憑證（API ID / API Hash）
                      </span>
                      <StatusChip
                        status={settings.telegram.credentials_set ? "enabled" : "disabled"}
                        label={settings.telegram.credentials_set ? "已設定" : "未設定"}
                      />
                    </div>
                    <p className="text-xs text-dim">
                      API Hash 經 AES-256-GCM 加密儲存於資料庫，可前往「Telegram」頁管理帳號卡片與 Helper Bots 加速池。
                    </p>
                  </div>
                  <Button
                    size="sm"
                    variant="secondary"
                    onPress={() => navigatePath("/telegram")}
                  >
                    前往 Telegram 頁
                  </Button>
                </div>
              )}
            </Card.Content>

            {section !== "telegram" && (
              <Card.Footer className="justify-end">
                <Button
                  variant="primary"
                  isDisabled={saving}
                  onPress={saveCurrentSection}
                >
                  {saving ? "保存中…" : "保存"}
                </Button>
              </Card.Footer>
            )}
          </Card>
        </div>
      )}
    </div>
  );
}
