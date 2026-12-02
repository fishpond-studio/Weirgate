ALTER TABLE channels
  DROP CONSTRAINT channels_key_cooldown_check,
  DROP CONSTRAINT channels_key_auto_disable_threshold_check,
  DROP CONSTRAINT channels_key_policy_check,
  DROP COLUMN key_cooldown_minutes,
  DROP COLUMN key_auto_disable_keywords,
  DROP COLUMN key_auto_disable_status_codes,
  DROP COLUMN key_auto_disable_threshold,
  DROP COLUMN key_auto_disable_enabled,
  DROP COLUMN key_policy;

-- Restore the single-key column from each channel's first key. A channel
-- without keys cannot be represented in the old schema; the app requires at
-- least one key per channel, so this only bites on hand-edited data.
ALTER TABLE channels ADD COLUMN api_key_enc BYTEA;
UPDATE channels c SET api_key_enc = (
  SELECT k.key_enc FROM channel_keys k
  WHERE k.channel_id = c.id
  ORDER BY k.position, k.id
  LIMIT 1
);
ALTER TABLE channels ALTER COLUMN api_key_enc SET NOT NULL;

DROP TABLE channel_keys;
