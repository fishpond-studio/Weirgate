ALTER TABLE channels
  DROP CONSTRAINT channels_quota_config_object,
  DROP COLUMN quota_config,
  DROP COLUMN quota_key_enc;
