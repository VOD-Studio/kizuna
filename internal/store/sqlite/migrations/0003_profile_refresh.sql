-- 为影子用户映射补充头像媒体 ID 与匿名化标记，并把历史库中未设刷新周期的活跃影子用户纳入刷新队列。
-- 迁移只追加不修改（ADR-0005）。

ALTER TABLE user_map ADD COLUMN avatar_media_id TEXT NOT NULL DEFAULT '';
ALTER TABLE user_map ADD COLUMN anonymized INTEGER NOT NULL DEFAULT 0;

UPDATE user_map
   SET profile_stale = 1, next_refresh_at = 0
 WHERE anonymized = 0 AND next_refresh_at = 0 AND local_user_id <> '';
