ALTER TABLE tokens DROP CONSTRAINT IF EXISTS tokens_daily_token_limit_check;
ALTER TABLE tokens DROP COLUMN IF EXISTS daily_token_limit;
