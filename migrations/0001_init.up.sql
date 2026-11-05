-- 0001_init: base schema for Weirgate.
--
-- Conventions:
--   * all timestamps are TIMESTAMPTZ
--   * soft deletion uses status SMALLINT (1 = active, 2 = disabled)
--   * usage_logs is range-partitioned by created_at, so its primary key
--     must include the partition key

CREATE TABLE IF NOT EXISTS schema_migrations (
  version    TEXT PRIMARY KEY,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- users
-- ---------------------------------------------------------------------------
CREATE TABLE users (
  id            BIGSERIAL PRIMARY KEY,
  oidc_issuer   TEXT NOT NULL,
  oidc_subject  TEXT NOT NULL,
  email         TEXT,
  name          TEXT NOT NULL,
  role          SMALLINT NOT NULL DEFAULT 0,
  status        SMALLINT NOT NULL DEFAULT 1,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_login_at TIMESTAMPTZ,

  CONSTRAINT users_oidc_identity_unique UNIQUE (oidc_issuer, oidc_subject),
  CONSTRAINT users_role_check CHECK (role IN (0, 1)),
  CONSTRAINT users_status_check CHECK (status IN (1, 2))
);

CREATE UNIQUE INDEX idx_users_email_unique
  ON users (lower(email)) WHERE email IS NOT NULL;

-- ---------------------------------------------------------------------------
-- tokens
-- ---------------------------------------------------------------------------
CREATE TABLE tokens (
  id         BIGSERIAL PRIMARY KEY,
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key_hash   TEXT NOT NULL,
  name       TEXT,
  status     SMALLINT NOT NULL DEFAULT 1,
  expires_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT tokens_key_hash_unique UNIQUE (key_hash),
  CONSTRAINT tokens_status_check CHECK (status IN (1, 2))
);

CREATE INDEX idx_tokens_lookup ON tokens (key_hash) WHERE status = 1;
CREATE INDEX idx_tokens_user ON tokens (user_id) WHERE status = 1;

-- ---------------------------------------------------------------------------
-- channels (shared pool)
-- ---------------------------------------------------------------------------
CREATE TABLE channels (
  id            BIGSERIAL PRIMARY KEY,
  owner_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  name          TEXT NOT NULL,
  type          TEXT NOT NULL,
  base_url      TEXT NOT NULL,
  api_key_enc   BYTEA NOT NULL,
  models        TEXT[] NOT NULL DEFAULT '{}',
  model_mapping JSONB NOT NULL DEFAULT '{}',
  priority      BIGINT NOT NULL DEFAULT 0,
  weight        INT NOT NULL DEFAULT 0,
  status        SMALLINT NOT NULL DEFAULT 1,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channels_name_unique UNIQUE (name),
  CONSTRAINT channels_type_check CHECK (type IN ('openai', 'claude', 'gemini')),
  CONSTRAINT channels_status_check CHECK (status IN (1, 2)),
  CONSTRAINT channels_weight_check CHECK (weight >= 0 AND weight <= 1000),
  CONSTRAINT channels_models_not_empty CHECK (array_length(models, 1) > 0),
  CONSTRAINT channels_mapping_object CHECK (jsonb_typeof(model_mapping) = 'object')
);

CREATE INDEX idx_channels_owner_status ON channels (owner_id, status);
CREATE INDEX idx_channels_models_gin ON channels USING GIN (models);

-- ---------------------------------------------------------------------------
-- abilities (model -> channel routing matrix)
-- ---------------------------------------------------------------------------
CREATE TABLE abilities (
  model      TEXT NOT NULL,
  channel_id BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  enabled    BOOLEAN NOT NULL DEFAULT true,
  priority   BIGINT NOT NULL DEFAULT 0,
  weight     INT NOT NULL DEFAULT 0,

  PRIMARY KEY (model, channel_id)
);

CREATE INDEX idx_abilities_dispatch
  ON abilities (model, priority DESC, weight DESC)
  WHERE enabled = true;

-- ---------------------------------------------------------------------------
-- channel_rules
-- ---------------------------------------------------------------------------
CREATE TABLE channel_rules (
  id         BIGSERIAL PRIMARY KEY,
  channel_id BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  rule_type  TEXT NOT NULL,
  config     JSONB NOT NULL,
  enabled    BOOLEAN NOT NULL DEFAULT true,
  created_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channel_rules_type_check CHECK (rule_type IN (
    'time_window', 'usage_percent', 'concurrency',
    'context_limit', 'cooldown', 'reject'
  )),
  CONSTRAINT channel_rules_config_object CHECK (jsonb_typeof(config) = 'object')
);

CREATE INDEX idx_channel_rules_channel
  ON channel_rules (channel_id) WHERE enabled = true;

-- ---------------------------------------------------------------------------
-- usage_logs (partitioned by month on created_at)
-- ---------------------------------------------------------------------------
CREATE TABLE usage_logs (
  id                BIGSERIAL,
  request_id        TEXT NOT NULL,
  user_id           BIGINT NOT NULL,
  token_id          BIGINT,
  channel_id        BIGINT,
  entry_protocol    TEXT NOT NULL,
  kind              TEXT NOT NULL,
  model             TEXT NOT NULL,
  upstream_model    TEXT,
  is_stream         BOOLEAN NOT NULL DEFAULT false,
  prompt_tokens     INT NOT NULL DEFAULT 0,
  completion_tokens INT NOT NULL DEFAULT 0,
  status_code       INT NOT NULL,
  error_code        TEXT,
  end_reason        TEXT,
  latency_ms        INT,
  first_token_ms    INT,
  retry_count       INT NOT NULL DEFAULT 0,
  upstream_error    TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),

  PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);

