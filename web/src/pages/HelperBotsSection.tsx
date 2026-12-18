import { useCallback, useEffect, useState } from "react";
import { Card } from "@heroui/react/card";
import { CheckCircle2, Plus, Trash2, Zap } from "lucide-react";
import { api, HelperBotRow } from "../api";
import { StatusChip } from "../components/chip";
import { inputClass, primaryBtn, secondaryBtn } from "../components/Modal";
import { notify } from "../components/toast-provider";

interface RelaySettingsView {
  relay?: {
    channel_id?: string;
    min_size_mb?: number;
    keep_messages?: boolean;
  };
}

// HelperBotsSection：管理中轉頻道加速設定與多 Bot 分塊下載池（單檔提速 3–8 倍）。
export default function HelperBotsSection() {
  const [bots, setBots] = useState<HelperBotRow[]>([]);
  const [channelID, setChannelID] = useState("");
  const [minSizeMB, setMinSizeMB] = useState(50);
  const [keepMessages, setKeepMessages] = useState(false);

  const [label, setLabel] = useState("");
  const [token, setToken] = useState("");
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const [bRes, sRes] = await Promise.all([
        api.get<{ items: HelperBotRow[] }>("/api/telegram/helper-bots"),
        api.get<RelaySettingsView>("/api/settings"),
      ]);
      setBots(bRes.items ?? []);
      setChannelID(sRes.relay?.channel_id ?? "");
      setMinSizeMB(sRes.relay?.min_size_mb ?? 50);
      setKeepMessages(Boolean(sRes.relay?.keep_messages));
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const saveRelaySettings = async () => {
    setBusy(true);
    try {
      await api.put("/api/settings", {
        "relay.channel_id": channelID.trim(),
        "relay.min_size_mb": Number(minSizeMB) || 50,
        "relay.keep_messages": String(keepMessages),
      });
      notify.success("中轉頻道加速設定已保存");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const addBot = async () => {
    if (!token.trim()) {
      notify.error("請輸入 Helper Bot Token");
      return;
    }
    setBusy(true);
    try {
      await api.post("/api/telegram/helper-bots", {
        label: label.trim() || `Helper-${bots.length + 1}`,
        token: token.trim(),
      });
      setLabel("");
      setToken("");
      notify.success("已新增並驗證 Helper Bot");
      load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const toggleBot = async (b: HelperBotRow) => {
    try {
      await api.post(`/api/telegram/helper-bots/${b.id}/toggle`, {
        enabled: !b.enabled,
      });
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const testBot = async (b: HelperBotRow) => {
    try {
      const res = await api.post<{ username?: string; bot_user_id?: number }>(
        `/api/telegram/helper-bots/${b.id}/test`,
      );
      notify.success(`驗證成功：@${res.username || b.username}`);
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const delBot = async (id: number) => {
    try {
      await api.del(`/api/telegram/helper-bots/${id}`);
      notify.success("已刪除 Helper Bot");
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  return (
    <Card className="border border-line bg-panel">
      <Card.Header>
        <Card.Title className="flex items-center gap-1.5 text-sm font-medium">
          <Zap className="h-4 w-4 text-amber-400" />
          Helper Bots 中轉頻道分塊加速池（{bots.filter((b) => b.enabled).length}/{bots.length} 啟用）
        </Card.Title>
        <Card.Description className="text-xs text-dim">
          設定一個私有中轉頻道並將下方 ≥ 2 個輔助 Bot 加入為管理員後，超過門檻大小的大檔會先轉發至中轉頻道，由多 Bot 並行分塊下載後自動刪除中轉訊息（禁止轉發的受限頻道將自動回退原單帳號下載）。
        </Card.Description>
      </Card.Header>
      <Card.Content className="space-y-4">
        <div className="grid gap-3 rounded-lg border border-line bg-panel2/40 p-3 sm:grid-cols-3">
          <label className="space-y-1 text-xs">
            <span className="block text-soft">中轉頻道 ID（如 -1001234567890）</span>
            <input
              className={inputClass}
              value={channelID}
              onChange={(e) => setChannelID(e.target.value)}
              placeholder="-100..."
            />
          </label>
          <label className="space-y-1 text-xs">
            <span className="block text-soft">啟用加速門檻（MB）</span>
            <input
              type="number"
              className={inputClass}
              value={minSizeMB}
              onChange={(e) => setMinSizeMB(Number(e.target.value) || 50)}
            />
          </label>
          <div className="flex flex-col justify-between gap-2 text-xs">
            <label className="flex items-center gap-1.5 pt-4 text-soft">
              <input
                type="checkbox"
                checked={keepMessages}
                onChange={(e) => setKeepMessages(e.target.checked)}
              />
              下載後保留中轉訊息（預設自動清理）
            </label>
            <button
              type="button"
              disabled={busy}
              className={`${primaryBtn} self-start text-xs`}
              onClick={saveRelaySettings}
            >
              保存中轉設定
            </button>
          </div>
        </div>

        {/* 新增 Helper Bot 表單 */}
        <div className="flex flex-wrap items-center gap-2">
          <input
            className={`${inputClass} w-40`}
            value={label}
            onChange={(e) => setLabel(e.target.value)}
            placeholder="備註名（如 Bot-1）"
          />
          <input
            type="password"
            className={`${inputClass} min-w-60 flex-1`}
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder="Helper Bot Token（AES-GCM 加密儲存）"
          />
          <button
            type="button"
            disabled={busy}
            className={`${primaryBtn} inline-flex items-center gap-1 text-xs`}
            onClick={addBot}
          >
            <Plus className="h-3.5 w-3.5" />
            新增 Helper Bot
          </button>
        </div>

        {/* Bot 清單 */}
        {bots.length === 0 ? (
          <p className="text-xs text-dim">
            尚未加入 Helper Bot（至少需要 2 個啟用的 Helper Bot 才會觸發多路分塊加速）。
          </p>
        ) : (
          <div className="space-y-2">
            {bots.map((b) => (
              <div
                key={b.id}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-panel2/30 px-3 py-2 text-xs"
              >
                <div className="flex items-center gap-2">
                  <span className="font-medium text-main">{b.label}</span>
                  {b.username && <span className="text-dim">@{b.username}</span>}
                  <StatusChip
                    status={b.enabled ? "enabled" : "disabled"}
                    label={b.enabled ? "啟用" : "停用"}
                  />
                </div>
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    className={`${secondaryBtn} inline-flex items-center gap-1 px-2 py-1 text-xs`}
                    onClick={() => testBot(b)}
                  >
                    <CheckCircle2 className="h-3 w-3" />
                    驗證
                  </button>
                  <button
                    type="button"
                    className={`${secondaryBtn} px-2 py-1 text-xs`}
                    onClick={() => toggleBot(b)}
                  >
                    {b.enabled ? "停用" : "啟用"}
                  </button>
                  <button
                    type="button"
                    className="rounded-lg border border-red-500/30 p-1 text-red-400 hover:bg-red-500/10"
                    onClick={() => delBot(b.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}
      </Card.Content>
    </Card>
  );
}
