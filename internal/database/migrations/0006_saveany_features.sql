-- 0006：擴展歸檔自動化、規則路由、中轉加速、Webhook 通知、JS 插件解析與元資料歸檔。

-- ══════════ 自動分類路由規則（FILENAME-REGEX / MESSAGE-REGEX / IS-ALBUM）══════════
CREATE TABLE IF NOT EXISTS routing_rules (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT    NOT NULL,
    enabled       INTEGER NOT NULL DEFAULT 1,
    priority      INTEGER NOT NULL DEFAULT 100, -- 數字越小越優先
    rule_type     TEXT    NOT NULL,             -- 'filename_regex' | 'message_regex' | 'is_album'
    pattern       TEXT    NOT NULL,             -- 正則表達式或 'true'/'false'
    target_remote TEXT    NOT NULL DEFAULT '',  -- rclone remote 名（空 = 使用預設）
    target_path   TEXT    NOT NULL DEFAULT '',  -- 遠端路徑或 'NEW-FOR-ALBUM'
    extract       INTEGER NOT NULL DEFAULT 0,
    keep_local    INTEGER NOT NULL DEFAULT 1,
    stream        INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_routing_rules_prio ON routing_rules (enabled, priority ASC, id ASC);

-- ══════════ Helper Bots（中轉頻道 Relay 單檔多路分塊下載加速池）══════════
CREATE TABLE IF NOT EXISTS helper_bots (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT    NOT NULL,
    token_enc    BLOB    NOT NULL, -- AES-256-GCM 加密的 Bot Token
    username     TEXT    NOT NULL DEFAULT '',
    enabled      INTEGER NOT NULL DEFAULT 1,
    last_used_at INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);

-- ══════════ 任務通知 Webhook / Exec Hook ══════════
CREATE TABLE IF NOT EXISTS webhooks (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL,
    kind       TEXT    NOT NULL DEFAULT 'webhook', -- 'webhook' | 'exec'
    target     TEXT    NOT NULL,                   -- HTTP URL 或本機可執行腳本路徑
    secret_enc BLOB,                               -- 可選 HMAC-SHA256 簽章密鑰（AES-GCM 加密）
    events     TEXT    NOT NULL DEFAULT '["task_completed","task_failed"]', -- JSON 陣列
    enabled    INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

-- ══════════ JavaScript 解析器插件（ABI v1）══════════
CREATE TABLE IF NOT EXISTS parser_plugins (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT    NOT NULL UNIQUE,
    version     TEXT    NOT NULL DEFAULT '1.0.0',
    description TEXT    NOT NULL DEFAULT '',
    author      TEXT    NOT NULL DEFAULT '',
    enabled     INTEGER NOT NULL DEFAULT 1,
    script      TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);

-- ══════════ 頻道監聽擴展：正文正則過濾 + 即時推送模式 ══════════
ALTER TABLE channel_monitors ADD COLUMN message_regex TEXT NOT NULL DEFAULT '';
ALTER TABLE channel_monitors ADD COLUMN realtime      INTEGER NOT NULL DEFAULT 0;

-- ══════════ 任務項目擴展：標準化元資料 JSON（Sidecar .meta.json 來源）══════════
ALTER TABLE task_items ADD COLUMN metadata_json TEXT;
