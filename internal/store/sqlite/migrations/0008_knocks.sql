-- 入群申请（ADR-0015）：direction 为 in 时本站是持有方，为 out 时本站是申请方。
-- notify = 1 表示仍有一次通知待发送（推送给本地站点或申请方服务器），按 next_attempt_at 退避。
-- 迁移只追加不修改（ADR-0005）。

CREATE TABLE knocks (
	direction       TEXT NOT NULL,
	knock_id        TEXT NOT NULL,
	room_id         TEXT NOT NULL,
	peer            TEXT NOT NULL,
	user_id         TEXT NOT NULL,
	display_name    TEXT NOT NULL DEFAULT '',
	is_bot          INTEGER NOT NULL DEFAULT 0,
	reason          TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL,
	result_reason   TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	expires_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL,
	notify          INTEGER NOT NULL DEFAULT 0,
	attempts        INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (direction, knock_id)
);

-- 同一用户对同一房间只保留一份待审申请。
CREATE UNIQUE INDEX knocks_pending ON knocks (direction, room_id, user_id) WHERE status = 'pending';
CREATE INDEX knocks_expiry ON knocks (expires_at) WHERE status = 'pending';
CREATE INDEX knocks_notify ON knocks (next_attempt_at) WHERE notify = 1;
