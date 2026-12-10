-- 边车初始结构。迁移只追加不修改（ADR-0005）。
-- 映射表（room_map、user_map、message_map）可从站点重建；其余表不可重建，持有方依靠快照保护。

CREATE TABLE kv (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

-- 发件箱事件去重：拉取与推送两路按 event_id 只处理一次。
CREATE TABLE outbox_seen (
    event_id TEXT PRIMARY KEY,
    seen_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE rooms (
    room_id           TEXT PRIMARY KEY,
    role              TEXT NOT NULL CHECK (role IN ('owner', 'mirror')),
    owner_domain      TEXT NOT NULL,
    kind              TEXT NOT NULL,
    name              TEXT NOT NULL,
    state             TEXT NOT NULL CHECK (state IN ('active', 'left', 'archived')),
    last_seq          INTEGER NOT NULL DEFAULT 0,
    base_seq          INTEGER NOT NULL DEFAULT 0,
    applied_seq       INTEGER NOT NULL DEFAULT 0,
    apply_attempts    INTEGER NOT NULL DEFAULT 0,
    apply_next_at     INTEGER NOT NULL DEFAULT 0,
    apply_error       TEXT NOT NULL DEFAULT '',
    backfill_needed   INTEGER NOT NULL DEFAULT 0,
    backfill_attempts INTEGER NOT NULL DEFAULT 0,
    backfill_next_at  INTEGER NOT NULL DEFAULT 0,
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    CHECK (applied_seq <= last_seq)
) STRICT;

CREATE TABLE room_events (
    room_id   TEXT NOT NULL,
    seq       INTEGER NOT NULL CHECK (seq >= 1),
    event_id  TEXT NOT NULL,
    sender    TEXT NOT NULL,
    txn_id    TEXT NOT NULL DEFAULT '',
    type      TEXT NOT NULL,
    body      BLOB NOT NULL,
    invalid   INTEGER NOT NULL DEFAULT 0,
    stored_at INTEGER NOT NULL,
    PRIMARY KEY (room_id, seq)
) STRICT;
CREATE UNIQUE INDEX room_events_event_id ON room_events (event_id);
CREATE UNIQUE INDEX room_events_txn ON room_events (room_id, sender, txn_id) WHERE txn_id <> '';

CREATE TABLE members (
    room_id     TEXT NOT NULL,
    user_id     TEXT NOT NULL,
    user_domain TEXT NOT NULL,
    role        TEXT NOT NULL,
    active      INTEGER NOT NULL,
    muted       INTEGER NOT NULL DEFAULT 0,
    muted_until INTEGER,
    since_seq   INTEGER NOT NULL,
    updated_seq INTEGER NOT NULL,
    PRIMARY KEY (room_id, user_id)
) STRICT;
CREATE INDEX members_user ON members (user_id, active);
CREATE INDEX members_domain ON members (room_id, user_domain, active);

-- 持有方：每个参与服务器的可见窗口与投递游标。
CREATE TABLE room_servers (
    room_id         TEXT NOT NULL,
    server          TEXT NOT NULL,
    since_seq       INTEGER NOT NULL,
    until_seq       INTEGER NOT NULL DEFAULT 0,
    delivered_seq   INTEGER NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (room_id, server)
) STRICT;
CREATE INDEX room_servers_server ON room_servers (server, next_attempt_at);

-- 镜像方：等待提交给持有方的本地事件，同一持有方按 id 顺序提交。
CREATE TABLE submit_queue (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    room_id         TEXT NOT NULL,
    owner           TEXT NOT NULL,
    event_id        TEXT NOT NULL UNIQUE,
    body            BLOB NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
) STRICT;
CREATE INDEX submit_queue_owner ON submit_queue (owner, id);

CREATE TABLE dead_letters (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    kind       TEXT NOT NULL,
    room_id    TEXT NOT NULL DEFAULT '',
    event_id   TEXT NOT NULL DEFAULT '',
    peer       TEXT NOT NULL DEFAULT '',
    code       TEXT NOT NULL,
    message    TEXT NOT NULL,
    body       BLOB,
    created_at INTEGER NOT NULL
) STRICT;

-- 映射表：可从站点适配接口重建。
CREATE TABLE room_map (
    room_id       TEXT PRIMARY KEY,
    local_room_id TEXT NOT NULL UNIQUE
) STRICT;

CREATE TABLE user_map (
    federation_id    TEXT PRIMARY KEY,
    local_user_id    TEXT NOT NULL,
    display_name     TEXT NOT NULL DEFAULT '',
    profile_stale    INTEGER NOT NULL DEFAULT 0,
    refresh_attempts INTEGER NOT NULL DEFAULT 0,
    next_refresh_at  INTEGER NOT NULL DEFAULT 0,
    updated_at       INTEGER NOT NULL
) STRICT;
CREATE INDEX user_map_refresh ON user_map (profile_stale, next_refresh_at);

CREATE TABLE message_map (
    federation_id    TEXT PRIMARY KEY,
    room_id          TEXT NOT NULL,
    local_message_id TEXT NOT NULL,
    seq              INTEGER NOT NULL
) STRICT;

CREATE TABLE nonces (
    domain     TEXT NOT NULL,
    nonce      TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (domain, nonce)
) STRICT;
CREATE INDEX nonces_expiry ON nonces (expires_at);

CREATE TABLE peer_keys (
    domain     TEXT NOT NULL,
    kid        TEXT NOT NULL,
    public_key BLOB NOT NULL,
    status     TEXT NOT NULL,
    not_before INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    fetched_at INTEGER NOT NULL,
    PRIMARY KEY (domain, kid)
) STRICT;
