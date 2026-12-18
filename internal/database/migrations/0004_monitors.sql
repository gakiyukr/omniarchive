-- 頻道監聽任務設定與游標進度
CREATE TABLE IF NOT EXISTS channel_monitors (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    peer_type        TEXT NOT NULL,
    peer_id          INTEGER NOT NULL,
    title            TEXT NOT NULL DEFAULT '',
    username         TEXT NOT NULL DEFAULT '',
    enabled          INTEGER NOT NULL DEFAULT 1,
    interval_seconds INTEGER NOT NULL DEFAULT 300,
    last_message_id  INTEGER NOT NULL DEFAULT 0,
    dest_name        TEXT NOT NULL DEFAULT '',
    target_remote    TEXT NOT NULL DEFAULT '',
    auto_upload      INTEGER NOT NULL DEFAULT 1,
    keep_local       INTEGER NOT NULL DEFAULT 1,
    extract          INTEGER NOT NULL DEFAULT 0,
    password_mode    TEXT NOT NULL DEFAULT 'none',
    password_ids     TEXT NOT NULL DEFAULT '[]',
    media_kinds      TEXT NOT NULL DEFAULT '[]',
    last_checked_at  INTEGER NOT NULL DEFAULT 0,
    last_task_id     INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL,
    UNIQUE(peer_type, peer_id)
);

CREATE INDEX IF NOT EXISTS idx_channel_monitors_enabled
    ON channel_monitors(enabled, last_checked_at);