CREATE INDEX idx_usage_logs_created ON usage_logs (created_at DESC);
CREATE INDEX idx_usage_logs_model_created ON usage_logs (model, created_at DESC);
CREATE INDEX idx_usage_logs_user_created ON usage_logs (user_id, created_at DESC);
CREATE INDEX idx_usage_logs_channel_created ON usage_logs (channel_id, created_at DESC);
CREATE INDEX idx_usage_logs_request ON usage_logs (request_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- usage_hourly (pre-aggregation)
-- ---------------------------------------------------------------------------
CREATE TABLE usage_hourly (
  bucket            TIMESTAMPTZ NOT NULL,
  model             TEXT NOT NULL,
  channel_id        BIGINT NOT NULL,
  entry_protocol    TEXT NOT NULL,
  kind              TEXT NOT NULL,
  requests          BIGINT NOT NULL DEFAULT 0,
  prompt_tokens     BIGINT NOT NULL DEFAULT 0,
  completion_tokens BIGINT NOT NULL DEFAULT 0,
  errors            BIGINT NOT NULL DEFAULT 0,
  latency_sum_ms    BIGINT NOT NULL DEFAULT 0,
  latency_count     BIGINT NOT NULL DEFAULT 0,

  PRIMARY KEY (bucket, model, channel_id, entry_protocol, kind)
);

CREATE INDEX idx_usage_hourly_bucket ON usage_hourly (bucket DESC);

-- ---------------------------------------------------------------------------
-- notify_settings
-- ---------------------------------------------------------------------------
CREATE TABLE notify_settings (
  id         BIGSERIAL PRIMARY KEY,
  scene      TEXT NOT NULL,
  channel    TEXT NOT NULL,
  enabled    BOOLEAN NOT NULL DEFAULT true,
  config     JSONB NOT NULL DEFAULT '{}',
  updated_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT notify_settings_unique UNIQUE (scene, channel),
  CONSTRAINT notify_settings_scene_check CHECK (scene IN (
    'usage_hourly', 'usage_daily', 'error_rate', 'channel_circuit', 'rule_trigger'
  )),
  CONSTRAINT notify_settings_channel_check CHECK (
    channel IN ('telegram', 'feishu', 'wecom', 'slack')
  )
);

-- ---------------------------------------------------------------------------
-- settings (runtime-tunable configuration)
-- ---------------------------------------------------------------------------
CREATE TABLE settings (
  key        TEXT PRIMARY KEY,
  value      JSONB NOT NULL,
  updated_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- audit_logs
-- ---------------------------------------------------------------------------
CREATE TABLE audit_logs (
  id            BIGSERIAL PRIMARY KEY,
  actor_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
  action        TEXT NOT NULL,
  object_type   TEXT NOT NULL,
  object_id     TEXT NOT NULL,
  before        JSONB,
  after         JSONB,
  ip            INET,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_audit_logs_created ON audit_logs (created_at DESC);
CREATE INDEX idx_audit_logs_object ON audit_logs (object_type, object_id, created_at DESC);
CREATE INDEX idx_audit_logs_actor ON audit_logs (actor_user_id, created_at DESC);
