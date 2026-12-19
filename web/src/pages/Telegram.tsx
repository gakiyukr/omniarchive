import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "../components/ui/button";
import { CustomSelect } from "../components/ui/select";
import { Account, api, ChatRow, fmtTime, NodesListResponse, WorkerNode } from "../api";
import { StatusChip } from "../components/chip";
import { ConfirmDialog } from "../components/confirm-dialog";
import { notify } from "../components/toast-provider";
import { LOGIN_STATE_LABELS, peerTypeLabel, statusLabel } from "../lib/labels";
import HelperBotsSection from "./HelperBotsSection";

// Telegram 頁：賬號卡片（多賬號管理）→「+ 新增賬號」登入（手機號+SMS+2FA
// 或掃碼或 tdata）→ 聊天列表。每張卡片一個 Telegram 賬號（獨立 session），
// 啟用中的卡片組成下載分流的逐任務輪詢池，攤平單賬號的 API 調用量。

interface TelegramStatus {
  credentials_set: boolean;
  session_exists: boolean;
  accounts: number;
  login_flow: LoginFlow | null;
}

interface LoginFlow {
  kind: string; // phone | qr
  state: string;
  code_hint?: string;
  qr_url?: string;
  qr_expires?: number;
  user?: { id: number; name: string; username: string } | null;
  error?: string;
}

const STATE_TONES: Record<string, string> = {
  awaiting_code: "text-sky-400",
  awaiting_password: "text-amber-400",
  qr_pending: "text-violet-400",
  authorized: "text-emerald-400",
  failed: "text-red-400",
};

export default function TelegramPage() {
  const [status, setStatus] = useState<TelegramStatus | null>(null);
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [nodes, setNodes] = useState<WorkerNode[]>([]);
  const [error, setError] = useState("");
  const [adding, setAdding] = useState(false);
  const [editingCreds, setEditingCreds] = useState(false);

  const loadStatus = useCallback(async () => {
    try {
      const s = await api.get<TelegramStatus>("/api/telegram/status");
      setStatus(s);
    } catch (e: any) {
      setError(e.message);
    }
  }, []);

  const loadAccounts = useCallback(async () => {
    try {
      const d = await api.get<{ accounts: Account[] }>("/api/telegram/accounts");
      setAccounts(d.accounts ?? []);
    } catch (e: any) {
      setError(e.message);
    }
  }, []);

  const loadNodes = useCallback(async () => {
    try {
      const d = await api.get<NodesListResponse>("/api/nodes");
      setNodes(d.nodes ?? []);
    } catch {
      // 節點清單載入失敗不阻斷 Telegram 頁顯示
    }
  }, []);

  const reload = useCallback(() => {
    loadStatus();
    loadAccounts();
    loadNodes();
  }, [loadStatus, loadAccounts, loadNodes]);

  const handleFlowChange = useCallback((nextFlow: LoginFlow | null) => {
    setStatus((prev) => (prev ? { ...prev, login_flow: nextFlow } : prev));
  }, []);

  const handleAuthorized = useCallback(() => {
    setAdding(false);
    reload();
  }, [reload]);

  useEffect(() => {
    reload();
  }, [reload]);

  if (error)
    return (
      <div className="space-y-2">
        <p className="text-red-400">{error}</p>
        <button
          onClick={() => {
            setError("");
            reload();
          }}
          className="rounded-md bg-panel2h px-3 py-1.5 text-sm hover:bg-panel2h"
        >
          重試
        </button>
      </div>
    );
  if (!status) return <p className="text-dim">載入中…</p>;

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-lg font-semibold">Telegram</h1>
        {status.credentials_set && (
          <button
            type="button"
            onClick={() => setEditingCreds((v) => !v)}
            className="rounded-md border border-line bg-panel px-2.5 py-1 text-xs text-soft hover:bg-panel2h"
          >
            {editingCreds ? "收起全局憑證" : "修改全局 API 憑證"}
          </button>
        )}
      </div>

      {(!status.credentials_set || editingCreds) && (
        <CredentialsForm
          onSaved={() => {
            setEditingCreds(false);
            reload();
          }}
        />
      )}

      <section className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2 className="text-sm font-medium text-main">
                賬號（{accounts.filter((a) => a.enabled).length}/{accounts.length} 啟用）
              </h2>
              <p className="mt-0.5 text-xs text-dim">
                下載任務自動在啟用的賬號間逐任務輪詢分流，攤平 API 調用量避免封號；每個帳號可手動分配給唯一子節點（一個號僅屬一個節點，徹底避免多端連線衝突）。
              </p>
            </div>
            <Button
              variant="primary"
              size="sm"
              onPress={() => setAdding((v) => !v)}
            >
              {adding ? "收起登入表單" : "+ 新增賬號"}
            </Button>
          </div>

          {/* 賬號卡片網格 */}
          <div className="grid gap-3 sm:grid-cols-2">
            {accounts.map((a) => (
              <AccountCard key={a.id} account={a} nodes={nodes} onChanged={reload} />
            ))}
          </div>
          {accounts.length === 0 && !adding && (
            <p className="rounded-lg border border-line bg-panel p-4 text-sm text-dim">
              尚無賬號卡片——點「+ 新增賬號」登入第一個 Telegram 賬號
              （舊版登入的 session 會在服務重啟後自動轉為第一張卡片）。
            </p>
          )}

          {/* 登入嚮導：新增賬號或進行中的流程 */}
          {(adding || status.login_flow) && (
            <LoginWizard
              flow={status.login_flow}
              onFlowChange={handleFlowChange}
              onAuthorized={handleAuthorized}
              onChanged={reload}
            />
          )}

          {/* 聊天列表（全域，取自有權限訪問的賬號） */}
          {accounts.some((a) => a.enabled) && <ChatList onLoggedOut={reload} />}

          {/* Helper Bots 中轉加速池 */}
          <HelperBotsSection />
        </section>
    </div>
  );
}

