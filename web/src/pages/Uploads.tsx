import { useCallback, useEffect, useState } from "react";
import { ArrowRightLeft, FolderOpen } from "lucide-react";
import { api } from "../api";
import Modal, { Field, inputClass, primaryBtn, secondaryBtn } from "../components/Modal";
import RcloneBrowserModal from "../components/RcloneBrowserModal";
import { notify } from "../components/toast-provider";
import { Button } from "../components/ui/button";
import { Card } from "../components/ui/card";
import { Input } from "../components/ui/input";
import { CustomSelect } from "../components/ui/select";
import RcloneConfigEditor from "./RcloneConfigEditor";

// GET /api/settings 的 upload 片段（後端以 settings 表為準回讀）。
interface UploadSettingsView {
  upload?: {
    default_remote?: string;
    default_remote_path?: string;
    default_folder?: string;
  };
}

// 預設上傳目標設定（存 settings 表，熱生效；任務建立時自動套用）
function UploadTargetSettings({ reloadKey }: { reloadKey: number }) {
  const [remotes, setRemotes] = useState<string[]>([]);
  const [remote, setRemote] = useState("");
  const [path, setPath] = useState("");
  const [folder, setFolder] = useState("");
  const [busy, setBusy] = useState(false);
  const [browserOpen, setBrowserOpen] = useState(false);
  const [transferOpen, setTransferOpen] = useState(false);
  const [transferSrc, setTransferSrc] = useState("");
  const [transferDst, setTransferDst] = useState("");
  const [transferFilter, setTransferFilter] = useState("");
  const [transferBrowseSide, setTransferBrowseSide] = useState<"src" | "dst" | null>(null);

  useEffect(() => {
    api
      .get<{ remotes: string[] }>("/api/rclone/remotes")
      .then((d) => setRemotes(d.remotes ?? []))
      .catch((e) => notify.error(e.message));
    api
      .get<UploadSettingsView>("/api/settings")
      .then((s) => {
        setRemote(s.upload?.default_remote ?? "");
        setPath(s.upload?.default_remote_path ?? "");
        setFolder(s.upload?.default_folder ?? "");
      })
      .catch((e) => notify.error(e.message));
  }, [reloadKey]);

  const save = async () => {
    const cleanRemote = remote.trim();
    const cleanPath = path.trim();
    const cleanFolder = folder.trim();
    setBusy(true);
    try {
      const view = await api.put<UploadSettingsView>("/api/settings", {
        "upload.default_remote": cleanRemote,
        "upload.default_remote_path": cleanPath,
        "upload.default_folder": cleanFolder,
      });
      const savedRemote = view.upload?.default_remote ?? "";
      const savedPath = view.upload?.default_remote_path ?? "";
      const savedFolder = view.upload?.default_folder ?? "";
      setRemote(savedRemote);
      setPath(savedPath);
      setFolder(savedFolder);
      if (savedRemote !== cleanRemote || savedPath !== cleanPath || savedFolder !== cleanFolder) {
        notify.error("保存後回讀值不一致，請檢查服務狀態後重試");
        return;
      }
      notify.success("已保存上傳預設目標（新任務建立時自動套用）");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  const remoteOptions = [
    { value: "", label: "無預設 Remote（清除）" },
    ...(remote && !remotes.includes(remote)
      ? [{ value: remote, label: `${remote}（已保存，目前不可用）` }]
      : []),
    ...remotes.map((r) => ({ value: r, label: r })),
  ];

  const createTransfer = async () => {
    if (!transferSrc.trim() || !transferDst.trim()) {
      notify.error("請填寫來源與目的 remote:路徑");
      return;
    }
    setBusy(true);
    try {
      const t = await api.post<{ id: number }>("/api/rclone/transfer", {
        source_remote: transferSrc.trim(),
        target_remote: transferDst.trim(),
        filter: transferFilter.trim(),
      });
      notify.success(`跨雲互傳任務 #${t.id} 已排入佇列`);
      setTransferOpen(false);
      setTransferSrc("");
      setTransferDst("");
      setTransferFilter("");
    } catch (e: any) {
      notify.error(e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card className="border border-line bg-panel">
      <Card.Header className="flex flex-row flex-wrap items-center justify-between gap-2">
        <div>
          <Card.Title className="text-sm font-medium">預設上傳目標</Card.Title>
        </div>
        <Button
          variant="secondary"
          size="sm"
          onPress={() => setTransferOpen(true)}
        >
          <ArrowRightLeft className="h-3.5 w-3.5" />
          <span>跨雲互傳（rclone copy）</span>
        </Button>
      </Card.Header>
      <Card.Content className="p-4 text-sm">
        <div className="flex flex-row flex-wrap items-center gap-2">
          <CustomSelect
            className="w-48"
            value={remote}
            options={remoteOptions}
            onValueChange={setRemote}
          />
          <Input
            className="w-56"
            placeholder="遠端路徑（如 archive/media）"
            value={path}
            onChange={(e) => setPath(e.target.value)}
          />
          <Button
            variant="secondary"
            size="sm"
            isDisabled={remotes.length === 0}
            onPress={() => setBrowserOpen(true)}
          >
            <FolderOpen className="h-3.5 w-3.5" />
            <span>瀏覽目錄</span>
          </Button>
          <Input
            className="w-56"
            placeholder="資料夾名（選填；留空 = 與本機同名）"
            value={folder}
            onChange={(e) => setFolder(e.target.value)}
          />
          <Button variant="primary" size="sm" isDisabled={busy} onPress={save}>
            {busy ? "保存中…" : "保存"}
          </Button>
        </div>
      </Card.Content>

      {/* 預設目標目錄瀏覽器 */}
      <RcloneBrowserModal
        open={browserOpen}
        onClose={() => setBrowserOpen(false)}
        remotes={remotes}
        initialRemote={remote || remotes[0] || ""}
        initialPath={path}
        title="選擇預設上傳遠端目錄"
        onSelect={(r, p) => {
          setRemote(r);
          setPath(p);
        }}
      />

      {/* 跨 Remote 互傳彈窗 */}
      <Modal
        open={transferOpen}
        onClose={() => setTransferOpen(false)}
        title="Rclone 跨雲互傳（remote → remote）"
        footer={
          <>
            <button
              type="button"
              className={secondaryBtn}
              onClick={() => setTransferOpen(false)}
            >
              取消
            </button>
            <button
              type="button"
              disabled={busy}
              className={primaryBtn}
              onClick={createTransfer}
            >
              {busy ? "建立中…" : "開始跨雲互傳"}
            </button>
          </>
        }
      >
        <Field label="來源目標（remote:path）">
          <div className="flex gap-2">
            <input
              className={inputClass}
              value={transferSrc}
              onChange={(e) => setTransferSrc(e.target.value)}
              placeholder="例如：cloudA:archive/source"
            />
            <button
              type="button"
              className={`${secondaryBtn} shrink-0 text-xs`}
              onClick={() => setTransferBrowseSide("src")}
            >
              瀏覽
            </button>
          </div>
        </Field>
        <Field label="目的目標（remote:path）">
          <div className="flex gap-2">
            <input
              className={inputClass}
              value={transferDst}
              onChange={(e) => setTransferDst(e.target.value)}
              placeholder="例如：cloudB:backup/target"
            />
            <button
              type="button"
              className={`${secondaryBtn} shrink-0 text-xs`}
              onClick={() => setTransferBrowseSide("dst")}
            >
              瀏覽
            </button>
          </div>
        </Field>
        <Field label="檔名正則過濾（選填）">
          <input
            className={inputClass}
            value={transferFilter}
            onChange={(e) => setTransferFilter(e.target.value)}
            placeholder={`例如：\\.(mp4|mkv)$`}
          />
        </Field>
      </Modal>

      <RcloneBrowserModal
        open={transferBrowseSide !== null}
        onClose={() => setTransferBrowseSide(null)}
        remotes={remotes}
        title={transferBrowseSide === "src" ? "選擇來源遠端目錄" : "選擇目的遠端目錄"}
        onSelect={(r, p) => {
          const val = `${r}:${p}`;
          if (transferBrowseSide === "src") setTransferSrc(val);
          if (transferBrowseSide === "dst") setTransferDst(val);
        }}
      />
    </Card>
  );
}

// 遠端儲存頁：預設上傳目標、跨雲互傳與 rclone 配置編輯器。
export default function Uploads() {
  const [remotesVersion, setRemotesVersion] = useState(0);
  const bumpRemotes = useCallback(() => setRemotesVersion((v) => v + 1), []);

  return (
    <div className="space-y-4">
      <h1 className="text-lg font-semibold">遠端儲存</h1>
      <UploadTargetSettings reloadKey={remotesVersion} />
      <RcloneConfigEditor onChanged={bumpRemotes} />
    </div>
  );
}
