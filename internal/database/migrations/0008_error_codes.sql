-- 0008：統一報錯代碼（TGA-<CATEGORY>-<NNNN>）持久化欄位，供斷點續傳、自動重試與外部自動化使用。

ALTER TABLE tasks ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
ALTER TABLE task_items ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
ALTER TABLE uploads ADD COLUMN error_code TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_tasks_error_code ON tasks (error_code) WHERE error_code != '';
CREATE INDEX IF NOT EXISTS idx_items_error_code ON task_items (task_id, error_code) WHERE error_code != '';
