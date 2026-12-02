-- 0006_channel_keys: a channel holds a pool of upstream API keys instead of
-- exactly one.
--
-- Keys are selected per attempt by channels.key_policy. A key that keeps
-- failing is disabled on its own (key_auto_disable_*) and, when
-- key_cooldown_minutes is non-zero, returns to the pool once the cooldown
-- expires; disabling the last usable key disables the whole channel.
--
-- Failure conditions are key-specific on purpose: the channel-level
-- auto_disable_* defaults match nothing, which would silently make key-level
-- auto-disable a no-op, and a slow key is not a dead key so there is no
-- latency condition here.

CREATE TABLE channel_keys (
  id             BIGSERIAL PRIMARY KEY,
  channel_id     BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  position       INT NOT NULL,
  label          TEXT NOT NULL DEFAULT '',
  key_enc        BYTEA NOT NULL,
  weight         INT NOT NULL DEFAULT 0,
  status         SMALLINT NOT NULL DEFAULT 1,
  disabled_at    TIMESTAMPTZ,
  disabled_until TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channel_keys_channel_position_unique UNIQUE (channel_id, position) DEFERRABLE INITIALLY DEFERRED,
  CONSTRAINT channel_keys_status_check CHECK (status IN (1, 2)),
  CONSTRAINT channel_keys_weight_check CHECK (weight >= 0 AND weight <= 1000),
  CONSTRAINT channel_keys_position_check CHECK (position >= 0),
  CONSTRAINT channel_keys_label_check CHECK (char_length(label) <= 128)
);

CREATE INDEX idx_channel_keys_channel ON channel_keys (channel_id, position);

-- A disabled key does not become usable just because its channel was
-- re-enabled, so the backfill always starts keys as enabled and lets the
-- channel status govern routability.
INSERT INTO channel_keys (channel_id, position, label, key_enc, weight, status)
SELECT id, 0, '', api_key_enc, 0, 1 FROM channels;

ALTER TABLE channels
  ADD COLUMN key_policy TEXT NOT NULL DEFAULT 'round_robin',
  ADD COLUMN key_auto_disable_enabled BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN key_auto_disable_threshold INT NOT NULL DEFAULT 3,
  ADD COLUMN key_auto_disable_status_codes INT[] NOT NULL DEFAULT '{401,403}',
  ADD COLUMN key_auto_disable_keywords TEXT[] NOT NULL DEFAULT '{}',
  ADD COLUMN key_cooldown_minutes INT NOT NULL DEFAULT 0,
  ADD CONSTRAINT channels_key_policy_check CHECK (
    key_policy IN ('round_robin', 'weighted_round_robin', 'random', 'weighted_random', 'least_used')
  ),
  ADD CONSTRAINT channels_key_auto_disable_threshold_check CHECK (
    key_auto_disable_threshold >= 1 AND key_auto_disable_threshold <= 1000
  ),
  ADD CONSTRAINT channels_key_cooldown_check CHECK (
    key_cooldown_minutes >= 0 AND key_cooldown_minutes <= 10080
  );

ALTER TABLE channels DROP COLUMN api_key_enc;
