-- 房间置顶列表快照（ADR-0013）：pins 是联邦消息 ID 的 JSON 数组，pins_seq 是已生效快照的序号。
-- 迁移只追加不修改（ADR-0005）。

ALTER TABLE rooms ADD COLUMN pins TEXT NOT NULL DEFAULT '[]';
ALTER TABLE rooms ADD COLUMN pins_seq INTEGER NOT NULL DEFAULT 0;
