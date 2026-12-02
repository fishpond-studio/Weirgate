ALTER TABLE channels
  DROP CONSTRAINT channels_disabled_reason_check,
  DROP COLUMN disabled_reason;

CREATE INDEX IF NOT EXISTS idx_channel_keys_channel ON channel_keys (channel_id, position);
