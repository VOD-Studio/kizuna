-- 机器人权限改为按功能与版本保存，并用卡片答复（ADR-0019）。0012 的三张表从未随版本发布，直接取代。
-- room_id 为空表示本站持有的全部房间；expires_at 为 0 表示没有期限。

DROP TABLE bot_grants;
DROP TABLE bot_grant_tickets;
DROP TABLE bot_grant_uses;

CREATE TABLE bot_grants (
	bot          TEXT NOT NULL,
	room_id      TEXT NOT NULL DEFAULT '',
	function     TEXT NOT NULL,
	revision     TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	decided_by   TEXT NOT NULL DEFAULT '',
	card_id      TEXT NOT NULL DEFAULT '',
	expires_at   INTEGER NOT NULL DEFAULT 0,
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (bot, room_id, function)
) STRICT;

CREATE TABLE bot_grant_tickets (
	bot          TEXT NOT NULL,
	room_id      TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	functions    TEXT NOT NULL DEFAULT '[]',
	reason       TEXT NOT NULL DEFAULT '',
	requested_by TEXT NOT NULL DEFAULT '',
	card_id      TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL,
	PRIMARY KEY (bot, room_id)
) STRICT;
CREATE INDEX bot_grant_tickets_card ON bot_grant_tickets (card_id) WHERE card_id <> '';

CREATE TABLE bot_calls (
	call_id    TEXT PRIMARY KEY,
	bot        TEXT NOT NULL,
	room_id    TEXT NOT NULL,
	function   TEXT NOT NULL,
	arguments  TEXT NOT NULL,
	message_id TEXT NOT NULL,
	asked_by   TEXT NOT NULL,
	card_id    TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL,
	summary    TEXT NOT NULL DEFAULT '',
	note       TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
) STRICT;
CREATE INDEX bot_calls_bot ON bot_calls (bot, updated_at);
CREATE INDEX bot_calls_message ON bot_calls (message_id);
CREATE INDEX bot_calls_card ON bot_calls (card_id) WHERE card_id <> '';

CREATE TABLE cards (
	card_id       TEXT PRIMARY KEY,
	room_id       TEXT NOT NULL,
	bot           TEXT NOT NULL,
	content       TEXT NOT NULL,
	status        TEXT NOT NULL,
	action        TEXT NOT NULL DEFAULT '',
	answered_by   TEXT NOT NULL DEFAULT '',
	answer_values TEXT NOT NULL DEFAULT '{}',
	expires_at    INTEGER NOT NULL,
	next_at       INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX cards_open ON cards (status, room_id) WHERE status IN ('pending', 'answering');
