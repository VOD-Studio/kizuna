-- 机器人权限（ADR-0019）：站长的授权、机器人的申请，以及凭授权执行过的操作。room_id 为空表示本站持有的全部房间。
-- 迁移只追加不修改（ADR-0005）。

CREATE TABLE bot_grants (
	bot           TEXT NOT NULL,
	room_id       TEXT NOT NULL DEFAULT '',
	display_name  TEXT NOT NULL DEFAULT '',
	functions     TEXT NOT NULL DEFAULT '[]',
	all_functions INTEGER NOT NULL DEFAULT 0,
	decided_by    TEXT NOT NULL DEFAULT '',
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (bot, room_id)
) STRICT;

CREATE TABLE bot_grant_tickets (
	bot           TEXT NOT NULL,
	room_id       TEXT NOT NULL DEFAULT '',
	display_name  TEXT NOT NULL DEFAULT '',
	functions     TEXT NOT NULL DEFAULT '[]',
	all_functions INTEGER NOT NULL DEFAULT 0,
	reason        TEXT NOT NULL DEFAULT '',
	code          TEXT NOT NULL,
	status        TEXT NOT NULL,
	created_at    INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (bot, room_id)
) STRICT;
CREATE INDEX bot_grant_tickets_pending ON bot_grant_tickets (room_id) WHERE status = 'pending';

CREATE TABLE bot_grant_uses (
	event_id   TEXT PRIMARY KEY,
	bot        TEXT NOT NULL,
	room_id    TEXT NOT NULL,
	function   TEXT NOT NULL,
	asked_by   TEXT NOT NULL,
	message_id TEXT NOT NULL,
	summary    TEXT NOT NULL DEFAULT '',
	at         INTEGER NOT NULL
) STRICT;
CREATE INDEX bot_grant_uses_bot ON bot_grant_uses (bot, at);
CREATE INDEX bot_grant_uses_message ON bot_grant_uses (message_id);
