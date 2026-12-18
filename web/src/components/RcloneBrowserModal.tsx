import { useCallback, useEffect, useState } from "react";
import { ChevronRight, File, Folder, FolderUp, RefreshCw } from "lucide-react";
import { api, humanBytes, RemoteEntry } from "../api";
import Modal, { primaryBtn, secondaryBtn, selectClass } from "./Modal";
import { notify } from "./toast-provider";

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

  useEffect(() => {
    if (!open) return;
    setRemote(initialRemote || remotes[0] || "");
    setPath(initialPath.replace(/^\/+|\/+$/g, ""));
  }, [open, initialRemote, initialPath, remotes]);

  const load = useCallback(async (r: string, p: string, onlyDirs: boolean) => {
    if (!r) {
      setEntries([]);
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
      setEntries(res.entries ?? []);
    } catch (e: any) {
      setErrMsg(e.message || "讀取遠端目錄失敗");
      setEntries([]);
    } finally {
      setLoading(false);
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

  return (
    <Modal
      open={open}
      onClose={onClose}
      title={title}
      subtitle={remote ? `${remote}:${path}` : "請選擇遠端儲存"}
      size="lg"
      footer={
        <>
          <button type="button" className={secondaryBtn} onClick={onClose}>
            取消
          </button>
          <button
            type="button"
            className={primaryBtn}
            disabled={!remote}
            onClick={handleConfirm}
          >
            選定此目錄（{remote ? `${remote}:${path || "/"}` : "-"}）
          </button>
        </>
      }
    >
      <div className="flex flex-wrap items-center gap-2">
        <select
          className={`${selectClass} w-44`}
          value={remote}
          onChange={(e) => {
            setRemote(e.target.value);
            setPath("");
          }}
        >
          {remotes.length === 0 && <option value="">（無可用 Remote）</option>}
          {remotes.map((r) => (
            <option key={r} value={r}>
              {r}
            </option>
          ))}
        </select>

        <label className="flex items-center gap-1.5 text-xs text-soft">
          <input
            type="checkbox"
            checked={dirsOnly}
            onChange={(e) => setDirsOnly(e.target.checked)}
          />
          僅顯示資料夾
        </label>

        <button
          type="button"
          className={`${secondaryBtn} ml-auto inline-flex items-center gap-1 text-xs`}
          disabled={loading || !remote}
          onClick={() => load(remote, path, dirsOnly)}
        >
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          重新整理
        </button>
      </div>

      {/* 麵包屑導覽 */}
      <div className="flex flex-wrap items-center gap-1 rounded-lg border border-line bg-panel2/50 px-3 py-1.5 text-xs">
        <button
          type="button"
          className="font-medium text-main hover:underline"
          onClick={() => setPath("")}
        >
          {remote || "根目錄"}:
        </button>
        {segments.map((seg, idx) => (
          <span key={idx} className="inline-flex items-center gap-1">
            <ChevronRight className="h-3 w-3 text-dim" />
            <button
              type="button"
              className="text-soft hover:text-main hover:underline"
              onClick={() => setPath(segments.slice(0, idx + 1).join("/"))}
            >
              {seg}
            </button>
          </span>
        ))}
      </div>

      {errMsg && (
        <div className="rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-400">
          {errMsg}
        </div>
      )}

      <div className="max-h-72 overflow-y-auto rounded-lg border border-line divide-y divide-line">
        {path !== "" && (
          <button
            type="button"
            onClick={goParent}
            className="flex w-full items-center gap-2 px-3 py-2 text-left text-xs text-soft hover:bg-panel2"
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
              className={`flex items-center justify-between px-3 py-2 text-xs ${
                entry.is_dir ? "cursor-pointer hover:bg-panel2" : "text-soft"
              }`}
              onClick={() => {
                if (entry.is_dir) enterDir(entry.name);
              }}
            >
              <div className="flex min-w-0 items-center gap-2">
                {entry.is_dir ? (
                  <Folder className="h-4 w-4 shrink-0 text-amber-400" />
                ) : (
                  <File className="h-4 w-4 shrink-0 text-dim" />
                )}
                <span className="truncate font-medium text-main">{entry.name}</span>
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
