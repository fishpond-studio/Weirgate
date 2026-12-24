-- 0008_token_daily_quota: per-token daily token budgets.
--
-- A gateway shared by several users can be drained by one token: the existing
-- rate limit is per minute and does not bound a day's spend. daily_token_limit
-- caps the prompt+completion tokens a single token may consume per UTC day.
--
-- 0 means unlimited and is the default, so existing tokens are unaffected. The
-- running counter lives in Redis (keyed by token id and UTC date); this column
-- is only the configured ceiling. usage_logs remains the accounting source of
-- truth — the Redis counter drives admission, not billing.

ALTER TABLE tokens
  ADD COLUMN daily_token_limit BIGINT NOT NULL DEFAULT 0,
  ADD CONSTRAINT tokens_daily_token_limit_check CHECK (daily_token_limit >= 0);
