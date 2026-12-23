-- 0001_init.sql：omniarchive 首版完整 Schema（架構文件 PHASE1-ARCHITECTURE.md v1.1 §5）。
--
-- 約定：
--   * 全部時間欄位為 UTC 毫秒整數（UnixMilli）。
--   * 聊天以 peer_type + peer_id 複合主鍵引用（MTProto Peer 語意），
--     API/路徑層以 "<peer_type>:<peer_id>" 編碼呈現。
--   * 媒體身份為自建 media_key（'doc:<document_id>' / 'photo:<photo_id>'），
--     不使用 Bot API 的 file_unique_id；內容級去重以 SHA-256 為準。
--   * task_items.status 為管道位置語意（含 failed_dl/failed_ex/failed_up），
--     重試只重執行失敗階段，已完成階段一律保留。

-- ══════════ 聊天（MTProto Peer 複合主鍵）══════════
CREATE TABLE IF NOT EXISTS chats (
    peer_type               TEXT    NOT NULL, -- 'user' | 'chat' | 'channel'
    peer_id                 INTEGER NOT NULL, -- Telegram 原生 ID（UserID/ChatID/ChannelID，正數原值）
    title                   TEXT    NOT NULL,
    username                TEXT,
    access_hash             INTEGER,          -- NULL 允許：chat 型永不需要；channel/user 未同步前為 NULL
    chat_kind               TEXT,             -- 細分展示用：broadcast|megagroup|basic_group|private
    last_scanned_message_id INTEGER NOT NULL DEFAULT 0, -- 增量掃描水位線
    last_synced_at          INTEGER,          -- 上次聊天列表同步時間
    created_at              INTEGER NOT NULL,
    updated_at              INTEGER NOT NULL,
    PRIMARY KEY (peer_type, peer_id)
);
CREATE INDEX IF NOT EXISTS idx_chats_title ON chats (title);

