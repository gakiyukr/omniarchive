import { useCallback, useEffect, useState } from "react";
import {
  Bell,
  Bot,
  Code2,
  Play,
  Plus,
  Send,
  Sparkles,
  Trash2,
  Wand2,
} from "lucide-react";
import {
  api,
  BotConfigView,
  ParseResult,
  ParserPluginRow,
  RoutingRule,
  WebhookRow,
} from "../api";
import { StatusChip } from "../components/chip";
import Modal, {
  Field,
  inputClass,
  primaryBtn,
  secondaryBtn,
} from "../components/Modal";
import { notify } from "../components/toast-provider";
import { Card } from "../components/ui/card";
import { Checkbox } from "../components/ui/checkbox";
import { CustomSelect } from "../components/ui/select";
import { Textarea } from "../components/ui/textarea";
import { navigatePath, parseRoute, subscribeRoute } from "../lib/router";
import {
  ruleTypeLabel,
  webhookEventLabel,
  webhookKindLabel,
} from "../lib/labels";

type Tab = "rules" | "parsers" | "webhooks" | "bot";

const VALID_TABS: Tab[] = ["rules", "parsers", "webhooks", "bot"];

function tabFromLocation(): Tab {
  const { subPath } = parseRoute(window.location.pathname);
  const seg = subPath.split("/")[0]?.toLowerCase() as Tab | undefined;
  return seg && VALID_TABS.includes(seg) ? seg : "rules";
}

const ALL_EVENTS = [
  { key: "task_completed", label: "任務完成" },
  { key: "task_failed", label: "任務失敗" },
  { key: "task_paused", label: "任務暫停（磁碟不足等）" },
  { key: "monitor_triggered", label: "頻道監聽觸發" },
];

