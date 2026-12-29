-- 缓存远端用户在来源站点上的展示身份标签（JSON 数组，空串表示无标签）。
ALTER TABLE user_map ADD COLUMN badges_json TEXT NOT NULL DEFAULT '';
