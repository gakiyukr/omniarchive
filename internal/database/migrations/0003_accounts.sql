-- 0003：多賬號支援（賬號卡片 + 逐任務下載分流）。
--
-- accounts 表：每張卡片對應一個 Telegram 賬號（獨立加密 session 檔）。
--   - session_path 指向 <data_dir>/sessions/<id>.enc（master.key AES-GCM 加密）；
--   - api_id / api_hash_enc 為賬號級 API 憑證（NULL = 共用全局憑證；
--     hash 以 AES-GCM 加密 base64 落庫，與 settings 表的 telegram.api_hash 同格式）；
--   - enabled = 0 的賬號保留 session 但不參與下載分流；
--   - 舊單賬號的 session.enc 由啟動遷移邏輯（service.MigrateLegacySession）
--     轉為第一張卡片，SQL 層不做檔案操作。
CREATE TABLE IF NOT EXISTS accounts (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    label        TEXT    NOT NULL,        -- 顯示名（缺省取 name / phone）
    phone        TEXT,
    tg_user_id   INTEGER,                 -- Telegram UserID（登入/匯入後回填）
    name         TEXT,                    -- 賬號顯示姓名
    username     TEXT,
    session_path TEXT    NOT NULL,
    api_id       INTEGER,
    api_hash_enc TEXT,
    enabled      INTEGER NOT NULL DEFAULT 1,
    last_used_at INTEGER,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);

-- 任務記錄本次下載使用的賬號（逐任務輪詢結果；NULL = 單賬號模式或未選擇）。
ALTER TABLE tasks ADD COLUMN account_id INTEGER;