export default function AutomationPage() {
  const [tab, setTab] = useState<Tab>(tabFromLocation);

  useEffect(() => {
    return subscribeRoute(() => setTab(tabFromLocation()));
  }, []);

  const switchTab = (next: Tab) => {
    setTab(next);
    navigatePath(`/automation/${next}`);
  };

  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-lg font-semibold">自動化與插件</h1>
        <p className="mt-1 text-xs text-dim">
          統一管理自動分類路由規則、JavaScript 外部網站解析插件、任務通知（Webhook / Exec Hook）與 Telegram Bot 遙控器。
        </p>
      </div>

      {/* 分頁籤（同步獨立子路徑 /automation/<tab>） */}
      <div className="flex flex-wrap gap-2 border-b border-line pb-2">
        {(
          [
            { key: "rules", label: "分類規則引擎", icon: Wand2 },
            { key: "parsers", label: "JS 解析器插件", icon: Code2 },
            { key: "webhooks", label: "Webhook / 通知", icon: Bell },
            { key: "bot", label: "Telegram Bot 遙控", icon: Bot },
          ] as { key: Tab; label: string; icon: typeof Wand2 }[]
        ).map((item) => {
          const Icon = item.icon;
          const active = tab === item.key;
          return (
            <a
              key={item.key}
              href={`/automation/${item.key}`}
              onClick={(e) => {
                if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
                  return;
                }
                e.preventDefault();
                switchTab(item.key);
              }}
              className={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-sm font-medium transition ${
                active
                  ? "bg-btn text-btn-text"
                  : "text-soft hover:bg-panel2 hover:text-main"
              }`}
            >
              <Icon className="h-4 w-4" />
              {item.label}
            </a>
          );
        })}
      </div>

      {tab === "rules" && <RulesTab />}
      {tab === "parsers" && <ParsersTab />}
      {tab === "webhooks" && <WebhooksTab />}
      {tab === "bot" && <BotConfigTab />}
    </div>
  );
}

// ── 1. 自動分類規則引擎 ──

function RulesTab() {
  const [rules, setRules] = useState<RoutingRule[]>([]);
  const [remotes, setRemotes] = useState<string[]>([]);
  const [loading, setLoading] = useState(true);
  const [modalOpen, setModalOpen] = useState(false);
  const [editingId, setEditingId] = useState<number | null>(null);
  const [presetOpen, setPresetOpen] = useState(false);
  const [presetRemote, setPresetRemote] = useState("");
  const [presetBasePath, setPresetBasePath] = useState("archive");

  const [form, setForm] = useState({
    name: "",
    enabled: true,
    priority: 100,
    rule_type: "filename_regex",
    pattern: "",
    target_remote: "",
    target_path: "",
    extract: false,
    keep_local: false,
    stream: false,
  });

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [rRes, rcRes] = await Promise.all([
        api.get<{ items: RoutingRule[] }>("/api/rules"),
        api
          .get<{ remotes: string[] }>("/api/rclone/remotes")
          .catch(() => ({ remotes: [] })),
      ]);
      setRules(rRes.items ?? []);
      const names = rcRes.remotes ?? [];
      setRemotes(names);
      if (names.length > 0) {
        setPresetRemote((cur) => cur || names[0]);
      }
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const openCreate = () => {
    setEditingId(null);
    setForm({
      name: "",
      enabled: true,
      priority: 100,
      rule_type: "filename_regex",
      pattern: `(?i)\\.(mp4|mkv)$`,
      target_remote: remotes[0] ?? "",
      target_path: "videos",
      extract: false,
      keep_local: false,
      stream: false,
    });
    setModalOpen(true);
  };

  const openEdit = (r: RoutingRule) => {
    setEditingId(r.id);
    setForm({
      name: r.name,
      enabled: r.enabled,
      priority: r.priority,
      rule_type: r.rule_type,
      pattern: r.pattern,
      target_remote: r.target_remote,
      target_path: r.target_path,
      extract: r.extract,
      keep_local: r.keep_local,
      stream: r.stream,
    });
    setModalOpen(true);
  };

  const submitForm = async () => {
    try {
      if (editingId) {
        await api.put(`/api/rules/${editingId}`, form);
        notify.success("已更新規則");
      } else {
        await api.post("/api/rules", form);
        notify.success("已新增規則");
      }
      setModalOpen(false);
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const toggleRule = async (r: RoutingRule) => {
    try {
      await api.put(`/api/rules/${r.id}`, { ...r, enabled: !r.enabled });
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const removeRule = async (id: number) => {
    try {
      await api.del(`/api/rules/${id}`);
      notify.success("已刪除規則");
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const importPresets = async () => {
    try {
      const res = await api.post<{ items: RoutingRule[] }>("/api/rules/presets", {
        target_remote: presetRemote,
        base_path: presetBasePath,
      });
      notify.success(`已匯入 ${(res.items ?? []).length} 條預設分類規則`);
      setPresetOpen(false);
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-xs text-dim">
          依優先級（數字愈小愈優先）比對檔名正則、訊息正文正則或相冊組（填{" "}
          <code className="rounded bg-panel2 px-1">NEW-FOR-ALBUM</code>{" "}
          可自動為相冊建立專屬子目錄）。
        </p>
        <div className="flex gap-2">
          <button
            type="button"
            className={`${secondaryBtn} inline-flex items-center gap-1.5`}
            onClick={() => setPresetOpen(true)}
          >
            <Sparkles className="h-3.5 w-3.5" />
            一鍵匯入 5 大預設分類
          </button>
          <button
            type="button"
            className={`${primaryBtn} inline-flex items-center gap-1.5`}
            onClick={openCreate}
          >
            <Plus className="h-3.5 w-3.5" />
            新增規則
          </button>
        </div>
      </div>

      {loading ? (
        <p className="text-sm text-dim">載入規則中…</p>
      ) : rules.length === 0 ? (
        <Card className="border border-line bg-panel">
          <Card.Content className="py-8 text-center text-sm text-dim">
            尚未建立自動分類規則，可點擊「一鍵匯入 5 大預設分類」快速開始。
          </Card.Content>
        </Card>
      ) : (
        <div className="space-y-2">
          {rules.map((r) => (
            <Card key={r.id} className="border border-line bg-panel">
              <Card.Content className="flex flex-wrap items-center justify-between gap-3 py-3">
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="rounded bg-panel2 px-1.5 py-0.5 text-xs font-mono text-dim">
                      P{r.priority}
                    </span>
                    <span className="text-sm font-medium text-main">{r.name}</span>
                    <StatusChip
                      status={r.enabled ? "enabled" : "disabled"}
                      label={r.enabled ? "啟用" : "停用"}
                    />
                    {r.extract && (
                      <span className="rounded bg-violet-500/15 px-1.5 py-0.5 text-xs text-violet-400">
                        自動解壓
                      </span>
                    )}
                    {r.stream && (
                      <span className="rounded bg-sky-500/15 px-1.5 py-0.5 text-xs text-sky-400">
                        流式直傳
                      </span>
                    )}
                  </div>
                  <div className="text-xs text-dim">
                    條件：<span className="font-medium text-soft">{ruleTypeLabel(r.rule_type)}</span> ={" "}
                    <code className="text-soft">{r.pattern}</code> → 目標：
                    <code className="text-main">
                      {r.target_remote || "(預設)"}:{r.target_path || "/"}
                    </code>
                  </div>
                </div>
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    className={`${secondaryBtn} text-xs`}
                    onClick={() => toggleRule(r)}
                  >
                    {r.enabled ? "停用" : "啟用"}
                  </button>
                  <button
                    type="button"
                    className={`${secondaryBtn} text-xs`}
                    onClick={() => openEdit(r)}
                  >
                    編輯
                  </button>
                  <button
                    type="button"
                    className="rounded-lg border border-red-500/30 px-2.5 py-1.5 text-xs text-red-400 hover:bg-red-500/10"
                    onClick={() => removeRule(r.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </Card.Content>
            </Card>
          ))}
        </div>
      )}

      {/* 新增 / 編輯規則彈窗 */}
      <Modal
        open={modalOpen}
        onClose={() => setModalOpen(false)}
        title={editingId ? "編輯分類規則" : "新增分類規則"}
        footer={
          <>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => setModalOpen(false)}
            >
              取消
            </button>
            <button type="button" className={primaryBtn} onClick={submitForm}>
              保存規則
            </button>
          </>
        }
      >
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="規則名稱">
            <input
              className={inputClass}
              value={form.name}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
              placeholder="例如：影片歸檔"
            />
          </Field>
          <Field label="優先級（數字愈小愈優先）">
            <input
              type="number"
              className={inputClass}
              value={form.priority}
              onChange={(e) =>
                setForm({ ...form, priority: Number(e.target.value) || 100 })
              }
            />
          </Field>
          <Field label="匹配類型">
            <CustomSelect
              value={form.rule_type}
              onValueChange={(v) => setForm({ ...form, rule_type: v })}
              options={[
                { value: "filename_regex", label: "檔名正則" },
                { value: "message_regex", label: "訊息正文正則" },
                { value: "is_album", label: "是否相冊組" },
              ]}
            />
          </Field>
          <Field
            label={
              form.rule_type === "is_album"
                ? "條件（true 或 false）"
                : "正則表達式"
            }
          >
            <input
              className={inputClass}
              value={form.pattern}
              onChange={(e) => setForm({ ...form, pattern: e.target.value })}
              placeholder={
                form.rule_type === "is_album" ? "true" : `(?i)\\.(mp4|mkv)$`
              }
            />
          </Field>
          <Field label="目標 Rclone Remote（留空沿用預設）">
            <input
              className={inputClass}
              list="rclone-remotes-list"
              value={form.target_remote}
              onChange={(e) =>
                setForm({ ...form, target_remote: e.target.value })
              }
              placeholder="例如：cloud"
            />
          </Field>
          <Field label="目標子目錄（填 NEW-FOR-ALBUM 自動為相冊建資料夾）">
            <input
              className={inputClass}
              value={form.target_path}
              onChange={(e) => setForm({ ...form, target_path: e.target.value })}
              placeholder="videos 或 NEW-FOR-ALBUM"
            />
          </Field>
        </div>

        <div className="flex flex-wrap gap-4 pt-1 text-xs text-soft">
          <label className="flex cursor-pointer items-center gap-2">
            <Checkbox
              checked={form.enabled}
              onCheckedChange={(c) => setForm({ ...form, enabled: c })}
            />
            <span>啟用此規則</span>
          </label>
          <label className="flex cursor-pointer items-center gap-2">
            <Checkbox
              checked={form.extract}
              onCheckedChange={(c) => setForm({ ...form, extract: c })}
            />
            <span>自動解壓壓縮包</span>
          </label>
          <label className="flex cursor-pointer items-center gap-2">
            <Checkbox
              checked={form.keep_local}
              onCheckedChange={(c) => setForm({ ...form, keep_local: c })}
            />
            <span>上傳後保留本機檔案</span>
          </label>
          <label className="flex cursor-pointer items-center gap-2">
            <Checkbox
              checked={form.stream}
              onCheckedChange={(c) => setForm({ ...form, stream: c })}
            />
            <span>流式直傳雲端（零磁碟落地）</span>
          </label>
        </div>
      </Modal>

      {/* 一鍵匯入預設分類彈窗 */}
      <Modal
        open={presetOpen}
        onClose={() => setPresetOpen(false)}
        title="一鍵匯入 5 大預設分類規則"
        size="md"
        footer={
          <>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => setPresetOpen(false)}
            >
              取消
            </button>
            <button
              type="button"
              className={primaryBtn}
              onClick={importPresets}
            >
              匯入預設規則
            </button>
          </>
        }
      >
        <p className="text-xs text-dim">
          將自動建立「影片、圖片、音訊、壓縮包（自動解壓）、相冊獨立目錄（NEW-FOR-ALBUM）」共 5 條常用規則。
        </p>
        <Field label="目標 Rclone Remote（留空代表沿用上傳頁預設）">
          <input
            className={inputClass}
            list="rclone-remotes-list"
            value={presetRemote}
            onChange={(e) => setPresetRemote(e.target.value)}
            placeholder="例如：cloud"
          />
        </Field>
        <Field label="基礎根目錄前綴">
          <input
            className={inputClass}
            value={presetBasePath}
            onChange={(e) => setPresetBasePath(e.target.value)}
            placeholder="archive"
          />
        </Field>
      </Modal>
      <datalist id="rclone-remotes-list">
        {remotes.map((r) => (
          <option key={r} value={r} />
        ))}
      </datalist>
    </div>
  );
}

// ── 2. JavaScript 解析器插件（純 Go goja 沙盒）──

function ParsersTab() {
  const [items, setItems] = useState<ParserPluginRow[]>([]);
  const [exampleScript, setExampleScript] = useState("");
  const [script, setScript] = useState("");
  const [enabled, setEnabled] = useState(true);
  const [saving, setSaving] = useState(false);

  const [testURL, setTestURL] = useState("");
  const [testing, setTesting] = useState(false);
  const [parseResult, setParseResult] = useState<ParseResult | null>(null);
  const [destName, setDestName] = useState("");

  const load = useCallback(async () => {
    try {
      const res = await api.get<{
        items: ParserPluginRow[];
        example_script?: string;
      }>("/api/parsers");
      setItems(res.items ?? []);
      if (res.example_script) setExampleScript(res.example_script);
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const saveScript = async () => {
    if (!script.trim()) {
      notify.error("請輸入插件腳本內容");
      return;
    }
    setSaving(true);
    try {
      await api.post("/api/parsers", { script, enabled });
      notify.success("已驗證並保存 JS 解析器插件");
      load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  const togglePlugin = async (p: ParserPluginRow) => {
    try {
      await api.post(`/api/parsers/${p.id}/toggle`, { enabled: !p.enabled });
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const deletePlugin = async (id: number) => {
    try {
      await api.del(`/api/parsers/${id}`);
      notify.success("已刪除插件");
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const runResolve = async (useEditorScript: boolean) => {
    if (!testURL.trim()) {
      notify.error("請先輸入要測試解析的網址");
      return;
    }
    setTesting(true);
    setParseResult(null);
    try {
      const res = await api.post<ParseResult>("/api/parsers/resolve", {
        url: testURL.trim(),
        script: useEditorScript ? script : "",
      });
      setParseResult(res);
      setDestName(res.title || res.site || "plugin_download");
      notify.success(
        `插件 ${res.plugin} 成功解析出 ${res.resources?.length ?? 0} 個資源`,
      );
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setTesting(false);
    }
  };

  const createDownloadFromResult = async () => {
    if (!parseResult || !parseResult.resources?.length) return;
    try {
      const task = await api.post<{ id: number }>("/api/external/tasks", {
        type: "direct_link",
        title: `插件解析: ${parseResult.title || parseResult.plugin}`,
        dest_name: destName.trim() || "plugin_download",
        urls: parseResult.resources.map((r) => ({
          url: r.url,
          file_name: r.filename,
        })),
        headers: parseResult.resources[0]?.headers,
      });
      notify.success(`已建立下載任務 #${task.id}`);
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  return (
    <div className="grid gap-6 lg:grid-cols-2">
      {/* 左側：已安裝插件 + 測試解析器 */}
      <div className="space-y-4">
        <Card className="border border-line bg-panel">
          <Card.Header>
            <Card.Title className="text-sm font-medium">
              已安裝 JS 解析器插件（{items.length}）
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              內建純 Go 沙盒（goja），相容 ABI v1（registerParser / ghttp / console），單次執行逾時 15 秒。
            </Card.Description>
          </Card.Header>
          <Card.Content className="space-y-2">
            {items.length === 0 ? (
              <p className="py-4 text-center text-xs text-dim">
                尚未安裝插件，可在右側載入內建 FxTwitter 範例並保存。
              </p>
            ) : (
              items.map((p) => (
                <div
                  key={p.id}
                  className="flex items-center justify-between gap-2 rounded-lg border border-line bg-panel2/40 p-2.5"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="text-sm font-medium text-main">
                        {p.name}
                      </span>
                      <span className="text-xs text-dim">v{p.version}</span>
                      <StatusChip
                        status={p.enabled ? "enabled" : "disabled"}
                        label={p.enabled ? "啟用" : "停用"}
                      />
                    </div>
                    {p.description && (
                      <p className="truncate text-xs text-dim">
                        {p.description}
                      </p>
                    )}
                  </div>
                  <div className="flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      className={`${secondaryBtn} px-2 py-1 text-xs`}
                      onClick={() => {
                        setScript(p.script);
                        setEnabled(p.enabled);
                      }}
                    >
                      載入編輯
                    </button>
                    <button
                      type="button"
                      className={`${secondaryBtn} px-2 py-1 text-xs`}
                      onClick={() => togglePlugin(p)}
                    >
                      {p.enabled ? "停用" : "啟用"}
                    </button>
                    <button
                      type="button"
                      className="rounded-lg border border-red-500/30 p-1.5 text-red-400 hover:bg-red-500/10"
                      onClick={() => deletePlugin(p.id)}
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                </div>
              ))
            )}
          </Card.Content>
        </Card>

        {/* 即時試跑解析與一鍵建任務 */}
        <Card className="border border-line bg-panel">
          <Card.Header>
            <Card.Title className="text-sm font-medium">
              即時試跑與一鍵建立下載任務
            </Card.Title>
          </Card.Header>
          <Card.Content className="space-y-3">
            <input
              className={inputClass}
              value={testURL}
              onChange={(e) => setTestURL(e.target.value)}
              placeholder="輸入要解析的網址，例如 https://x.com/user/status/..."
            />
            <div className="flex flex-wrap gap-2">
              <button
                type="button"
                disabled={testing}
                className={`${primaryBtn} inline-flex items-center gap-1.5 text-xs`}
                onClick={() => runResolve(false)}
              >
                <Play className="h-3.5 w-3.5" />
                以已啟用插件解析
              </button>
              <button
                type="button"
                disabled={testing || !script.trim()}
                className={`${secondaryBtn} inline-flex items-center gap-1.5 text-xs`}
                onClick={() => runResolve(true)}
              >
                以右側編輯器草稿試跑
              </button>
            </div>

            {parseResult && (
              <div className="space-y-2 rounded-lg border border-line bg-panel2/50 p-3 text-xs">
                <div className="font-medium text-main">
                  [{parseResult.plugin}] {parseResult.title || parseResult.url}
                </div>
                <ul className="max-h-36 space-y-1 overflow-y-auto text-dim">
                  {(parseResult.resources ?? []).map((r, idx) => (
                    <li key={idx} className="truncate">
                      • {r.filename || `resource_${idx + 1}`} — {r.url}
                    </li>
                  ))}
                </ul>
                <div className="flex flex-wrap items-center gap-2 pt-1">
                  <input
                    className={`${inputClass} flex-1 text-xs`}
                    value={destName}
                    onChange={(e) => setDestName(e.target.value)}
                    placeholder="保存資料夾名"
                  />
                  <button
                    type="button"
                    className={`${primaryBtn} text-xs`}
                    onClick={createDownloadFromResult}
                  >
                    一鍵建立下載任務
                  </button>
                </div>
              </div>
            )}
          </Card.Content>
        </Card>
      </div>

      {/* 右側：腳本編輯器 */}
      <Card className="border border-line bg-panel">
        <Card.Header className="flex flex-row items-center justify-between">
          <div>
            <Card.Title className="text-sm font-medium">
              插件腳本編輯器
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              以 metadata.name 識別，相同名稱保存時自動覆寫更新。
            </Card.Description>
          </div>
          {exampleScript && (
            <button
              type="button"
              className={`${secondaryBtn} text-xs`}
              onClick={() => setScript(exampleScript)}
            >
              載入 FxTwitter 範例
            </button>
          )}
        </Card.Header>
        <Card.Content className="space-y-3">
          <Textarea
            rows={18}
            className="min-h-[22rem] font-mono text-xs leading-relaxed"
            value={script}
            onChange={(e) => setScript(e.target.value)}
            placeholder={`registerParser({\n  metadata: { name: "my-site", version: "1.0.0", apiVersion: "1", description: "..." },\n  canHandle: function(url) { return false; },\n  parse: function(url) { return { title: "", resources: [] }; }\n});`}
          />
          <div className="flex items-center justify-between">
            <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
              <Checkbox
                checked={enabled}
                onCheckedChange={(c) => setEnabled(c)}
              />
              <span>保存後立即啟用</span>
            </label>
            <button
              type="button"
              disabled={saving}
              className={primaryBtn}
              onClick={saveScript}
            >
              {saving ? "驗證保存中…" : "驗證並保存插件"}
            </button>
          </div>
        </Card.Content>
      </Card>
    </div>
  );
}

// ── 3. Webhook / Exec Hook 通知 ──

function WebhooksTab() {
  const [hooks, setHooks] = useState<WebhookRow[]>([]);
  const [open, setOpen] = useState(false);
  const [editingId, setEditingId] = useState<number | null>(null);
  const [form, setForm] = useState({
    name: "",
    kind: "webhook",
    target: "",
    secret: "",
    keep_secret: false,
    events: ["task_completed", "task_failed"],
    enabled: true,
  });

  const load = useCallback(async () => {
    try {
      const res = await api.get<{ items: WebhookRow[] }>("/api/webhooks");
      setHooks(res.items ?? []);
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const openNew = () => {
    setEditingId(null);
    setForm({
      name: "",
      kind: "webhook",
      target: "",
      secret: "",
      keep_secret: false,
      events: ["task_completed", "task_failed"],
      enabled: true,
    });
    setOpen(true);
  };

  const openEdit = (h: WebhookRow) => {
    setEditingId(h.id);
    setForm({
      name: h.name,
      kind: h.kind,
      target: h.target,
      secret: "",
      keep_secret: h.has_secret,
      events: h.events ?? [],
      enabled: h.enabled,
    });
    setOpen(true);
  };

  const save = async () => {
    try {
      const payload = {
        ...form,
        keep_secret: form.keep_secret && !form.secret,
      };
      if (editingId) {
        await api.put(`/api/webhooks/${editingId}`, payload);
        notify.success("已更新通知目標");
      } else {
        await api.post("/api/webhooks", payload);
        notify.success("已新增通知目標");
      }
      setOpen(false);
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const testHook = async (id: number) => {
    try {
      await api.post(`/api/webhooks/${id}/test`);
      notify.success("已發送測試通知");
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const delHook = async (id: number) => {
    try {
      await api.del(`/api/webhooks/${id}`);
      notify.success("已刪除通知目標");
      load();
    } catch (e: any) {
      notify.error(e.message);
    }
  };

  const toggleEv = (ev: string) => {
    setForm((prev) => ({
      ...prev,
      events: prev.events.includes(ev)
        ? prev.events.filter((x) => x !== ev)
        : [...prev.events, ev],
    }));
  };

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <p className="text-xs text-dim">
          任務完成、失敗、暫停或頻道監聽觸發時，自動發送 HTTP Webhook（支援 HMAC-SHA256 簽章）或執行本機腳本。
        </p>
        <button
          type="button"
          className={`${primaryBtn} inline-flex items-center gap-1.5`}
          onClick={openNew}
        >
          <Plus className="h-3.5 w-3.5" />
          新增通知管道
        </button>
      </div>

      {hooks.length === 0 ? (
        <Card className="border border-line bg-panel">
          <Card.Content className="py-8 text-center text-sm text-dim">
            尚未設定任何 Webhook 或 Exec Hook。
          </Card.Content>
        </Card>
      ) : (
        <div className="space-y-2">
          {hooks.map((h) => (
            <Card key={h.id} className="border border-line bg-panel">
              <Card.Content className="flex flex-wrap items-center justify-between gap-3 py-3">
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="rounded bg-panel2 px-1.5 py-0.5 text-xs text-dim">
                      {webhookKindLabel(h.kind)}
                    </span>
                    <span className="text-sm font-medium text-main">
                      {h.name}
                    </span>
                    <StatusChip
                      status={h.enabled ? "enabled" : "disabled"}
                      label={h.enabled ? "啟用" : "停用"}
                    />
                    {h.has_secret && (
                      <span className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-xs text-emerald-400">
                        已簽章
                      </span>
                    )}
                  </div>
                  <div className="truncate text-xs text-dim">
                    目標：<code className="text-soft">{h.target}</code> · 訂閱：
                    {(h.events ?? []).map((ev) => webhookEventLabel(ev)).join("、") || "全部"}
                  </div>
                </div>
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    className={`${secondaryBtn} inline-flex items-center gap-1 text-xs`}
                    onClick={() => testHook(h.id)}
                  >
                    <Send className="h-3 w-3" />
                    測試
                  </button>
                  <button
                    type="button"
                    className={`${secondaryBtn} text-xs`}
                    onClick={() => openEdit(h)}
                  >
                    編輯
                  </button>
                  <button
                    type="button"
                    className="rounded-lg border border-red-500/30 p-1.5 text-red-400 hover:bg-red-500/10"
                    onClick={() => delHook(h.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </Card.Content>
            </Card>
          ))}
        </div>
      )}

      <Modal
        open={open}
        onClose={() => setOpen(false)}
        title={editingId ? "編輯通知管道" : "新增通知管道"}
        footer={
          <>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => setOpen(false)}
            >
              取消
            </button>
            <button type="button" className={primaryBtn} onClick={save}>
              保存
            </button>
          </>
        }
      >
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="名稱">
            <input
              className={inputClass}
              value={form.name}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
              placeholder="例如：Discord / 自建通知"
            />
          </Field>
          <Field label="管道類型">
            <CustomSelect
              value={form.kind}
              onValueChange={(v) => setForm({ ...form, kind: v })}
              options={[
                { value: "webhook", label: "HTTP Webhook（POST JSON）" },
                { value: "exec", label: "本機腳本（Exec Hook）" },
              ]}
            />
          </Field>
        </div>

        <Field
          label={
            form.kind === "webhook"
              ? "Webhook URL（https://...）"
              : "可執行檔路徑（透過 TG_ARCHIVE_* 環境變數傳參）"
          }
        >
          <input
            className={inputClass}
            value={form.target}
            onChange={(e) => setForm({ ...form, target: e.target.value })}
            placeholder={
              form.kind === "webhook"
                ? "https://example.com/webhook"
                : "/usr/local/bin/notify.sh"
            }
          />
        </Field>

        {form.kind === "webhook" && (
          <Field
            label="HMAC-SHA256 簽章密鑰（選填，寫入 X-TG-Archive-Signature）"
            hint={
              form.keep_secret ? "留空則沿用已保存密鑰" : undefined
            }
          >
            <input
              type="password"
              className={inputClass}
              value={form.secret}
              onChange={(e) => setForm({ ...form, secret: e.target.value })}
              placeholder={form.keep_secret ? "••••••••（留空保持不變）" : "選填"}
            />
          </Field>
        )}

        <div className="space-y-1.5">
          <span className="block text-xs font-medium text-soft">訂閱事件</span>
          <div className="flex flex-wrap gap-3 text-xs text-soft">
            {ALL_EVENTS.map((ev) => (
              <label key={ev.key} className="flex cursor-pointer items-center gap-2">
                <Checkbox
                  checked={form.events.includes(ev.key)}
                  onCheckedChange={() => toggleEv(ev.key)}
                />
                <span>{ev.label}</span>
              </label>
            ))}
          </div>
        </div>

        <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
          <Checkbox
            checked={form.enabled}
            onCheckedChange={(c) => setForm({ ...form, enabled: c })}
          />
          <span>啟用此通知管道</span>
        </label>
      </Modal>
    </div>
  );
}

// ── 4. Telegram Bot 遙控器設定 ──

function BotConfigTab() {
  const [cfg, setCfg] = useState<BotConfigView | null>(null);
  const [token, setToken] = useState("");
  const [usersText, setUsersText] = useState("");
  const [enabled, setEnabled] = useState(false);
  const [notifyEnabled, setNotifyEnabled] = useState(true);
  const [saving, setSaving] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await api.get<BotConfigView>("/api/bot/config");
      setCfg(res);
      setEnabled(res.enabled);
      setNotifyEnabled(res.notify_enabled);
      setUsersText((res.allowed_users ?? []).join(", "));
    } catch (e: any) {
      notify.error(e.message);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const save = async () => {
    const allowed_users = usersText
      .split(/[\s,]+/)
      .map((s) => Number(s.trim()))
      .filter((n) => Number.isFinite(n) && n !== 0);
    setSaving(true);
    try {
      await api.put("/api/bot/config", {
        enabled,
        notify_enabled: notifyEnabled,
        token: token.trim(),
        allowed_users,
      });
      setToken("");
      notify.success("Telegram Bot 遙控器設定已保存（熱生效，無需重啟）");
      load();
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setSaving(false);
    }
  };

  if (!cfg) return <p className="text-sm text-dim">載入設定中…</p>;

  return (
    <div className="max-w-2xl space-y-4">
      <Card className="border border-line bg-panel">
        <Card.Header className="flex flex-row items-center justify-between">
          <div>
            <Card.Title className="text-sm font-medium">
              Telegram Bot 遙控入口
            </Card.Title>
            <Card.Description className="text-xs text-dim">
              透過 @BotFather 建立機器人，直接轉發頻道貼文或貼上連結即可一鍵歸檔，不干擾主帳號 UserBot MTProto。
            </Card.Description>
          </div>
          <StatusChip
            status={cfg.enabled && cfg.token_set ? "enabled" : "disabled"}
            label={
              cfg.enabled && cfg.token_set
                ? "運行中"
                : cfg.token_set
                  ? "已停用"
                  : "未設定 Token"
            }
          />
        </Card.Header>
        <Card.Content className="space-y-4">
          <div className="flex flex-wrap gap-6 text-sm text-soft">
            <label className="flex cursor-pointer items-center gap-2">
              <Checkbox
                checked={enabled}
                onCheckedChange={(c) => setEnabled(c)}
              />
              <span>啟用 Bot 遙控器</span>
            </label>
            <label className="flex cursor-pointer items-center gap-2">
              <Checkbox
                checked={notifyEnabled}
                onCheckedChange={(c) => setNotifyEnabled(c)}
              />
              <span>任務完成／失敗時主動私訊通知管理員</span>
            </label>
          </div>

          <Field
            label="Bot Token（AES-GCM 加密儲存）"
            hint={cfg.token_set ? "已設定 Token，留空表示維持不變" : "向 @BotFather 取得"}
          >
            <input
              type="password"
              className={inputClass}
              value={token}
              onChange={(e) => setToken(e.target.value)}
              placeholder={
                cfg.token_set ? "••••••••（留空保持不變）" : "123456789:AAH..."
              }
            />
          </Field>

          <Field
            label="允許操作的管理員 User ID 清單（以逗號或空白分隔）"
            hint="僅白名單內的 Telegram 使用者可操作機器人"
          >
            <input
              className={inputClass}
              value={usersText}
              onChange={(e) => setUsersText(e.target.value)}
              placeholder="例如：123456789, 987654321"
            />
          </Field>

          <div className="flex justify-end">
            <button
              type="button"
              disabled={saving}
              className={primaryBtn}
              onClick={save}
            >
              {saving ? "保存中…" : "保存 Bot 設定"}
            </button>
          </div>
        </Card.Content>
      </Card>

      <Card className="border border-line bg-panel">
        <Card.Header>
          <Card.Title className="text-sm font-medium">支援指令與用法速查</Card.Title>
        </Card.Header>
        <Card.Content className="space-y-1.5 text-xs text-soft">
          <p>• 直接「轉發頻道貼文」或「傳送 t.me / telegra.ph / YouTube / X 連結」→ 彈出內聯按鈕一鍵歸檔或流式直傳</p>
          <p>• <code className="text-main">/status</code> — 查看總任務與進度統計</p>
          <p>• <code className="text-main">/tasks</code> — 查看最近 8 筆任務狀態</p>
          <p>• <code className="text-main">/rules</code> — 查看已設定的自動分類規則</p>
          <p>• <code className="text-main">/watch</code> — 查看頻道監聽清單</p>
          <p>• <code className="text-main">/transfer &lt;來源remote:路徑&gt; &lt;目的remote:路徑&gt; [正則]</code> — 建立 Rclone 跨雲互傳任務</p>
        </Card.Content>
      </Card>
    </div>
  );
}
