ALTER TABLE usage_hourly
  DROP COLUMN cache_read_tokens,
  DROP COLUMN cache_write_tokens;

ALTER TABLE usage_logs
  DROP COLUMN cache_read_tokens,
  DROP COLUMN cache_write_tokens;

ALTER TABLE channels
  DROP CONSTRAINT channels_auto_disable_threshold_check,
  DROP CONSTRAINT channels_auto_disable_latency_check,
  DROP COLUMN auto_disable_enabled,
  DROP COLUMN auto_disable_threshold,
  DROP COLUMN auto_disable_latency_seconds,
  DROP COLUMN auto_disable_status_codes,
  DROP COLUMN auto_disable_keywords,
  DROP COLUMN proxy_url_enc;