// ── 賬號卡片 ──

function AccountCard({
  account,
  nodes,
  onChanged,
}: {
  account: Account;
  nodes: WorkerNode[];
  onChanged: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [showCreds, setShowCreds] = useState(false);
  const [confirmRemove, setConfirmRemove] = useState(false);

  const boundNode = nodes.find((n) => n.id === account.bound_node_id);
  const isRemoteBound = Boolean(account.bound_node_id);

  const bindNode = async (nextNodeID: string) => {
    setBusy(true);
    setError("");
    try {
      await api.put(`/api/telegram/accounts/${account.id}/bind-node`, {
        node_id: nextNodeID === "local" ? "" : nextNodeID,
      });
      const targetName =
        nextNodeID === "local" || !nextNodeID
          ? "中控本機"
          : (nodes.find((n) => n.id === nextNodeID)?.name ?? nextNodeID);
      notify.success(`已將帳號「${account.label}」分配至「${targetName}」`);
      onChanged();
    } catch (e: any) {
      setError(e.message);
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const toggle = async () => {
    setBusy(true);
    setError("");
    try {
      await api.post(`/api/telegram/accounts/${account.id}/toggle`, {
        enabled: !account.enabled,
      });
      onChanged();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    setBusy(true);
    setError("");
    try {
      await api.del(`/api/telegram/accounts/${account.id}`);
      notify.info(`已移除賬號「${account.label}」`);
      setConfirmRemove(false);
      onChanged();
    } catch (e: any) {
      setError(e.message);
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const syncChats = async () => {
    setBusy(true);
    setError("");
    try {
      const r = await api.post<{ synced: number }>(
        `/api/telegram/accounts/${account.id}/sync-chats`,
      );
      notify.success(`同步完成：${r.synced} 個聊天`);
      onChanged();
    } catch (e: any) {
      setError(e.message);
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const initial = (account.name || account.label || "?").trim().charAt(0).toUpperCase();

  return (
    <div className="space-y-2 rounded-xl border border-line bg-panel p-4">
      <div className="flex items-center gap-3">
        <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-full bg-sky-600/20 text-lg font-semibold text-sky-400">
          {initial}
        </div>
        <div className="min-w-0 flex-1">
          <p className="truncate text-sm font-medium text-main">
            {account.label}
          </p>
          <p className="truncate text-xs text-dim">
            {account.username ? `@${account.username} · ` : ""}
            {account.phone || `ID ${account.tg_user_id}`}
          </p>
        </div>
        <StatusChip
          status={account.enabled ? "enabled" : "disabled"}
          label={account.enabled ? "啟用" : "停用"}
        />
      </div>

      <p className="text-xs text-dim">
        {account.has_own_credentials
          ? "獨立 API 憑證"
          : "共用全局憑證"}
        {account.last_used_at
          ? ` · 最近下載 ${fmtTime(account.last_used_at)}`
          : " · 尚未用於下載"}
      </p>

      {/* 手動節點歸屬（一個帳號僅能分配給一個節點，防多端 AUTH_KEY_DUPLICATED） */}
      <div className="space-y-1 rounded-lg border border-line bg-panel2/50 p-2.5">
        <div className="flex items-center justify-between gap-2 text-xs">
          <span className="font-medium text-soft">歸屬執行節點</span>
          <span className="text-[11px] text-dim">
            {isRemoteBound
              ? `獨佔子節點：${boundNode?.name ?? account.bound_node_id}`
              : "中控本機"}
          </span>
        </div>
        {nodes.length > 0 ? (
          <CustomSelect
            value={account.bound_node_id || "local"}
            onValueChange={bindNode}
            disabled={busy}
            options={[
              { value: "local", label: "中控本機（預設）" },
              ...nodes.map((n) => ({
                value: n.id,
                label: `子節點：${n.name}（${statusLabel(n.status)}）`,
              })),
            ]}
          />
        ) : (
          <p className="text-[11px] text-dim">
            目前歸屬中控本機；至「子節點集群」新增子節點後，即可手動將此帳號專屬指派給特定子節點。
          </p>
        )}
        {isRemoteBound && (
          <p className="text-[11px] text-amber-600 dark:text-amber-400">
            已指派給子節點後，中控本機不再連線此帳號，確保單一 Session 不衝突。
          </p>
        )}
      </div>

      {error && <p className="text-xs text-red-400">{error}</p>}

      <div className="flex flex-wrap gap-1.5 pt-1">
        <Button
          size="sm"
          variant={account.enabled ? "secondary" : "primary"}
          isDisabled={busy}
          onPress={toggle}
        >
          {account.enabled ? "停用" : "啟用"}
        </Button>
        <Button
          size="sm"
          variant="secondary"
          isDisabled={busy || isRemoteBound}
          onPress={syncChats}
        >
          {isRemoteBound ? "同步聊天（子節點獨佔）" : "同步聊天"}
        </Button>
        <Button
          size="sm"
          variant="secondary"
          onPress={() => setShowCreds((v) => !v)}
        >
          {showCreds ? "收起憑證" : "憑證"}
        </Button>
        <Button
          size="sm"
          variant="danger"
          isDisabled={busy}
          onPress={() => setConfirmRemove(true)}
        >
          移除
        </Button>
      </div>

      {showCreds && (
        <AccountCredentialsForm account={account} onSaved={onChanged} />
      )}
      <ConfirmDialog
        open={confirmRemove}
        title="移除 Telegram 賬號"
        description={`確定移除賬號「${account.label}」？伺服器端授權將被撤銷，本地 session 檔將被刪除。`}
        confirmLabel="確認移除"
        busy={busy}
        onConfirm={remove}
        onClose={() => setConfirmRemove(false)}
      />
    </div>
  );
}

// ── 賬號級 API 憑證（空 = 共用全局憑證）──

function AccountCredentialsForm({
  account,
  onSaved,
}: {
  account: Account;
  onSaved: () => void;
}) {
  const [apiId, setApiId] = useState("");
  const [apiHash, setApiHash] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [ok, setOk] = useState("");

  const save = async (clear: boolean) => {
    setBusy(true);
    setError("");
    setOk("");
    try {
      await api.put(`/api/telegram/accounts/${account.id}/credentials`, {
        api_id: clear ? 0 : Number(apiId),
        api_hash: clear ? "" : apiHash,
      });
      setOk(clear ? "已清除，改用全局憑證" : "已保存賬號級憑證");
      setApiId("");
      setApiHash("");
      onSaved();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-2 rounded-lg border border-line bg-panel2/60 p-3">
      <p className="text-xs text-dim">
        為此賬號單獨填 API ID / Hash（my.telegram.org/apps 申請），可降低多賬號
        共用憑證的連坐封禁風險；留空清除 = 共用全局憑證。
      </p>
      <div className="flex flex-wrap gap-2 text-sm">
        <input
          className="w-36 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          placeholder="API ID"
          value={apiId}
          onChange={(e) => setApiId(e.target.value)}
        />
        <input
          className="w-64 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          type="password"
          placeholder="API Hash"
          value={apiHash}
          onChange={(e) => setApiHash(e.target.value)}
        />
        <button
          onClick={() => save(false)}
          disabled={busy || !apiId || !apiHash}
          className="rounded-md bg-sky-600 px-3 py-1.5 text-white hover:bg-sky-500 disabled:opacity-50"
        >
          保存
        </button>
        {account.has_own_credentials && (
          <button
            onClick={() => save(true)}
            disabled={busy}
            className="rounded-md border border-line px-3 py-1.5 text-soft hover:text-main"
          >
            清除
          </button>
        )}
      </div>
      {ok && <p className="text-xs text-emerald-400">{ok}</p>}
      {error && <p className="text-xs text-red-400">{error}</p>}
    </div>
  );
}

// ── 憑證表單 ──

function CredentialsForm({ onSaved }: { onSaved: () => void }) {
  const [apiId, setApiId] = useState("");
  const [apiHash, setApiHash] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api.put("/api/telegram/credentials", {
        api_id: Number(apiId),
        api_hash: apiHash,
      });
      onSaved();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      onSubmit={submit}
      className="space-y-3 rounded-lg border border-line bg-panel p-4"
    >
      <h2 className="text-sm font-medium text-main">
        步驟 1：填入 Telegram API 憑證
      </h2>
      <p className="text-xs text-dim">
        於{" "}
        <a
          className="text-sky-400 hover:underline"
          href="https://my.telegram.org/apps"
          target="_blank"
          rel="noreferrer"
        >
          my.telegram.org/apps
        </a>{" "}
        申請（API Hash 以 AES-GCM 加密落庫，介面永不回顯明文）。
      </p>
      <div className="flex flex-wrap gap-2 text-sm">
        <input
          className="w-40 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          placeholder="API ID"
          value={apiId}
          onChange={(e) => setApiId(e.target.value)}
        />
        <input
          className="w-72 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          type="password"
          placeholder="API Hash"
          value={apiHash}
          onChange={(e) => setApiHash(e.target.value)}
        />
        <button
          type="submit"
          disabled={busy || !apiId || !apiHash}
          className="rounded-md bg-sky-600 px-3 py-1.5 text-white hover:bg-sky-500 disabled:opacity-50"
        >
          保存
        </button>
      </div>
      {error && <p className="text-sm text-red-400">{error}</p>}
    </form>
  );
}

// ── 登入嚮導 ──

function LoginWizard({
  flow,
  onFlowChange,
  onAuthorized,
  onChanged,
}: {
  flow: LoginFlow | null;
  onFlowChange: (flow: LoginFlow | null) => void;
  onAuthorized: () => void;
  onChanged: () => void;
}) {
  const [mode, setMode] = useState<"phone" | "qr" | "tdata">("phone");
  const [phone, setPhone] = useState("");
  const [code, setCode] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const active =
    !!flow && flow.state !== "authorized" && flow.state !== "failed";

  const refreshFlow = useCallback(async () => {
    const s = await api.get<{ flow: LoginFlow | null }>(
      "/api/telegram/login/state",
    );
    onFlowChange(s.flow);
    if (!s.flow) {
      onChanged();
    } else if (s.flow.state === "authorized") {
      onAuthorized();
    }
  }, [onFlowChange, onAuthorized, onChanged]);

  // 進行中的登入流程定時輪詢狀態並即時寫回父層，驅動 QR / 2FA / 失敗原因與終態切換
  useEffect(() => {
    if (!active) return;
    let alive = true;
    let inFlight = false;
    const tick = async () => {
      if (!alive || inFlight) return;
      inFlight = true;
      try {
        const s = await api.get<{ flow: LoginFlow | null }>(
          "/api/telegram/login/state",
        );
        if (!alive) return;
        onFlowChange(s.flow);
        if (!s.flow) {
          onChanged();
        } else if (s.flow.state === "authorized") {
          onAuthorized();
        }
      } catch {
        // 輪詢錯誤忽略下次重試
      } finally {
        inFlight = false;
      }
    };
    void tick();
    const timer = window.setInterval(() => void tick(), 1200);
    return () => {
      alive = false;
      clearInterval(timer);
    };
  }, [active, onFlowChange, onAuthorized, onChanged]);

  const startPhone = async () => {
    setBusy(true);
    setError("");
    try {
      await api.post("/api/telegram/login/phone", { phone });
      await refreshFlow();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const startQR = async () => {
    setBusy(true);
    setError("");
    try {
      await api.post("/api/telegram/login/qr");
      await refreshFlow();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const submitCode = async () => {
    if (busy || !code.trim()) return;
    setBusy(true);
    setError("");
    try {
      await api.post("/api/telegram/login/code", { code: code.trim() });
      setCode("");
      await refreshFlow();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const submitPassword = async () => {
    if (busy || !password) return;
    setBusy(true);
    setError("");
    try {
      await api.post("/api/telegram/login/password", { password });
      setPassword("");
      await refreshFlow();
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const cancel = async () => {
    try {
      await api.post("/api/telegram/login/cancel");
      await refreshFlow();
      onChanged();
    } catch (e: any) {
      setError(e.message);
    }
  };

  return (
    <section className="space-y-3 rounded-lg border border-line bg-panel p-4">
      <h2 className="text-sm font-medium text-main">
        新增賬號（手機號 / 掃碼 / tdata 匯入皆可）
      </h2>
      <p className="text-xs text-dim">
        登入成功即建立一張賬號卡片，不會覆蓋既有賬號；啟用的卡片自動參與下載分流。
      </p>

      {/* 進行中的流程顯示 */}
      {flow && (
        <div className="space-y-3 rounded-md border border-line p-3">
          <p className={`text-sm font-medium ${STATE_TONES[flow.state] ?? ""}`}>
            {flow.kind === "phone" ? "手機號登入" : "掃碼登入"} — {LOGIN_STATE_LABELS[flow.state] ?? flow.state}
          </p>
          {flow.code_hint && (
            <p className="text-xs text-dim">{flow.code_hint}</p>
          )}

          {flow.state === "awaiting_code" && (
            <div className="flex gap-2 text-sm">
              <input
                className="w-40 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
                placeholder="驗證碼"
                value={code}
                onChange={(e) => setCode(e.target.value)}
              />
              <button
                onClick={submitCode}
                disabled={busy || !code.trim()}
                className="rounded-md bg-sky-600 px-3 py-1.5 text-white hover:bg-sky-500 disabled:opacity-50"
              >
                {busy ? "提交中…" : "提交驗證碼"}
              </button>
            </div>
          )}

          {flow.state === "awaiting_password" && (
            <div className="flex gap-2 text-sm">
              <input
                className="w-56 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
                type="password"
                placeholder="兩步驟驗證密碼"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
              />
              <button
                onClick={submitPassword}
                disabled={busy || !password}
                className="rounded-md bg-amber-600 px-3 py-1.5 text-white hover:bg-amber-500 disabled:opacity-50"
              >
                {busy ? "提交中…" : "提交 2FA 密碼"}
              </button>
            </div>
          )}

          {flow.state === "qr_pending" &&
            (flow.qr_url ? (
              <div className="flex items-start gap-4">
                <img
                  src={`/api/telegram/qrimage?exp=${flow.qr_expires ?? 0}&t=${encodeURIComponent(flow.qr_url.slice(-16))}`}
                  alt="Telegram 掃碼登入 QR"
                  className="h-48 w-48 rounded bg-white p-2"
                />
                <div className="space-y-1 text-xs text-soft">
                  <p>
                    開啟 Telegram：設定 → 裝置 → 連結桌面裝置，掃描左側 QR。
                  </p>
                  <p>
                    QR 有效期限至{" "}
                    {new Date((flow.qr_expires ?? 0) * 1000).toLocaleTimeString(
                      "zh-TW",
                      { hour12: false },
                    )}
                    （過期自動刷新）
                  </p>
                  <p>帳號啟用 2FA 時掃碼後需輸入兩步驟驗證密碼。</p>
                </div>
              </div>
            ) : (
              <p className="text-xs text-soft">正在連線 Telegram 產生 QR 碼…</p>
            ))}

          {flow.state === "authorized" && flow.user && (
            <p className="text-sm text-emerald-400">
              登入成功：{flow.user.name} (ID: {flow.user.id}
              {flow.user.username ? ` @${flow.user.username}` : ""})
            </p>
          )}
          {flow.state === "failed" && (
            <p className="text-sm text-red-400">失敗：{flow.error}</p>
          )}

          {(flow.state === "awaiting_code" ||
            flow.state === "awaiting_password" ||
            flow.state === "qr_pending") && (
            <button
              onClick={cancel}
              className="text-xs text-soft hover:text-red-400"
            >
              取消登入
            </button>
          )}
        </div>
      )}

      {/* 未進行流程時的啟動表單 */}
      {!active && (
        <>
          <div className="flex gap-2 text-sm">
            {(["phone", "qr", "tdata"] as const).map((m) => (
              <button
                key={m}
                onClick={() => setMode(m)}
                className={`rounded px-3 py-1 ${
                  mode === m ? "bg-panel2h text-main" : "text-soft"
                }`}
              >
                {m === "phone" ? "手機號登入" : m === "qr" ? "掃碼登入" : "tdata 匯入"}
              </button>
            ))}
          </div>

          {mode === "phone" ? (
            <div className="flex flex-wrap gap-2 text-sm">
              <input
                className="w-64 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
                placeholder="+886912345678"
                value={phone}
                onChange={(e) => setPhone(e.target.value)}
              />
              <button
                onClick={startPhone}
                disabled={busy || !phone}
                className="rounded-md bg-sky-600 px-3 py-1.5 text-white hover:bg-sky-500 disabled:opacity-50"
              >
                發送驗證碼
              </button>
            </div>
          ) : mode === "qr" ? (
            <button
              onClick={startQR}
              disabled={busy}
              className="rounded-md bg-violet-600 px-3 py-1.5 text-white hover:bg-violet-500 disabled:opacity-50"
            >
              產生 QR 並等待掃碼
            </button>
          ) : (
            <TDDataUpload onChanged={onChanged} />
          )}
        </>
      )}

      {error && <p className="text-sm text-red-400">{error}</p>}
    </section>
  );
}

// ── 聊天列表 ──

function ChatList({ onLoggedOut }: { onLoggedOut: () => void }) {
  const [chats, setChats] = useState<ChatRow[]>([]);
  const [search, setSearch] = useState("");
  const [debouncedSearch, setDebouncedSearch] = useState("");
  const [page, setPage] = useState(1);
  const [total, setTotal] = useState(0);
  const pageSize = 50;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const reqIdRef = useRef(0);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedSearch(search);
      setPage(1);
    }, 300);
    return () => clearTimeout(timer);
  }, [search]);

  const load = useCallback(async () => {
    const reqId = ++reqIdRef.current;
    try {
      const data = await api.get<{ items: ChatRow[]; total?: number }>(
        `/api/chats?search=${encodeURIComponent(debouncedSearch)}&page=${page}&page_size=${pageSize}`,
      );
      if (reqId !== reqIdRef.current) return;
      setChats(data.items ?? []);
      setTotal(data.total ?? (data.items ?? []).length);
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      setError(e.message);
    }
  }, [debouncedSearch, page]);

  useEffect(() => {
    load();
  }, [load]);

  const pages = Math.max(1, Math.ceil(total / pageSize));

  const sync = async () => {
    setBusy(true);
    setError("");
    try {
      const r = await api.post<{ synced: number }>("/api/chats/sync");
      await load();
      notify.success(`同步完成：${r.synced} 個聊天`);
    } catch (e: any) {
      setError(e.message);
    } finally {
      setBusy(false);
    }
  };

  const logout = async () => {
    if (
      !confirm(
        "確定登出主賬號（列表第一張啟用卡片）？\n伺服器端授權撤銷、卡片移除。",
      )
    )
      return;
    try {
      await api.post("/api/telegram/logout");
      onLoggedOut();
    } catch (e: any) {
      setError(e.message);
    }
  };

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between">
        <h2 className="text-sm font-medium text-main">聊天列表</h2>
        <div className="flex gap-2">
          <button
            onClick={sync}
            disabled={busy}
            className="rounded-md bg-sky-600 px-3 py-1.5 text-sm text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {busy ? "同步中…" : "同步聊天列表"}
          </button>
          <button
            onClick={logout}
            className="rounded-md border border-red-900 px-3 py-1.5 text-sm text-red-400 hover:bg-red-950"
          >
            登出 Telegram
          </button>
        </div>
      </div>
      {error && <p className="text-sm text-red-400">{error}</p>}
      <input
        className="w-64 rounded-md border border-line bg-panel2 px-3 py-1.5 text-sm text-main"
        placeholder="搜尋標題 / 用戶名"
        value={search}
        onChange={(e) => setSearch(e.target.value)}
      />
      <table className="w-full text-sm">
        <thead className="text-left text-dim">
          <tr>
            <th className="py-2">對話編號</th>
            <th>類型</th>
            <th>標題</th>
            <th>用戶名</th>
            <th>最近同步</th>
          </tr>
        </thead>
        <tbody>
          {chats.map((c) => (
            <tr key={c.peer_ref} className="border-t border-line">
              <td className="py-2 font-mono text-xs">{c.peer_ref}</td>
              <td>{peerTypeLabel(c.type)}</td>
              <td>{c.title}</td>
              <td className="text-soft">{c.username || "-"}</td>
              <td className="text-dim">{fmtTime(c.last_synced_at)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {chats.length === 0 && (
        <p className="text-sm text-dim">無聊天記錄——點擊「同步聊天列表」。</p>
      )}
      {pages > 1 && (
        <div className="flex items-center justify-between text-xs text-dim">
          <span>
            共 {total} 個聊天 · 第 {page}/{pages} 頁
          </span>
          <div className="flex gap-2">
            <Button
              size="sm"
              variant="secondary"
              isDisabled={page <= 1}
              onPress={() => setPage((p) => Math.max(1, p - 1))}
            >
              上一頁
            </Button>
            <Button
              size="sm"
              variant="secondary"
              isDisabled={page >= pages}
              onPress={() => setPage((p) => Math.min(pages, p + 1))}
            >
              下一頁
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}


// ── tdata 匯入 ──

function TDDataUpload({ onChanged }: { onChanged: () => void }) {
  const [file, setFile] = useState<File | null>(null);
  const [passcode, setPasscode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [ok, setOk] = useState("");
  const fileInputRef = useRef<HTMLInputElement>(null);

  const [progress, setProgress] = useState(0);

  const upload = async () => {
    if (!file) {
      setError("請選擇 tdata 的 zip 檔");
      return;
    }
    setBusy(true);
    setError("");
    setOk("");
    setProgress(0);
    try {
      const fd = new FormData();
      fd.append("file", file);
      if (passcode) fd.append("passcode", passcode);
      const csrf = document.cookie.match(/(?:^|; )tgarch_csrf=([^;]*)/);

      // XMLHttpRequest：唯一支援上傳進度事件的瀏覽器 API
      const result = await new Promise<any>((resolve, reject) => {
        const xhr = new XMLHttpRequest();
        xhr.open("POST", "/api/telegram/tdata");
        xhr.withCredentials = true;
        if (csrf) xhr.setRequestHeader("X-CSRF-Token", decodeURIComponent(csrf[1]));
        xhr.upload.onprogress = (e) => {
          if (e.lengthComputable) {
            setProgress(Math.round((e.loaded / e.total) * 100));
          }
        };
        xhr.onload = () => {
          if (xhr.status === 401) {
            window.dispatchEvent(new CustomEvent("tgarch:unauthorized"));
            reject(new Error("登入會話已失效，請重新登入"));
            return;
          }
          try {
            const data = JSON.parse(xhr.responseText);
            if (xhr.status >= 200 && xhr.status < 300) resolve(data);
            else reject(new Error(data?.error?.message ?? `HTTP ${xhr.status}`));
          } catch {
            reject(new Error(`HTTP ${xhr.status}`));
          }
        };
        xhr.onerror = () => reject(new Error("網路錯誤（隧道是否中斷？）"));
        xhr.send(fd);
      });

      const importedAccounts: Array<{
        user_id?: number;
        name?: string;
        username?: string;
        verified?: boolean;
      }> = Array.isArray(result.accounts) ? result.accounts : [];
      const verifiedList = importedAccounts.filter((a) => a.verified);
      const summary = verifiedList
        .map((a) => `${a.name || a.username || "帳號"}（ID: ${a.user_id ?? "?"}）`)
        .join("、");
      setOk(
        summary
          ? `匯入成功（${result.verified ?? verifiedList.length} 個帳號）：${summary}`
          : `匯入成功（已驗證 ${result.verified ?? 0} 個帳號）`,
      );
      setFile(null);
      setPasscode("");
      if (fileInputRef.current) {
        fileInputRef.current.value = "";
      }
      onChanged();
    } catch (e: any) {
      setError(e.message ?? "上傳失敗");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-2 text-sm">
      <div className="rounded-md border border-line bg-panel p-3 text-xs text-soft">
        <p className="font-medium text-main">僅需兩個檔案（共數 KB，幾秒內傳完）：</p>
        <ol className="mt-1 list-decimal space-y-0.5 pl-4">
          <li>完全關閉 Telegram Desktop</li>
          <li>開啟其安裝目錄下的 <span className="font-mono">tdata</span> 文件夾</li>
          <li>將 <span className="font-mono">key_datas</span> 與 <span className="font-mono">datas</span> 兩個檔案壓縮為一個 zip
            （多帳號另有 <span className="font-mono">data#2s</span> 等，一併加入）</li>
          <li>絕對不要把整個 tdata 壓進去（user_data 媒體快取數百 MB，傳不完也用不到）</li>
        </ol>
        <p className="mt-1">Telegram Desktop 設定過本地密碼的話，填於下方密碼欄。</p>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <input
          ref={fileInputRef}
          type="file"
          accept=".zip"
          className="rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          onChange={(e) => setFile(e.target.files?.[0] ?? null)}
        />
        <input
          className="w-48 rounded-md border border-line bg-panel2 px-2 py-1.5 text-main"
          type="password"
          placeholder="本地密碼（可選）"
          value={passcode}
          onChange={(e) => setPasscode(e.target.value)}
        />
        <button
          onClick={upload}
          disabled={busy || !file}
          className="rounded-md bg-emerald-600 px-3 py-1.5 text-white hover:bg-emerald-500 disabled:opacity-50"
        >
          {busy ? "匯入中…" : "匯入 tdata"}
        </button>
      </div>
      {busy && progress > 0 && progress < 100 && (
        <div className="w-full">
          <div className="h-1.5 w-full overflow-hidden rounded bg-panel2">
            <div
              className="h-full bg-emerald-500 transition-all"
              style={{ width: `${progress}%` }}
            />
          </div>
          <p className="mt-1 text-xs text-soft">上傳中 {progress}%</p>
        </div>
      )}
      {busy && progress >= 100 && (
        <p className="text-xs text-soft">上傳完成，驗證授權中…</p>
      )}
      {ok && <p className="text-emerald-400">{ok}</p>}
      {error && <p className="text-red-400">{error}</p>}
    </div>
  );
}
