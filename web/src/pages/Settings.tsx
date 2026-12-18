import { useEffect, useState } from "react";
import { Card } from "@heroui/react/card";
import { api } from "../api";
import { StatusChip } from "../components/chip";
import { notify } from "../components/toast-provider";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";

interface SettingsView {
  upload: { config_mode: string; transfers: number; bwlimit: string };
  extract: { sevenzip_path: string; max_extract_size: number; max_file_count: number };
  limits: {
    download_workers: number;
    min_free_space_mb: number;
    events_retention_days: number;
  };
  telegram: { credentials_set: boolean };
}

// Settings 頁：以 settings 表熱更新，YAML 僅啟動引導（架構 §2 決策 2）。
export default function SettingsPage() {
  const [settings, setSettings] = useState<SettingsView | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    api
      .get<SettingsView>("/api/settings")
      .then(setSettings)
      .catch((e) => setError(e.message));
  }, []);

  const save = async (key: string, value: unknown) => {
    try {
      await api.put("/api/settings", { [key]: value });
      const fresh = await api.get<SettingsView>("/api/settings");
      setSettings(fresh);
      notify.success(`已保存 ${key}`);
    } catch (e: any) {
      notify.error(e.message);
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

  const textInput = (label: string, value: string, key: string) => (
    <div className="flex items-center justify-between gap-4 py-1.5 text-sm">
      <Label htmlFor={key} className="text-sm font-normal text-main">
        {label}
      </Label>
      <Input
        id={key}
        className="w-52"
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
          設定保存於 SQLite settings 表，重啟後仍保留。rclone 傳輸參數即時生效；解壓與任務限制屬啟動引導項，修改後需重啟服務。
        </p>
      </div>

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
