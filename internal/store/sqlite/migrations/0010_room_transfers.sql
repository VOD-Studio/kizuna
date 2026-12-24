-- 归属移交（ADR-0016）：direction 为 out（本站移出）或 in（本站接任）。
-- state：out 方为 preparing、committed、failed；in 方为 importing、ready、failed。
-- committed 的 out 记录长期保留：旧持有方凭它回答 ROOM_MOVED 并继续投递移交前的事件。
-- 迁移只追加不修改（ADR-0005）。

CREATE TABLE room_transfers (
	room_id         TEXT NOT NULL,
	direction       TEXT NOT NULL CHECK (direction IN ('in', 'out')),
	peer            TEXT NOT NULL,
	target          TEXT NOT NULL,
	actor           TEXT NOT NULL DEFAULT '',
	servers         TEXT NOT NULL DEFAULT '[]',
	state           TEXT NOT NULL,
	import_cursor   INTEGER NOT NULL DEFAULT 0,
	code            TEXT NOT NULL DEFAULT '',
	detail          TEXT NOT NULL DEFAULT '',
	attempts        INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL,
	PRIMARY KEY (room_id, direction)
) STRICT;
CREATE INDEX room_transfers_due ON room_transfers (state, next_attempt_at);