-- ══════════ 消息（掃描結果，只讀事實記錄）══════════
CREATE TABLE IF NOT EXISTS messages (
    peer_type      TEXT    NOT NULL,
    peer_id        INTEGER NOT NULL,
    message_id     INTEGER NOT NULL,
    date           INTEGER NOT NULL,          -- 消息時間（UTC 秒）
    text           TEXT,                      -- 正文/caption
    media_type     TEXT,                      -- photo|video|animation|document|audio|video_note|sticker|archive|NULL
    file_name      TEXT,
    file_size      INTEGER,
    mime_type      TEXT,                      -- Document.MimeType（壓縮包候選篩選依據之一）
    media_key      TEXT,                      -- 'doc:<id>' / 'photo:<id>'
    media_group_id TEXT,                      -- 相冊組（album）
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (peer_type, peer_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_messages_peer_date ON messages (peer_type, peer_id, date DESC);
CREATE INDEX IF NOT EXISTS idx_messages_media     ON messages (peer_type, peer_id, media_type, date DESC);
CREATE INDEX IF NOT EXISTS idx_messages_key       ON messages (media_key);
CREATE INDEX IF NOT EXISTS idx_messages_size      ON messages (peer_type, peer_id, file_size);

-- ══════════ 任務 ══════════
CREATE TABLE IF NOT EXISTS tasks (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    type         TEXT    NOT NULL,            -- 'media_download' | 'archive' | 'upload'
    peer_type    TEXT,                        -- 來源 Peer；NULL = 無來源（如純上傳任務）
    peer_id      INTEGER,
    title        TEXT    NOT NULL,
    status       TEXT    NOT NULL DEFAULT 'pending',
                 -- pending|scanning|downloading|extracting|uploading|completed|failed|paused|cancelled
    phase        TEXT,                        -- 暫停/失敗前的階段，恢復依據
    config       TEXT    NOT NULL DEFAULT '{}', -- JSON 任務參數
    fingerprint  TEXT,                        -- 防重複建立：(type,peer_type,peer_id,規範化參數) 雜湊
    total_items  INTEGER NOT NULL DEFAULT 0,
    done_items   INTEGER NOT NULL DEFAULT 0,
    failed_items INTEGER NOT NULL DEFAULT 0,
    total_bytes  INTEGER NOT NULL DEFAULT 0,
    done_bytes   INTEGER NOT NULL DEFAULT 0,  -- 下載/上傳共用，按 phase 語意
    error        TEXT,                        -- 最近一次錯誤（永不包含密碼）
    attempts     INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    started_at   INTEGER,
    completed_at INTEGER,
    updated_at   INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_fingerprint ON tasks (fingerprint) WHERE fingerprint IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks (status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_peer   ON tasks (peer_type, peer_id, created_at DESC);

-- ══════════ 任務項目（恢復最小單位；status 為「管道位置」語意）══════════
CREATE TABLE IF NOT EXISTS task_items (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id         INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    peer_type       TEXT    NOT NULL,
    peer_id         INTEGER NOT NULL,
    message_id      INTEGER NOT NULL,
    media_type      TEXT,
    file_name       TEXT,
    file_size       INTEGER,
    mime_type       TEXT,
    media_key       TEXT,
    status          TEXT    NOT NULL DEFAULT 'pending',
                    -- 管道位置：pending|downloading|downloaded|extracting|extracted|uploading|done|skipped
                    --          |failed_dl|failed_ex|failed_up
    skip_reason     TEXT,                     -- skipped 必帶：duplicate/duplicate_content/filtered/not_an_archive/...
    local_path      TEXT,                     -- 下載產物（.part 完成後原子 rename）
    part_offset     INTEGER,                  -- .part 已驗證前綴長度（斷點續傳起點）
    archive_format  TEXT,                     -- 下載後魔術字元驗證出的實際格式 zip|7z|rar|none
    format_mismatch INTEGER NOT NULL DEFAULT 0, -- 副檔名/MIME 候選與實際格式不符
    extracted_dir   TEXT,                     -- 解壓產物目錄
    content_hash    TEXT,                     -- SHA-256 hex（下載完成時計算）
    attempts        INTEGER NOT NULL DEFAULT 0,
    error           TEXT,                     -- 最近失敗原因（永不包含密碼）
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (task_id, peer_type, peer_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_items_task_status ON task_items (task_id, status);
CREATE INDEX IF NOT EXISTS idx_items_status      ON task_items (status) WHERE status NOT IN ('done','skipped');

-- ══════════ 檔案登記（media_key 身份去重 + SHA-256 內容去重 + 上傳追蹤）══════════
CREATE TABLE IF NOT EXISTS files (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_key     TEXT    NOT NULL UNIQUE,    -- 'doc:<id>' / 'photo:<id>'（身份級去重鍵）
    content_hash  TEXT,                       -- SHA-256 hex（下載完成後填入；內容級去重鍵）
    file_name     TEXT,
    file_size     INTEGER,
    mime_type     TEXT,
    local_path    TEXT,                       -- 當前本地位置（上傳後視清理策略更新）
    upload_status TEXT    NOT NULL DEFAULT 'none', -- none|pending|uploaded|failed
    remote_name   TEXT,                       -- rclone remote
    remote_path   TEXT,
    ref_count     INTEGER NOT NULL DEFAULT 0, -- 引用該檔案的 task_items 數（歸零才允許清理）
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_files_hash   ON files (content_hash);
CREATE INDEX IF NOT EXISTS idx_files_upload ON files (upload_status);

-- ══════════ 解壓記錄 ══════════
CREATE TABLE IF NOT EXISTS extractions (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    task_item_id   INTEGER NOT NULL REFERENCES task_items(id) ON DELETE CASCADE,
    archive_format TEXT,                      -- zip|7z|rar（魔術字元驗證後的實際格式）
    status         TEXT    NOT NULL,          -- pending|success|failed|wrong_password|skipped
    password_id    INTEGER REFERENCES passwords(id), -- 命中的密碼（只存 id，不存明文）
    extracted_dir  TEXT,
    file_count     INTEGER,
    total_size     INTEGER,                   -- l -slt 預估解壓大小（bomb 防護依據）
    error          TEXT,                      -- 失敗原因（退出碼 + stderr 摘要；不含密碼）
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL
);

-- ══════════ 上傳嘗試記錄 ══════════
CREATE TABLE IF NOT EXISTS uploads (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    task_item_id INTEGER REFERENCES task_items(id) ON DELETE SET NULL,
    task_id      INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    file_id      INTEGER REFERENCES files(id),
    remote_name  TEXT NOT NULL,
    remote_path  TEXT NOT NULL,
    status       TEXT NOT NULL,               -- pending|uploading|success|failed
    bytes_total  INTEGER,
    bytes_done   INTEGER,
    speed_bps    REAL,
    error        TEXT,
    attempts     INTEGER NOT NULL DEFAULT 0,
    rclone_exit  INTEGER,                     -- rclone 退出碼
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);

-- ══════════ 密碼庫（受保護；明文永不落庫）══════════
CREATE TABLE IF NOT EXISTS passwords (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    label         TEXT    NOT NULL,           -- 備註標籤（如「某頻道通用密碼」）
    ciphertext    BLOB    NOT NULL,           -- AES-256-GCM 密文（master key 派生）
    last_used_at  INTEGER,
    success_count INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);

-- ══════════ Web 管理員會話（HttpOnly Cookie 憑證；token 只存 SHA-256 雜湊）══════════
CREATE TABLE IF NOT EXISTS sessions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash   TEXT    NOT NULL UNIQUE,    -- 會話 token 的 SHA-256 hex；明文只存在 Cookie
    csrf_token   TEXT    NOT NULL,           -- 與會話綁定的 CSRF token（伺服器端同步器 token）
    created_ip   TEXT,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER,                    -- 活躍時間（滑動過期依據）
    expires_at   INTEGER NOT NULL,           -- 絕對過期
    revoked_at   INTEGER                     -- 登出/管理員撤銷時間；非 NULL 即拒絕
);
CREATE INDEX IF NOT EXISTS idx_sessions_expiry  ON sessions (expires_at);
CREATE INDEX IF NOT EXISTS idx_sessions_revoked ON sessions (revoked_at) WHERE revoked_at IS NULL;

-- ══════════ 登入失敗限流（SQLite 持久化，重啟後依然生效）══════════
CREATE TABLE IF NOT EXISTS auth_attempts (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    ip           TEXT    NOT NULL,
    username     TEXT    NOT NULL,
    ok           INTEGER NOT NULL,            -- 1 成功 0 失敗
    attempted_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attempts_ip_time ON auth_attempts (ip, attempted_at);

-- ══════════ 事件流（SSE 與日誌頁共用）══════════
CREATE TABLE IF NOT EXISTS events (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    ts      INTEGER NOT NULL,
    level   TEXT    NOT NULL,                 -- info|warn|error
    task_id INTEGER,
    type    TEXT    NOT NULL,                 -- task_status|progress|error|scan|login|...
    payload TEXT    NOT NULL DEFAULT '{}'     -- JSON
);
CREATE INDEX IF NOT EXISTS idx_events_task ON events (task_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_events_ts   ON events (ts DESC);

-- ══════════ 運行時設置（熱更新）══════════
CREATE TABLE IF NOT EXISTS settings (
    key        TEXT PRIMARY KEY,              -- 如 limits.download_workers、upload.config_mode
    value      TEXT NOT NULL,                 -- JSON 值
    updated_at INTEGER NOT NULL
);
