import { useEffect, useState } from "react";
import { Account, NodesListResponse, WorkerNode, api } from "../api";
import { CustomSelect } from "./ui/select";
import { Input } from "./ui/input";
import { statusLabel } from "../lib/labels";

export type NodePolicy = "auto" | "local" | "pin" | "tag";

export interface NodeTargetValue {
  nodePolicy: NodePolicy;
  targetNodeID: string;
  targetTagsText: string;
  targetAccountID: number;
}

export function defaultNodeTarget(): NodeTargetValue {
  return {
    nodePolicy: "auto",
    targetNodeID: "",
    targetTagsText: "",
    targetAccountID: 0,
  };
}

export function toNodePayload(v: NodeTargetValue): {
  node_policy?: string;
  target_node_id?: string;
  target_tags?: string[];
  target_account_id?: number;
} {
  const out: {
    node_policy?: string;
    target_node_id?: string;
    target_tags?: string[];
    target_account_id?: number;
  } = {};
  if (v.nodePolicy && v.nodePolicy !== "auto") {
    out.node_policy = v.nodePolicy;
  }
  if (v.nodePolicy === "pin" && v.targetNodeID) {
    out.target_node_id = v.targetNodeID;
  }
  if (v.nodePolicy === "tag") {
    const tags = v.targetTagsText
      .split(/[,，\s]+/)
      .map((s) => s.trim())
      .filter(Boolean);
    if (tags.length > 0) out.target_tags = tags;
  }
  if (v.targetAccountID > 0) {
    out.target_account_id = v.targetAccountID;
  }
  return out;
}

/**
 * 統一任務執行節點（與可選 Telegram 帳號）選擇元件。
 * 當集群尚未註冊任何子節點且未開啟帳號挑選時，不佔畫面高度保持極簡。
 */
