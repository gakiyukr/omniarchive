import { useCallback, useEffect, useState } from "react";
import { CheckCircle2, Plus, Trash2, Zap } from "lucide-react";
import { api, HelperBotRow } from "../api";
import { StatusChip } from "../components/chip";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";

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
        name: label.trim() || `Helper-${bots.length + 1}`,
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
    <Card>
      <Card.Header>
        <Card.Title className="flex items-center gap-1.5">
          <Zap className="h-4 w-4 text-amber-500" />
          <span>
            Helper Bots 中轉頻道分塊加速池（{bots.filter((b) => b.enabled).length}/{bots.length} 啟用）
          </span>
        </Card.Title>
        <Card.Description>
          設定一個私有中轉頻道並將下方 ≥ 2 個輔助 Bot 加入為管理員後，超過門檻大小的大檔會先轉發至中轉頻道，由多 Bot 並行分塊下載後自動刪除中轉訊息（禁止轉發的受限頻道將自動回退原單帳號下載）。
        </Card.Description>
      </Card.Header>
      <Card.Content className="space-y-4">
        <div className="grid gap-3 rounded-xl border border-line bg-panel2/40 p-3.5 sm:grid-cols-3">
          <div className="space-y-1.5 text-xs">
            <span className="block font-medium text-soft">中轉頻道 ID（如 -1001234567890）</span>
            <Input
              value={channelID}
              onChange={(e) => setChannelID(e.target.value)}
              placeholder="-100..."
            />
          </div>
          <div className="space-y-1.5 text-xs">
            <span className="block font-medium text-soft">啟用加速門檻（MB）</span>
            <Input
              type="number"
              value={minSizeMB}
              onChange={(e) => setMinSizeMB(Number(e.target.value) || 50)}
            />
          </div>
          <div className="flex flex-col justify-between gap-2 text-xs">
            <label className="flex cursor-pointer items-center gap-2 pt-5 text-soft">
              <Checkbox
                checked={keepMessages}
                onCheckedChange={(c) => setKeepMessages(c)}
              />
              <span>下載後保留中轉訊息（預設自動清理）</span>
            </label>
            <Button
              size="sm"
              variant="primary"
              className="self-start"
              isDisabled={busy}
              onPress={saveRelaySettings}
            >
              保存中轉設定
            </Button>
          </div>
        </div>

        {/* 新增 Helper Bot 表單 */}
        <div className="flex flex-wrap items-center gap-2">
          <Input
            className="w-40"
            value={label}
            onChange={(e) => setLabel(e.target.value)}
            placeholder="備註名（如 Bot-1）"
          />
          <Input
            type="password"
            className="min-w-60 flex-1"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder="Helper Bot Token（AES-GCM 加密儲存）"
          />
          <Button
            size="sm"
            variant="primary"
            isDisabled={busy}
            onPress={addBot}
          >
            <Plus className="h-3.5 w-3.5" />
            <span>新增 Helper Bot</span>
          </Button>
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
                className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-panel2/30 px-3.5 py-2.5 text-xs"
              >
                <div className="flex min-w-0 items-center gap-2">
                  <span className="truncate font-medium text-main">{b.name || `Bot #${b.id}`}</span>
                  {b.username && <span className="text-dim">@{b.username}</span>}
                  <StatusChip
                    status={b.enabled ? "enabled" : "disabled"}
                    label={b.enabled ? "啟用" : "停用"}
                  />
                </div>
                <div className="flex items-center gap-1.5">
                  <Button size="sm" variant="secondary" onPress={() => testBot(b)}>
                    <CheckCircle2 className="h-3 w-3" />
                    <span>驗證</span>
                  </Button>
                  <Button size="sm" variant="secondary" onPress={() => toggleBot(b)}>
                    {b.enabled ? "停用" : "啟用"}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-red-500 hover:bg-red-500/10 hover:text-red-500"
                    onPress={() => delBot(b.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                </div>
              </div>
            ))}
          </div>
        )}
      </Card.Content>
    </Card>
  );
}
