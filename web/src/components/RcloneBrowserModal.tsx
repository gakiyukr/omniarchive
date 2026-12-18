import { useCallback, useEffect, useRef, useState } from "react";
import { ChevronRight, File, Folder, FolderUp, RefreshCw } from "lucide-react";
import { api, humanBytes, RemoteEntry } from "../api";
import Modal from "./Modal";
import { notify } from "./toast-provider";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import { CustomSelect } from "./ui/select";

interface RcloneBrowserModalProps {
  open: boolean;
  onClose: () => void;
  remotes: string[];
  initialRemote?: string;
  initialPath?: string;
  title?: string;
  /** 選定目錄後的回調，回傳 (remoteName, dirPath) */
  onSelect: (remote: string, path: string) => void;
}

export default function RcloneBrowserModal({
  open,
  onClose,
  remotes,
  initialRemote = "",
  initialPath = "",
  title = "瀏覽 Rclone 遠端目錄",
  onSelect,
}: RcloneBrowserModalProps) {
  const [remote, setRemote] = useState(initialRemote || remotes[0] || "");
  const [path, setPath] = useState(initialPath.replace(/^\/+|\/+$/g, ""));
  const [dirsOnly, setDirsOnly] = useState(false);
  const [entries, setEntries] = useState<RemoteEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [errMsg, setErrMsg] = useState("");
  const prevOpenRef = useRef(false);
  const reqIdRef = useRef(0);

  // 僅在彈窗從關閉變開啟的瞬間初始化目標，避免父元件定時輪詢導致使用者瀏覽到一半跳回根目錄；
  // 若開啟時 remotes 尚未載入完成，待 remotes 到達且尚未選定時自動補選首個。
  useEffect(() => {
    if (open && !prevOpenRef.current) {
      setRemote(initialRemote || remotes[0] || "");
      setPath(initialPath.replace(/^\/+|\/+$/g, ""));
    } else if (open && !remote && remotes.length > 0) {
      setRemote(initialRemote || remotes[0]);
    }
    prevOpenRef.current = open;
  }, [open, initialRemote, initialPath, remotes, remote]);

  const load = useCallback(async (r: string, p: string, onlyDirs: boolean) => {
    const reqId = ++reqIdRef.current;
    if (!r) {
      setEntries([]);
      setLoading(false);
      return;
    }
    setLoading(true);
    setErrMsg("");
    try {
      const qs = new URLSearchParams({
        remote: r,
        path: p,
        dirs_only: onlyDirs ? "true" : "false",
      });
      const res = await api.get<{ entries: RemoteEntry[] }>(
        `/api/rclone/browse?${qs.toString()}`,
      );
      if (reqId !== reqIdRef.current) return;
      setEntries(res.entries ?? []);
    } catch (e: any) {
      if (reqId !== reqIdRef.current) return;
      setErrMsg(e.message || "讀取遠端目錄失敗");
      setEntries([]);
    } finally {
      if (reqId === reqIdRef.current) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    if (open && remote) {
      load(remote, path, dirsOnly);
    }
  }, [open, remote, path, dirsOnly, load]);

  const segments = path ? path.split("/").filter(Boolean) : [];

  const goParent = () => {
    if (segments.length <= 1) {
      setPath("");
    } else {
      setPath(segments.slice(0, -1).join("/"));
    }
  };

  const enterDir = (name: string) => {
    const next = path ? `${path}/${name}` : name;
    setPath(next);
  };

  const handleConfirm = () => {
    if (!remote) {
      notify.error("請先選擇 Rclone Remote");
      return;
    }
    onSelect(remote, path);
    onClose();
  };

  const remoteOptions =
    remotes.length > 0
      ? remotes.map((r) => ({ value: r, label: r }))
      : [{ value: "", label: "（無可用 Remote）", disabled: true }];

  return (
    <Modal
      open={open}
      onClose={onClose}
      title={title}
      subtitle={remote ? `${remote}:${path}` : "請選擇遠端儲存"}
      size="lg"
      footer={
        <>
          <Button variant="secondary" onPress={onClose}>
            取消
          </Button>
          <Button variant="primary" isDisabled={!remote} onPress={handleConfirm}>
            選定此目錄（{remote ? `${remote}:${path || "/"}` : "-"}）
          </Button>
        </>
      }
    >
      <div className="flex flex-wrap items-center gap-3">
        <CustomSelect
          className="w-48"
          value={remote}
          options={remoteOptions}
          onValueChange={(v) => {
            setRemote(v);
            setPath("");
          }}
        />

        <label className="flex cursor-pointer items-center gap-2 text-xs text-soft">
          <Checkbox
            checked={dirsOnly}
            onCheckedChange={(c) => setDirsOnly(c)}
          />
          <span>僅顯示資料夾</span>
        </label>

        <Button
          size="sm"
          variant="secondary"
          className="ml-auto"
          isDisabled={loading || !remote}
          onPress={() => load(remote, path, dirsOnly)}
        >
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          <span>重新整理</span>
        </Button>
      </div>

      {/* 麵包屑導覽 */}
      <div className="flex flex-wrap items-center gap-1 rounded-lg border border-line bg-panel2/50 px-3 py-2 text-xs">
        <button
          type="button"
          className="cursor-pointer font-medium text-main hover:underline"
          onClick={() => setPath("")}
        >
          {remote || "根目錄"}:
        </button>
        {segments.map((seg, idx) => (
          <span key={idx} className="inline-flex items-center gap-1">
            <ChevronRight className="h-3 w-3 text-dim" />
            <button
              type="button"
              className="cursor-pointer text-soft hover:text-main hover:underline"
              onClick={() => setPath(segments.slice(0, idx + 1).join("/"))}
            >
              {seg}
            </button>
          </span>
        ))}
      </div>

      {errMsg && (
        <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-500 dark:text-red-400">
          {errMsg}
        </div>
      )}

      <div className="max-h-72 overflow-y-auto divide-y divide-line rounded-xl border border-line">
        {path !== "" && (
          <button
            type="button"
            onClick={goParent}
            className="flex w-full cursor-pointer items-center gap-2 px-3 py-2 text-left text-xs text-soft transition-colors hover:bg-panel2"
          >
            <FolderUp className="h-4 w-4 text-dim" />
            <span>..（返回上一層）</span>
          </button>
        )}

        {loading ? (
          <div className="px-3 py-6 text-center text-xs text-dim">讀取遠端目錄中…</div>
        ) : entries.length === 0 ? (
          <div className="px-3 py-6 text-center text-xs text-dim">
            此目錄下沒有項目
          </div>
        ) : (
          entries.map((entry) => (
            <div
              key={entry.path || entry.name}
              className={`flex min-w-0 items-center justify-between px-3 py-2 text-xs transition-colors ${
                entry.is_dir ? "cursor-pointer hover:bg-panel2" : "text-soft"
              }`}
              onClick={() => {
                if (entry.is_dir) enterDir(entry.name);
              }}
            >
              <div className="flex min-w-0 items-center gap-2">
                {entry.is_dir ? (
                  <Folder className="h-4 w-4 shrink-0 text-amber-500" />
                ) : (
                  <File className="h-4 w-4 shrink-0 text-dim" />
                )}
                <span className="min-w-0 truncate font-medium text-main">{entry.name}</span>
              </div>
              <span className="ml-3 shrink-0 text-dim">
                {entry.is_dir ? "資料夾" : humanBytes(entry.size)}
              </span>
            </div>
          ))
        )}
      </div>
    </Modal>
  );
}
