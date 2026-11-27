ALTER TABLE channels
  ADD COLUMN quota_config JSONB NOT NULL DEFAULT '{}',
  ADD COLUMN quota_key_enc BYTEA,
  ADD CONSTRAINT channels_quota_config_object CHECK (jsonb_typeof(quota_config) = 'object');
