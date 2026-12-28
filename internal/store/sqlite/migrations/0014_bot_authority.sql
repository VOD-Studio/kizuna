-- 旧授权不附带委托。旧版未了结的执行没有可核验的授权代次，不能沿用新权限。
ALTER TABLE bot_grants ADD COLUMN delegated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bot_grants ADD COLUMN grant_id TEXT NOT NULL DEFAULT '';
UPDATE bot_grants SET grant_id = hex(randomblob(16));

ALTER TABLE bot_calls ADD COLUMN grant_id TEXT NOT NULL DEFAULT '';
ALTER TABLE bot_calls ADD COLUMN authority TEXT NOT NULL DEFAULT '';
ALTER TABLE bot_calls ADD COLUMN confirmation_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX bot_calls_confirmation ON bot_calls (confirmation_id) WHERE confirmation_id <> '';
