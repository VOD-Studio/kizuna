-- 对接申请（ADR-0014）：status 为 pending 或 rejected；批准后写入 dynamic_peers 并删除申请。
-- 迁移只追加不修改（ADR-0005）。

CREATE TABLE peer_requests (
	domain     TEXT PRIMARY KEY,
	endpoint   TEXT NOT NULL,
	message    TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
