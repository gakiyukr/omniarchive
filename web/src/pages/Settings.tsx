import { useEffect, useState } from "react";
import { DownloadCloud, RefreshCw } from "lucide-react";
import { api, UpdateCheckResult } from "../api";
import { StatusChip } from "../components/chip";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { CustomSelect } from "../components/ui/select";
import { Textarea } from "../components/ui/textarea";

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
  };
}

// Settings 頁：以 settings 表熱更新，YAML 僅啟動引導（架構 §2 決策 2）。
export default function SettingsPage() {
  const [settings, setSettings] = useState<SettingsView | null>(null);
  const [error, setError] = useState("");
  const [aria2Secret, setAria2Secret] = useState("");
  const [proxiesDraft, setProxiesDraft] = useState("");

  // 系統一鍵線上自我更新狀態
  const [updateInfo, setUpdateInfo] = useState<UpdateCheckResult | null>(null);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [applyingUpdate, setApplyingUpdate] = useState(false);

  const loadSettings = () =>
    api
      .get<SettingsView>("/api/settings")
      .then((s) => {
        setSettings(s);
        setProxiesDraft(s.external?.ytdlp_proxies ?? "");
      })
      .catch((e) => setError(e.message));

  useEffect(() => {
    loadSettings();
  }, []);

  const save = async (key: string, value: unknown) => {
    try {
      await api.put("/api/settings", { [key]: value });
      await loadSettings();
      notify.success(`已保存 ${key}`);
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const checkUpdate = async () => {
    setCheckingUpdate(true);
    try {
      const res = await api.get<UpdateCheckResult>("/api/system/update");
      setUpdateInfo(res);
      if (res.update_available) {
        notify.info(`發現新版本 ${res.latest_version}`);
      } else {
        notify.success(`目前已是最新版本（${res.current_version}）`);
      }
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setCheckingUpdate(false);
    }
  };

  const applyUpdate = async () => {
    setApplyingUpdate(true);
    try {
      const res = await api.post<{ ok?: boolean; version?: string; message?: string }>(
        "/api/system/update",
      );
      notify.success(
        res.message || `已套用更新至 ${res.version || updateInfo?.latest_version}，服務正在重啟…`,
      );
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setApplyingUpdate(false);
    }
  };

  if (!settings) return <p className="text-sm text-dim">{error || "載入中…"}</p>;

  const numInput = (
    label: string,
    value: number,
    key: string,
    hint?: string,
  ) => (
    <div className="flex items-center justify-between gap-4 py-1.5 text-sm">
      <Label htmlFor={key} className="text-sm font-normal text-main">
        {label}
        {hint && <span className="ml-2 text-xs text-dim">{hint}</span>}
      </Label>
      <Input
        id={key}
        type="number"
        className="w-36"
        defaultValue={value}
        onBlur={(e) => {
          const v = Number(e.target.value);
          if (v !== value) save(key, v);
        }}
      />
    </div>
  );

  const textInput = (
    label: string,
    value: string,
    key: string,
    placeholder?: string,
  ) => (
    <div className="flex items-center justify-between gap-4 py-1.5 text-sm">
      <Label htmlFor={key} className="text-sm font-normal text-main">
        {label}
      </Label>
      <Input
        id={key}
        className="w-60"
        placeholder={placeholder}
        defaultValue={value}
        onBlur={(e) => {
          if (e.target.value !== value) save(key, e.target.value);
        }}
      />
    </div>
  );

  return (
    <div className="max-w-2xl space-y-6">
      <div>
        <h1 className="text-lg font-semibold">系統設定</h1>
        <p className="mt-1 text-xs text-dim">
          設定保存於 SQLite settings 表，重啟後仍保留。rclone、歸檔命名與外部工具參數即時生效；解壓與任務限制屬啟動引導項，修改後需重啟服務。
        </p>
      </div>

      {/* 系統一鍵線上自我更新 */}
      <Card className="border border-line bg-panel">
        <Card.Header className="flex flex-row items-center justify-between gap-4">
          <div className="min-w-0 flex-1">
            <Card.Title className="text-sm font-medium">
              系統線上更新（GitHub Releases）
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              自動比對裸二進位版本並強制驗證 GitHub 原生 SHA-256 Digest，校驗通過後原子替換並由 systemd 重啟。
            </Card.Description>
          </div>
          <Button
            size="sm"
            variant="secondary"
            isDisabled={checkingUpdate}
            onPress={checkUpdate}
          >
            <RefreshCw
              className={`h-3.5 w-3.5 ${checkingUpdate ? "animate-spin" : ""}`}
            />
            <span>{checkingUpdate ? "檢查中…" : "檢查更新"}</span>
          </Button>
        </Card.Header>
        {updateInfo && (
          <Card.Content className="space-y-3 border-t border-line pt-3 text-xs">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="space-y-0.5">
                <p className="text-sm text-main">
                  目前版本：<code className="font-mono">{updateInfo.current_version}</code>
                  {" · "}最新版本：<code className="font-mono">{updateInfo.latest_version}</code>
                </p>
                <p className="text-dim">
                  目標產物：{updateInfo.asset_name}
                  {updateInfo.sha256 ? ` · SHA-256: ${updateInfo.sha256.slice(0, 16)}…` : ""}
                </p>
              </div>
              {updateInfo.update_available && updateInfo.can_apply ? (
                <Button
                  size="sm"
                  variant="primary"
                  isDisabled={applyingUpdate}
                  onPress={applyUpdate}
                >
                  <DownloadCloud className="h-3.5 w-3.5" />
                  <span>{applyingUpdate ? "更新中…" : "一鍵更新並重啟"}</span>
                </Button>
              ) : (
                <StatusChip
                  status={updateInfo.update_available ? "paused" : "completed"}
                  label={
                    updateInfo.update_available
                      ? updateInfo.reason || "無法線上套用"
                      : "已是最新"
                  }
                />
              )}
            </div>
            {updateInfo.release_notes && (
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap rounded-lg border border-line bg-panel2/50 p-2.5 text-xs text-soft">
                {updateInfo.release_notes}
              </pre>
            )}
          </Card.Content>
        )}
      </Card>

      {/* 歸檔、檔名模板與衝突策略 */}
      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">
            歸檔、命名模板與衝突策略
          </Card.Title>
          <Card.Description className="text-xs text-dim">
            模板變數支援 <code className="text-soft">{"{date}"}</code>、
            <code className="text-soft">{"{time}"}</code>、
            <code className="text-soft">{"{msg_id}"}</code>、
            <code className="text-soft">{"{name}"}</code>、
            <code className="text-soft">{"{ext}"}</code>、
            <code className="text-soft">{"{caption}"}</code>（留空沿用原始檔名）。
          </Card.Description>
        </Card.Header>
        <Card.Content className="space-y-2">
          <div className="flex items-center justify-between gap-4 py-1 text-sm">
            <Label htmlFor="archive.save_metadata" className="text-sm font-normal text-main">
              預設寫入元資料 Sidecar（.meta.json，含 #標籤 與原帖連結）
            </Label>
            <Checkbox
              id="archive.save_metadata"
              checked={Boolean(settings.archive?.save_metadata)}
              onCheckedChange={(checked) =>
                save("archive.save_metadata", String(checked))
              }
            />
          </div>
          {textInput(
            "全域檔名模板",
            settings.archive?.filename_template ?? "",
            "archive.filename_template",
            "例如：{date}_{msg_id}_{name}{ext}",
          )}
          <div className="flex items-center justify-between gap-4 py-1.5 text-sm">
            <Label htmlFor="archive.conflict_policy" className="text-sm font-normal text-main">
              同名檔案衝突策略
            </Label>
            <CustomSelect
              id="archive.conflict_policy"
              className="w-60"
              value={settings.archive?.conflict_policy || "rename"}
              onValueChange={(v) => save("archive.conflict_policy", v)}
              options={[
                { value: "rename", label: "自動重命名（_1 / _2 保留雙方）" },
                { value: "overwrite", label: "覆蓋既有檔案（overwrite）" },
                { value: "skip", label: "跳過已存在檔案（skip）" },
              ]}
            />
          </div>
        </Card.Content>
      </Card>

      {/* 外部下載工具（yt-dlp / Aria2） */}
      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">
            外部下載工具（yt-dlp / Aria2）
          </Card.Title>
          <Card.Description className="text-xs text-dim">
            yt-dlp 支援多代理自動輪換重試（每行一個代理 URL）；Aria2 透過 JSON-RPC 執行磁力與直鏈下載。
          </Card.Description>
        </Card.Header>
        <Card.Content className="space-y-2">
          {textInput(
            "yt-dlp 執行檔路徑",
            settings.external?.ytdlp_path ?? "yt-dlp",
            "ytdlp.path",
            "yt-dlp",
          )}
          <div className="space-y-1 py-1 text-sm">
            <Label htmlFor="ytdlp.proxies" className="text-sm font-normal text-main">
              yt-dlp 代理輪換清單（每行一個，如 http://127.0.0.1:7890 或 socks5://...）
            </Label>
            <Textarea
              id="ytdlp.proxies"
              rows={3}
              className="font-mono text-xs"
              value={proxiesDraft}
              onChange={(e) => setProxiesDraft(e.target.value)}
              onBlur={() => {
                if (proxiesDraft !== (settings.external?.ytdlp_proxies ?? "")) {
                  save("ytdlp.proxies", proxiesDraft);
                }
              }}
              placeholder="留空代表直連；填多行時失敗自動依序切換代理"
            />
          </div>
          {textInput(
            "Aria2 JSON-RPC URL",
            settings.external?.aria2_rpc_url ?? "",
            "aria2.rpc_url",
            "http://127.0.0.1:6800/jsonrpc",
          )}
          <div className="flex items-center justify-between gap-4 py-1.5 text-sm">
            <Label htmlFor="aria2.secret" className="text-sm font-normal text-main">
              Aria2 RPC Secret
              {settings.external?.aria2_has_secret && (
                <span className="ml-2 text-xs text-emerald-400">已設定</span>
              )}
            </Label>
            <div className="flex items-center gap-2">
              <Input
                id="aria2.secret"
                type="password"
                className="w-44"
                value={aria2Secret}
                onChange={(e) => setAria2Secret(e.target.value)}
                placeholder={
                  settings.external?.aria2_has_secret ? "••••••••" : "選填"
                }
              />
              <Button
                size="sm"
                variant="secondary"
                onPress={async () => {
                  await save("aria2.secret", aria2Secret);
                  setAria2Secret("");
                }}
              >
                保存
              </Button>
            </div>
          </div>
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">上傳（rclone）</Card.Title>
          <Card.Description className="text-xs text-dim">
            user_config 模式只讀用戶 rclone 配置，本程序永不修改。
          </Card.Description>
        </Card.Header>
        <Card.Content className="space-y-1">
          {textInput("配置模式", settings.upload.config_mode, "upload.config_mode")}
          {numInput("並傳檔案數", settings.upload.transfers, "upload.transfers")}
          {textInput("限速（bytes/s，如 10M）", settings.upload.bwlimit, "upload.bwlimit")}
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">解壓（7zz）</Card.Title>
        </Card.Header>
        <Card.Content className="space-y-1">
          {textInput("7zz 路徑", settings.extract.sevenzip_path, "extract.sevenzip_path")}
          {numInput(
            "解壓總大小上限（bytes）",
            settings.extract.max_extract_size,
            "extract.max_extract_size",
          )}
          {numInput("檔案數上限", settings.extract.max_file_count, "extract.max_file_count")}
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">任務與限制</Card.Title>
        </Card.Header>
        <Card.Content className="space-y-1">
          {numInput("任務併發上限", settings.limits.download_workers, "limits.download_workers")}
          {numInput(
            "最低磁碟空間（MB）",
            settings.limits.min_free_space_mb,
            "limits.min_free_space_mb",
          )}
          {numInput(
            "事件保留（天）",
            settings.limits.events_retention_days,
            "limits.events_retention_days",
          )}
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header className="flex flex-row items-center justify-between">
          <div>
            <Card.Title className="text-sm font-medium">
              Telegram 憑證（脫敏）
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              可於「Telegram」頁填寫 API ID / API Hash（加密存入 settings 表），或以環境變數注入。
            </Card.Description>
          </div>
          <StatusChip
            status={settings.telegram.credentials_set ? "enabled" : "disabled"}
            label={settings.telegram.credentials_set ? "已設定" : "未設定"}
          />
        </Card.Header>
      </Card>
    </div>
  );
}
