-- 0005：多賬號獨立 access_hash 儲存（MTProto access_hash 綁定個別授權賬號）。
-- 保留 chats.access_hash 作為單賬號／向後相容回退，多賬號同步與解析優先讀寫本表。
CREATE TABLE IF NOT EXISTS account_chats (
    account_id  INTEGER NOT NULL,
    peer_type   TEXT    NOT NULL,
    peer_id     INTEGER NOT NULL,
    access_hash INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (account_id, peer_type, peer_id)
);

CREATE INDEX IF NOT EXISTS idx_account_chats_peer
    ON account_chats (peer_type, peer_id);
