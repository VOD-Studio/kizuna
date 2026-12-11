-- 富消息投票、屏蔽列表、用户级投递队列、动态对端与影子用户头像缓存。
-- 迁移只追加不修改（ADR-0005）。

ALTER TABLE user_map ADD COLUMN avatar_url TEXT NOT NULL DEFAULT '';

-- 持有方与镜像方维护的联邦投票状态，计票以持有方为准。
CREATE TABLE polls (
    poll_id      TEXT PRIMARY KEY,
    room_id      TEXT NOT NULL,
    creator      TEXT NOT NULL,
    question     TEXT NOT NULL,
    options_json TEXT NOT NULL,
    multi_select INTEGER NOT NULL DEFAULT 0,
    closes_at    INTEGER NOT NULL DEFAULT 0,
    closed       INTEGER NOT NULL DEFAULT 0,
    closed_at    INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL
) STRICT;
CREATE INDEX polls_room ON polls (room_id);

-- 投票选票记录，每人每投票覆盖更新。
CREATE TABLE poll_votes (
    poll_id      TEXT NOT NULL,
    voter        TEXT NOT NULL,
    options_json TEXT NOT NULL,
    updated_at   INTEGER NOT NULL,
    PRIMARY KEY (poll_id, voter)
) STRICT;

-- 站点自卫屏蔽表：屏蔽远端用户或整台服务器。
CREATE TABLE blocks (
    kind       TEXT NOT NULL CHECK (kind IN ('user', 'server')),
    target     TEXT NOT NULL,
    reason     TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    PRIMARY KEY (kind, target)
) STRICT;

-- 用户级事件（user.profile / user.deleted）的可靠异步投递队列。
CREATE TABLE user_deliveries (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    peer            TEXT NOT NULL,
    event_id        TEXT NOT NULL,
    body            BLOB NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    UNIQUE (peer, event_id)
) STRICT;
CREATE INDEX user_deliveries_peer ON user_deliveries (peer, next_attempt_at);

-- 通过内网管理接口动态维护的白名单对端。
CREATE TABLE dynamic_peers (
    domain              TEXT PRIMARY KEY,
    endpoint            TEXT NOT NULL,
    allow_insecure_http INTEGER NOT NULL DEFAULT 0,
    created_at          INTEGER NOT NULL
) STRICT;
