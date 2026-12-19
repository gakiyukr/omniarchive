import { useState } from "react";
import Modal, { secondaryBtn } from "../components/Modal";
import ExternalDownload from "./ExternalDownload";
import LinkDownload from "./LinkDownload";
import MediaFireDownload from "./MediaFireDownload";
import TelegraphDownload from "./TelegraphDownload";

// 「+ 新增任務」彈窗：四種來源分頁——Telegram 連結（t.me）、Telegraph
// 網頁圖片（telegra.ph）、MediaFire 網盤（單檔／資料夾）與外部下載源（yt-dlp / 直鏈 / Aria2 / JS 插件）。

type Source = "telegram" | "telegraph" | "mediafire" | "external";

const TABS: { key: Source; label: string }[] = [
  { key: "telegram", label: "Telegram 連結" },
  { key: "telegraph", label: "Telegraph 圖片" },
  { key: "mediafire", label: "MediaFire" },
  { key: "external", label: "外部下載 / 插件" },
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
  // 由各分頁透過 Portal 將「建立任務」按鈕掛載至彈窗底部，與「關閉」並列
  const [footerSlot, setFooterSlot] = useState<HTMLDivElement | null>(null);

  return (
    <Modal
      open={open}
      onClose={onClose}
      title="新增任務"
      subtitle="從 Telegram 訊息、Telegraph、MediaFire 或外部連結建立下載任務；任務由調度器自動分派執行。"
      size="lg"
      footer={
        <>
          <button type="button" className={secondaryBtn} onClick={onClose}>
            關閉
          </button>
          <div ref={setFooterSlot} className="contents" />
        </>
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
            footerSlot={footerSlot}
            onChanged={() => onCreated()}
            onCreated={() => {
              onCreated("任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        ) : source === "telegraph" ? (
          <TelegraphDownload
            footerSlot={footerSlot}
            onChanged={() => onCreated()}
            onCreated={() => {
              onCreated("任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        ) : source === "mediafire" ? (
          <MediaFireDownload
            footerSlot={footerSlot}
            onCreated={(msg) => {
              onCreated(msg || "MediaFire 下載任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        ) : (
          <ExternalDownload
            footerSlot={footerSlot}
            onCreated={(msg) => {
              onCreated(msg || "外部下載任務已建立，調度器將自動執行。");
              onClose();
            }}
          />
        )}
      </div>
    </Modal>
  );
}
