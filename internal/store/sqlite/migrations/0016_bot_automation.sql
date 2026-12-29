-- 旧授权不附带自动守护免确认执行权限。
ALTER TABLE bot_grants ADD COLUMN automated INTEGER NOT NULL DEFAULT 0;
