-- 提交队列按房间保持顺序并独立退避（ADR-0017），补充按房间查找队首的索引。
-- 迁移只追加不修改（ADR-0005）。

CREATE INDEX submit_queue_room ON submit_queue (owner, room_id, id);
