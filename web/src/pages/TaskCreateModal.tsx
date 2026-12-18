import { useState } from "react";
import Modal, { secondaryBtn } from "../components/Modal";
import LinkDownload from "./LinkDownload";
import TelegraphDownload from "./TelegraphDownload";

// 「+ 新增任務」彈窗：兩種來源分頁——Telegram 連結（t.me）與 Telegraph
// 網頁圖片（telegra.ph）。建立成功即關閉彈窗，由任務頁顯示結果。

type Source = "telegram" | "telegraph";

const TABS: { key: Source; label: string }[] = [
  { key: "telegram", label: "Telegram 連結" },
  { key: "telegraph", label: "Telegraph 圖片" },
];

export default function TaskCreateModal({
  open,
  onClose,
  onCreated,
}: {
  open: boolean;
  onClose: () => void;
  onCreated: (message?: string) => void;
}) {
  const [source, setSource] = useState<Source>("telegram");

  return (
    <Modal
      open={open}
      onClose={onClose}
      title="新增任務"
      subtitle="從 Telegram 訊息或 Telegraph 頁面建立下載任務；任務由調度器自動分派執行。"
      size="lg"
      footer={
        <button className={secondaryBtn} onClick={onClose}>
          關閉
        </button>
      }
    >
      <div className="space-y-4">
        <div className="flex gap-1 rounded-full border border-line bg-panel2 p-1 text-sm">
          {TABS.map((t) => (
            <button
              key={t.key}
              onClick={() => setSource(t.key)}
              className={`flex-1 rounded-full px-3 py-1.5 transition ${
                source === t.key ? "bg-btn font-medium text-btn-text" : "text-soft hover:text-main"
              }`}
            >
              {t.label}
            </button>
          ))}
        </div>

        {source === "telegram" ? (
          <LinkDownload
            onChanged={() => onCreated()}
            onCreated={() => {
              onCreated("任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        ) : (
          <TelegraphDownload
            onChanged={() => onCreated()}
            onCreated={() => {
              onCreated("任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        )}
      </div>
    </Modal>
  );
}
