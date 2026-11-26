-- 0004_auto_disable_and_cache: per-channel auto-disable policy and cache
-- token accounting.
--
-- Auto-disable counts consecutive condition-matching failures (latency over
-- threshold, listed status codes, or upstream error keywords); recovery is
-- manual. The streak counter lives in the relay process, not the database.
--
-- Cache tokens are parsed per protocol: OpenAI prompt_tokens_details.cached_tokens
-- and Gemini cachedContentTokenCount map to cache reads; Anthropic
-- cache_creation_input_tokens maps to cache writes. Implicit-cache protocols
-- report zero writes.

ALTER TABLE channels
  ADD COLUMN auto_disable_enabled BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN auto_disable_threshold INT NOT NULL DEFAULT 5,
  ADD COLUMN auto_disable_latency_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
  ADD COLUMN auto_disable_status_codes INT[] NOT NULL DEFAULT '{}',
  ADD COLUMN auto_disable_keywords TEXT[] NOT NULL DEFAULT '{}',
  ADD COLUMN proxy_url_enc BYTEA,
  ADD CONSTRAINT channels_auto_disable_threshold_check CHECK (auto_disable_threshold >= 1),
  ADD CONSTRAINT channels_auto_disable_latency_check CHECK (auto_disable_latency_seconds >= 0);

ALTER TABLE usage_logs
  ADD COLUMN cache_read_tokens INT NOT NULL DEFAULT 0,
  ADD COLUMN cache_write_tokens INT NOT NULL DEFAULT 0;

ALTER TABLE usage_hourly
  ADD COLUMN cache_read_tokens BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN cache_write_tokens BIGINT NOT NULL DEFAULT 0;