export function NodeTargetField({
  value,
  onChange,
  showAccountPicker = false,
}: {
  value: NodeTargetValue;
  onChange: (next: NodeTargetValue) => void;
  showAccountPicker?: boolean;
}) {
  const [nodes, setNodes] = useState<WorkerNode[]>([]);
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [loaded, setLoaded] = useState(false);

  useEffect(() => {
    let active = true;
    const reqs: Promise<void>[] = [
      api
        .get<NodesListResponse>("/api/nodes")
        .then((res) => {
          if (active) setNodes(res.nodes ?? []);
        })
        .catch(() => {}),
    ];
    if (showAccountPicker) {
      reqs.push(
        api
          .get<{ accounts: Account[] }>("/api/telegram/accounts")
          .then((res) => {
            if (active) setAccounts((res.accounts ?? []).filter((a) => a.enabled));
          })
          .catch(() => {})
      );
    }
    Promise.all(reqs).finally(() => {
      if (active) setLoaded(true);
    });
    return () => {
      active = false;
    };
  }, [showAccountPicker]);

  if (!loaded) return null;
  if (nodes.length === 0 && (!showAccountPicker || accounts.length <= 1)) {
    return null;
  }

  const nodeNameMap = new Map(nodes.map((n) => [n.id, n.name]));
  const selectedAccount = accounts.find((a) => a.id === value.targetAccountID);

  const policyOptions = [
    { value: "auto", label: "自動均衡（任意可用節點）" },
    { value: "local", label: "僅中控本機執行" },
    ...(nodes.length > 0
      ? [
          { value: "pin", label: "指定子節點執行" },
          { value: "tag", label: "依節點標籤匹配" },
        ]
      : []),
  ];

  const nodeOptions = nodes.map((n) => ({
    value: n.id,
    label: `${n.name}（${statusLabel(n.status)} · ${n.running_count}/${n.max_concurrent}）`,
  }));

  const accountOptions = [
    { value: "0", label: "自動挑選可用帳號" },
    ...accounts.map((a) => {
      const loc = a.bound_node_id
        ? `子節點：${nodeNameMap.get(a.bound_node_id) ?? a.bound_node_id}`
        : "中控本機";
      return {
        value: String(a.id),
        label: `#${a.id} ${a.label}（${loc}）`,
      };
    }),
  ];

  const handleAccountChange = (raw: string) => {
    const accID = parseInt(raw, 10) || 0;
    const acc = accounts.find((a) => a.id === accID);
    if (acc && acc.bound_node_id) {
      onChange({
        ...value,
        targetAccountID: accID,
        nodePolicy: "pin",
        targetNodeID: acc.bound_node_id,
        targetTagsText: "",
      });
    } else if (acc && !acc.bound_node_id) {
      // 歸屬中控本機的帳號：強制收斂為中控本機，避免搭配 tag 或純中控模式卡死於 pending
      onChange({
        ...value,
        targetAccountID: accID,
        nodePolicy: "local",
        targetNodeID: "",
        targetTagsText: "",
      });
    } else {
      onChange({ ...value, targetAccountID: 0 });
    }
  };

  return (
    <div className="space-y-2 rounded-lg border border-line bg-panel2/40 p-3">
      <div className="grid gap-2.5 sm:grid-cols-2">
        {nodes.length > 0 && (
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">執行節點策略</label>
            <CustomSelect
              value={value.nodePolicy}
              onValueChange={(v) => {
                const nextPolicy = v as NodePolicy;
                const nextNodeID =
                  nextPolicy === "pin" ? value.targetNodeID || nodes[0]?.id || "" : "";
                // 若手動修改節點策略與目前選定帳號歸屬衝突，自動清除指定帳號避免送單衝突
                let nextAccountID = value.targetAccountID;
                if (selectedAccount) {
                  if (selectedAccount.bound_node_id) {
                    if (nextPolicy !== "pin" || nextNodeID !== selectedAccount.bound_node_id) {
                      nextAccountID = 0;
                    }
                  } else if (nextPolicy !== "local" && nextPolicy !== "auto") {
                    nextAccountID = 0;
                  }
                }
                onChange({
                  ...value,
                  nodePolicy: nextPolicy,
                  targetNodeID: nextNodeID,
                  targetAccountID: nextAccountID,
                });
              }}
              options={policyOptions}
            />
          </div>
        )}

        {value.nodePolicy === "pin" && nodes.length > 0 && (
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">目標子節點</label>
            <CustomSelect
              value={value.targetNodeID || nodes[0]?.id || ""}
              onValueChange={(v) => {
                const nextAccountID =
                  selectedAccount && selectedAccount.bound_node_id !== v
                    ? 0
                    : value.targetAccountID;
                onChange({ ...value, targetNodeID: v, targetAccountID: nextAccountID });
              }}
              options={nodeOptions}
            />
          </div>
        )}

        {value.nodePolicy === "tag" && nodes.length > 0 && (
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">
              目標節點標籤（逗號分隔）
            </label>
            <Input
              value={value.targetTagsText}
              onChange={(e) =>
                onChange({ ...value, targetTagsText: e.target.value })
              }
              placeholder="例如：jp, big-disk"
            />
          </div>
        )}

        {showAccountPicker && accounts.length > 0 && (
          <div className="space-y-1">
            <label className="text-xs font-medium text-soft">
              指定 Telegram 帳號（可選）
            </label>
            <CustomSelect
              value={String(value.targetAccountID)}
              onValueChange={handleAccountChange}
              options={accountOptions}
            />
          </div>
        )}
      </div>

      {showAccountPicker && selectedAccount && (
        <p className="text-[11px] text-dim">
          {selectedAccount.bound_node_id
            ? `此帳號已手動分配給子節點「${nodeNameMap.get(selectedAccount.bound_node_id) ?? selectedAccount.bound_node_id}」，系統將自動交由該節點獨佔執行，絕不觸發多端連線衝突。`
            : "此帳號歸屬中控本機；如需改由某台子節點下載，請先至「Telegram」頁面將該帳號分配給對應子節點。"}
        </p>
      )}
    </div>
  );
}
