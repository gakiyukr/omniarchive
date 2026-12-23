-- 0007：分散式子節點（Worker Agent）、節點註冊權杖、任務租約與 Telegram 帳號單一節點綁定。

-- ══════════ 子節點清單 ══════════
CREATE TABLE IF NOT EXISTS nodes (
    id                TEXT    PRIMARY KEY,                 -- 'node_<hex>'
    name              TEXT    NOT NULL,                    -- 節點顯示名稱
    token_hash        TEXT    NOT NULL,                    -- SHA-256(node_secret)
    status            TEXT    NOT NULL DEFAULT 'offline',  -- online | offline | draining | disabled
    version           TEXT    NOT NULL DEFAULT '',         -- omniarchive 版本號
    os_arch           TEXT    NOT NULL DEFAULT '',         -- 例如 linux/amd64
    ip_addr           TEXT    NOT NULL DEFAULT '',         -- 最近心跳來源 IP
    tags_json         TEXT    NOT NULL DEFAULT '[]',       -- JSON 字串陣列（路由標籤）
    capabilities_json TEXT    NOT NULL DEFAULT '[]',       -- JSON 字串陣列（rclone/7z/chrome/ytdlp/...）
    max_concurrent    INTEGER NOT NULL DEFAULT 2,          -- 併發任務槽位上限
    running_count     INTEGER NOT NULL DEFAULT 0,          -- 當前正在執行的任務數
    free_bytes        INTEGER NOT NULL DEFAULT 0,          -- 工作目錄磁碟可用空間（位元組）
    total_bytes       INTEGER NOT NULL DEFAULT 0,          -- 工作目錄磁碟總空間（位元組）
    pending_command   TEXT    NOT NULL DEFAULT '',         -- 待執行維運指令：'' | 'upgrade' | 'install_chrome'
    last_error        TEXT    NOT NULL DEFAULT '',         -- 最近回報的異常或指令結果
    last_heartbeat_at INTEGER NOT NULL DEFAULT 0,          -- 最近心跳時間（UTC 毫秒）
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes (status, last_heartbeat_at);

-- ══════════ 一次性註冊安裝權杖 ══════════
CREATE TABLE IF NOT EXISTS node_enroll_tokens (
    token_hash          TEXT    PRIMARY KEY,                    -- SHA-256(enroll_token)
    node_name           TEXT    NOT NULL,
    tags_json           TEXT    NOT NULL DEFAULT '[]',
    max_concurrent      INTEGER NOT NULL DEFAULT 2,
    master_url          TEXT    NOT NULL DEFAULT '',            -- 綁定建權杖時核准的中控對外網址
    allow_insecure_http INTEGER NOT NULL DEFAULT 0,             -- 是否顯式允許內網 HTTP
    expires_at          INTEGER NOT NULL,                       -- 有效截止時間（UTC 毫秒）
    used_at             INTEGER NOT NULL DEFAULT 0,             -- 0 = 未使用
    used_node_id        TEXT    NOT NULL DEFAULT '',
    created_at          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_node_enroll_expires ON node_enroll_tokens (expires_at);

-- ══════════ Telegram 帳號單一節點綁定（空字串 = 中控本機；非空 = 指定子節點 ID）══════════
-- 單值欄位從資料庫層保證：每個 Telegram 帳號同一時間最多僅能分配給一個節點，
-- 杜絕中控與子節點或多台子節點同時連線同一個 auth_key 導致 AUTH_KEY_DUPLICATED。
ALTER TABLE accounts ADD COLUMN bound_node_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_accounts_bound_node ON accounts (bound_node_id, enabled);

-- ══════════ 任務節點歸屬與租約欄位 ══════════
ALTER TABLE tasks ADD COLUMN assigned_node_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN lease_until INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_tasks_node_lease ON tasks (assigned_node_id, status, lease_until);

-- ══════════ 檔案歸屬節點標記（空 = 中控本機）══════════
ALTER TABLE files ADD COLUMN node_id TEXT NOT NULL DEFAULT '';
