-- 续建房间与墓碑（ADR-0016）：predecessor 是本房间所续建的原房间；successor 是取代本房间的续建房间。
-- 原房间仍为 active 时，successor 是已分配但尚未完成的续建，或参与服务器向持有方报告的续建。
-- 迁移只追加不修改（ADR-0005）。

ALTER TABLE rooms ADD COLUMN predecessor TEXT NOT NULL DEFAULT '';
ALTER TABLE rooms ADD COLUMN successor TEXT NOT NULL DEFAULT '';
