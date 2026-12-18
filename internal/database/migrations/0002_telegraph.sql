-- 0002：Telegraph 圖片下載支援。
--
-- task_items.source_url 保存非 Telegram 來源（目前為 telegra.ph 圖片）的原始
-- URL，供 Worker 以 HTTP 下載與 .part 斷點續傳；Telegram 媒體項目此欄為 NULL。
-- 既有資料不受影響（ADD COLUMN 對 SQLite 為常數時間的 schema 變更）。
ALTER TABLE task_items ADD COLUMN source_url TEXT;
