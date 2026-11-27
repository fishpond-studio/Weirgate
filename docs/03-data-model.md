# 03 · 数据模型

数据库：**PostgreSQL 16+**。不使用 ORM 的自动迁移，用显式 SQL 迁移文件。

## 1. 迁移管理

```
migrations/
├── 0001_init.up.sql
├── 0001_init.down.sql
├── 0002_add_usage_hourly.up.sql
└── 0002_add_usage_hourly.down.sql
```

**约定**

- 文件名：`<4 位序号>_<描述>.up.sql` / `.down.sql`
- 序号单调递增，不复用
- 每个迁移必须提供 `down`（回滚）
- 迁移在启动时按序号顺序执行，记录在 `schema_migrations` 表
- **禁止修改已发布的迁移文件**——只能新增

```sql
CREATE TABLE IF NOT EXISTS schema_migrations (
  version     TEXT PRIMARY KEY,
  applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

**迁移执行器**（`internal/store/postgres/migrate.go`）：

```go
func Migrate(ctx context.Context, db *sql.DB, dir string) error {
    // 1. 确保 schema_migrations 表存在
    // 2. 读取 dir 下所有 *.up.sql，按文件名排序
    // 3. BEGIN
    //    a. SELECT pg_advisory_xact_lock(12345678)
    //    b. 对每个未应用的版本执行 SQL + INSERT INTO schema_migrations
    //    c. COMMIT（advisory lock 随事务自动释放）
    // 任一步失败则 ROLLBACK 并返回错误
}
```

**并发保护**：用事务级 advisory lock（`pg_advisory_xact_lock`），而不是会话级 `pg_advisory_lock`。会话级锁在连接池里可能忘记释放，事务级锁随 `COMMIT/ROLLBACK` 自动释放。

## 2. 表结构

第一版共 11 张表（含 `schema_migrations`）：

| 表 | 用途 |
|---|---|
| `users` | OIDC 身份与角色 |
| `tokens` | API 访问令牌（只存哈希） |
| `channels` | 共享渠道池 |
| `abilities` | 模型 → 渠道的调度能力矩阵 |
| `channel_rules` | 渠道规则引擎配置 |
| `usage_logs` | 用量明细（按时间分区） |
| `usage_hourly` | 每小时预聚合 |
| `notify_settings` | IM 通知配置 |
| `settings` | 运行期热更新配置 |
| `audit_logs` | 管理操作审计 |
| `schema_migrations` | 迁移记录 |

### 2.1 users —— 用户

```sql
CREATE TABLE users (
  id            BIGSERIAL PRIMARY KEY,
  oidc_issuer   TEXT NOT NULL,
  oidc_subject  TEXT NOT NULL,
  email         TEXT,
  name          TEXT NOT NULL,
  role          SMALLINT NOT NULL DEFAULT 0,   -- 0 user / 1 admin
  status        SMALLINT NOT NULL DEFAULT 1,   -- 1 启用 / 2 禁用
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_login_at TIMESTAMPTZ,

  CONSTRAINT users_oidc_identity_unique UNIQUE (oidc_issuer, oidc_subject),
  CONSTRAINT users_role_check CHECK (role IN (0, 1)),
  CONSTRAINT users_status_check CHECK (status IN (1, 2))
);

-- 同一邮箱只允许一个账号，便于 BOOTSTRAP_ADMIN_EMAIL 唯一匹配
CREATE UNIQUE INDEX idx_users_email_unique ON users (lower(email)) WHERE email IS NOT NULL;
```

| 字段 | 说明 |
|---|---|
| `oidc_issuer` + `oidc_subject` | OIDC 身份唯一键；同一 IdP 的稳定用户标识 |
| `email` | 来自 ID Token；可为空（取决于 IdP scope） |
| `name` | 展示名，默认取 `name` / `preferred_username` / email 前缀 |
| `role` | `0` user / `1` admin |
| `status` | 禁用后该用户所有 token 立即失效（鉴权时检查） |
| `last_login_at` | 登录时更新，非热路径 |

**主 admin 的产生**：环境变量 `WEIRGATE_BOOTSTRAP_ADMIN_EMAIL` 指定邮箱。首次 OIDC 登录时，若 `email_verified=true` 且邮箱匹配，则创建账号并置 `role=1`。之后由 admin 在面板中把其他用户提升为 admin。主 admin 不可在面板中删除或降级（至少保留一个 admin）。

**为什么不做本地注册/密码**：身份托管给 IdP，网关不存密码；用户表只保存 OIDC 身份映射。

### 2.2 tokens —— 访问令牌

```sql
CREATE TABLE tokens (
  id          BIGSERIAL PRIMARY KEY,
  user_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key_hash    TEXT NOT NULL,
  name        TEXT,
  status      SMALLINT NOT NULL DEFAULT 1,
  expires_at  TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT tokens_key_hash_unique UNIQUE (key_hash),
  CONSTRAINT tokens_status_check CHECK (status IN (1, 2))
);

CREATE INDEX idx_tokens_lookup ON tokens (key_hash) WHERE status = 1;
CREATE INDEX idx_tokens_user ON tokens (user_id) WHERE status = 1;
```

| 字段 | 说明 |
|---|---|
| `key_hash` | SHA-256(明文 key)，**只存哈希** |
| `expires_at` | NULL 表示永不过期 |
| `status` | `1` 启用 / `2` 禁用 |

**为什么 SHA-256 而不是 bcrypt**：API Key 是 32 字节高熵随机串，不存在字典攻击；bcrypt 每次验证几十毫秒，会成为鉴权热路径瓶颈。SHA-256 验证是微秒级。

### 2.3 channels —— 渠道

```sql
CREATE TABLE channels (
  id            BIGSERIAL PRIMARY KEY,
  owner_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  name          TEXT NOT NULL,
  type          TEXT NOT NULL,
  base_url      TEXT NOT NULL,
  api_key_enc   BYTEA NOT NULL,
  models        TEXT[] NOT NULL DEFAULT '{}',        -- 对外暴露的模型名
  model_mapping JSONB NOT NULL DEFAULT '{}',         -- {"对外名": "上游实际名"}
  priority      BIGINT NOT NULL DEFAULT 0,
  weight        INT NOT NULL DEFAULT 0,
  status        SMALLINT NOT NULL DEFAULT 1,
  -- 0004：自动禁用策略（连续命中 N 次停用，手动恢复；计数在 relay 内存）
  auto_disable_enabled         BOOLEAN NOT NULL DEFAULT false,
  auto_disable_threshold       INT NOT NULL DEFAULT 5,
  auto_disable_latency_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
  auto_disable_status_codes    INT[] NOT NULL DEFAULT '{}',
  auto_disable_keywords        TEXT[] NOT NULL DEFAULT '{}',
  proxy_url_enc                BYTEA,                  -- 0004：出站代理 URL（AES-GCM 加密，NULL=直连）
  quota_config                  JSONB NOT NULL DEFAULT '{}', -- 0005：自定义额度查询配置
  quota_key_enc                 BYTEA,                  -- 0005：独立额度 Key（AES-GCM，NULL=未配置）
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channels_name_unique UNIQUE (name),
  CONSTRAINT channels_type_check CHECK (type IN ('openai', 'claude', 'gemini')),
  CONSTRAINT channels_status_check CHECK (status IN (1, 2)),
  CONSTRAINT channels_weight_check CHECK (weight >= 0 AND weight <= 1000),
  CONSTRAINT channels_models_not_empty CHECK (array_length(models, 1) > 0),
  CONSTRAINT channels_mapping_object CHECK (jsonb_typeof(model_mapping) = 'object'),
  CONSTRAINT channels_quota_config_object CHECK (jsonb_typeof(quota_config) = 'object')
);

CREATE INDEX idx_channels_owner_status ON channels (owner_id, status);
CREATE INDEX idx_channels_models_gin ON channels USING GIN (models);
```

| 字段 | 说明 |
|---|---|
| `owner_id` | 添加者；共享池中用于权限（owner + admin 可改）与审计 |
| `name` | 全局唯一，用于日志和运维 |
| `type` | `openai` / `claude` / `gemini`，决定用哪个适配器 |
| `base_url` | 完整的 API 根路径（含版本段，如 `https://api.openai.com/v1`），不含能力路径 |
| `api_key_enc` | AES-256-GCM 加密后的 API Key，见 [10-security.md](10-security.md) |
| `models` | 对外暴露的模型名列表；客户端按这些名字调用 |
| `model_mapping` | 对外名 → 上游实际名；未命中时按同名转发 |
| `priority` | 优先级，降序；越高越优先 |
| `weight` | 同优先级内权重；0 表示均分 |
| `status` | `1` 启用 / `2` 禁用 |
| `quota_config` | 0005：自定义额度查询 JSONB；存声明式/脚本模式、URL 或脚本、方法、鉴权方式、静态头、JSON Body、取值项、超时与面板刷新间隔，不存凭据；结构校验见 [02-api-contract.md](02-api-contract.md#51-渠道管理admin) |
| `quota_key_enc` | 0005：独立额度 Key 的 AES-256-GCM 密文；NULL 表示未配置；明文永不返回 |

**为什么 `api_key_enc` 用 BYTEA**：AES-GCM 输出是二进制（nonce + 密文 + tag），用 BYTEA 避免 base64 编解码开销和存储膨胀。

**为什么 `models` 用 `TEXT[]`**：可用 GIN 索引反查"该模型有哪些渠道"；避免字符串解析；天然处理含逗号的模型名。

**共享池语义**：任何登录用户都可以添加渠道，渠道进入共享池供所有人调度使用。但渠道的 `base_url`、`api_key` 只在 owner/admin 的响应里出现；普通用户只看到渠道名、类型、模型、优先级、健康状态。

### 2.4 abilities —— 能力矩阵

```sql
CREATE TABLE abilities (
  model       TEXT NOT NULL,
  channel_id  BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  priority    BIGINT NOT NULL DEFAULT 0,
  weight      INT NOT NULL DEFAULT 0,

  PRIMARY KEY (model, channel_id)
);

CREATE INDEX idx_abilities_dispatch
  ON abilities (model, priority DESC, weight DESC)
  WHERE enabled = true;
```

| 字段 | 说明 |
|---|---|
| `model` + `channel_id` | 联合主键，保证不重复 |
| `enabled` | 该组合是否可用；渠道禁用时同步置 false |
| `priority` / `weight` | **冗余存储**，来自 `channels`，用于调度时避免 JOIN |

**为什么冗余 priority/weight**：调度是最热路径（每请求至少一次）。每次 JOIN `channels` 会增加 DB 压力。写入时在同一事务内同步，读取时零 JOIN。

**一致性保证**：`channels` 与 `abilities` 的更新必须在**同一事务**内。

### 2.5 channel_rules —— 规则引擎配置

```sql
CREATE TABLE channel_rules (
  id          BIGSERIAL PRIMARY KEY,
  channel_id  BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  rule_type   TEXT NOT NULL,
  config      JSONB NOT NULL,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  created_by  BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channel_rules_type_check CHECK (rule_type IN (
    'time_window', 'usage_percent', 'concurrency',
    'context_limit', 'cooldown', 'reject'
  )),
  CONSTRAINT channel_rules_config_object CHECK (jsonb_typeof(config) = 'object')
);

CREATE INDEX idx_channel_rules_channel ON channel_rules (channel_id) WHERE enabled = true;
```

同一渠道可以挂多条同类规则（例如多个停用时段），引擎逐条评估。`config` 的结构由 `rule_type` 决定，见 [04-channel-scheduling.md](04-channel-scheduling.md#6-规则引擎)。

**权限**：渠道 owner 和 admin 可以增删改该渠道的规则；每次变更写 `audit_logs`。

### 2.6 usage_logs —— 用量明细

```sql
CREATE TABLE usage_logs (
  id                BIGSERIAL,
  request_id        TEXT NOT NULL,
  user_id           BIGINT NOT NULL,
  token_id          BIGINT,
  channel_id        BIGINT,
  entry_protocol    TEXT NOT NULL,      -- openai | anthropic
  kind              TEXT NOT NULL,      -- chat | embeddings
  model             TEXT NOT NULL,      -- 对外模型名
  upstream_model    TEXT,               -- 映射后的上游模型名
  is_stream         BOOLEAN NOT NULL DEFAULT false,
  prompt_tokens     INT NOT NULL DEFAULT 0,
  completion_tokens INT NOT NULL DEFAULT 0,
  cache_read_tokens  INT NOT NULL DEFAULT 0,   -- 0004：缓存读（OpenAI cached_tokens / Anthropic cache_read / Gemini cachedContent）
  cache_write_tokens INT NOT NULL DEFAULT 0,   -- 0004：缓存写（Anthropic cache_creation；隐式缓存协议为 0）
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
```

| 字段 | 说明 |
|---|---|
| `entry_protocol` | 客户端入口协议：`openai` / `anthropic` |
| `kind` | `chat` / `embeddings` |
| `model` / `upstream_model` | 对外名与映射后的上游名，便于排查"模型映射是否生效" |
| `end_reason` | `done` / `error` / `incomplete` / `client_gone` |
| `first_token_ms` | 流式首字延迟；非流式为 NULL |
| `retry_count` | 该请求的重试次数 |
| `upstream_error` | 脱敏后的上游错误摘要，长度 ≤ 512 |

**为什么分区**：`usage_logs` 是增长最快的表。按时间分区后，范围查询只扫相关分区，老数据 `DROP PARTITION` 是 O(1)。

**分区表主键必须含分区键**（`PRIMARY KEY (id, created_at)`）——PostgreSQL 的硬约束。

**分区管理**：启动时及每天确保当前月和后两个月分区存在。

**保留清理**：`usage.PartitionManager` 每天对整月早于 `usage.retain_days`（默认 90 天）cutoff 的
`usage_logs_YYYY_MM` 分区执行 `DROP TABLE`；`usage_logs_default` 与当前/未来分区永远不会被删。

```go
func EnsurePartitions(ctx context.Context, db *sql.DB, months int) error {
    now := time.Now().UTC()
    for i := 0; i < months; i++ {
        start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0)
        end := start.AddDate(0, 1, 0)
        name := fmt.Sprintf("usage_logs_%s", start.Format("2006_01"))
        // CREATE TABLE IF NOT EXISTS ... PARTITION OF usage_logs
        //   FOR VALUES FROM (start) TO (end)
    }
    return nil
}
```

### 2.7 usage_hourly —— 预聚合

```sql
CREATE TABLE usage_hourly (
  bucket            TIMESTAMPTZ NOT NULL,
  model             TEXT NOT NULL,
  channel_id        BIGINT NOT NULL,
  entry_protocol    TEXT NOT NULL,
  kind              TEXT NOT NULL,
  requests          BIGINT NOT NULL DEFAULT 0,
  prompt_tokens     BIGINT NOT NULL DEFAULT 0,
  completion_tokens BIGINT NOT NULL DEFAULT 0,
  cache_read_tokens  BIGINT NOT NULL DEFAULT 0,  -- 0004
  cache_write_tokens BIGINT NOT NULL DEFAULT 0,  -- 0004
  errors            BIGINT NOT NULL DEFAULT 0,
  latency_sum_ms    BIGINT NOT NULL DEFAULT 0,
  latency_count     BIGINT NOT NULL DEFAULT 0,

  PRIMARY KEY (bucket, model, channel_id, entry_protocol, kind)
);

CREATE INDEX idx_usage_hourly_bucket ON usage_hourly (bucket DESC);
```

聚合任务每分钟把上一小时的 `usage_logs` 汇总进来，用 `ON CONFLICT DO UPDATE` 保证幂等。`latency_count` 只统计 `latency_ms IS NOT NULL` 的行，避免把 NULL 当 0 拉低平均值。

实际实现回看**上两个完整小时**以修正迟到数据；聚合与查询连接的会话时区固定为 UTC，bucket 按 UTC 对齐。

**这张表从第一版就启用**：仪表盘的 `interval=hour` 查询直接读它；当前未完成的小时回落到明细表。

### 2.8 notify_settings —— 通知配置

```sql
CREATE TABLE notify_settings (
  id          BIGSERIAL PRIMARY KEY,
  scene       TEXT NOT NULL,
  channel     TEXT NOT NULL,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  config      JSONB NOT NULL DEFAULT '{}',
  updated_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT notify_settings_unique UNIQUE (scene, channel),
  CONSTRAINT notify_settings_scene_check CHECK (scene IN (
    'usage_hourly', 'usage_daily', 'error_rate', 'channel_circuit', 'rule_trigger'
  )),
  CONSTRAINT notify_settings_channel_check CHECK (
    channel IN ('telegram', 'feishu', 'wecom', 'slack')
  )
);
```

| 字段 | 说明 |
|---|---|
| `scene` | 告警场景 |
| `channel` | 推送渠道 |
| `config` | JSONB，各渠道自己的非敏感配置（chat_id、threshold 等） |

**为什么用 JSONB**：不同渠道的配置字段完全不同（Telegram 要 token + chat_id，飞书要 webhook + secret）。为每种渠道建表不划算。**凭据仍走环境变量**，`config` 只存非敏感项。

### 2.9 settings —— 运行期配置

```sql
CREATE TABLE settings (
  key         TEXT PRIMARY KEY,
  value       JSONB NOT NULL,
  updated_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

运行期可热更新的全局参数（限流、超时、缓存间隔、通知阈值等）。加载时逐项覆盖代码默认值，然后做整体校验，成功后用 `atomic.Pointer` 整体替换。配置项清单见 [09-configuration.md](09-configuration.md)。

### 2.10 audit_logs —— 管理操作审计

```sql
CREATE TABLE audit_logs (
  id            BIGSERIAL PRIMARY KEY,
  actor_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
  action        TEXT NOT NULL,          -- channel.create / rule.update / ...
  object_type   TEXT NOT NULL,          -- channel / rule / token / user / setting
  object_id     TEXT NOT NULL,
  before        JSONB,
  after         JSONB,
  ip            INET,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_audit_logs_created ON audit_logs (created_at DESC);
CREATE INDEX idx_audit_logs_object ON audit_logs (object_type, object_id, created_at DESC);
CREATE INDEX idx_audit_logs_actor ON audit_logs (actor_user_id, created_at DESC);
```

**为什么需要**：共享池下任何用户改渠道规则都会影响所有人，必须能追溯"谁在何时改了什么"。写入与业务变更在同一事务内，避免"改了但没审计"。

保留 180 天，每天清理一次。

## 3. 索引策略

### 现有索引清单

| 表 | 索引 | 用途 |
|---|---|---|
| `users` | `UNIQUE(lower(email)) WHERE email IS NOT NULL` | BOOTSTRAP admin 匹配 |
| `tokens` | `(key_hash) WHERE status=1` | 鉴权热路径 |
| `tokens` | `(user_id) WHERE status=1` | 查用户令牌列表 |
| `channels` | `(owner_id, status)` | 我的渠道 |
| `channels` | GIN `models` | 反查"哪些渠道支持某模型" |
| `abilities` | `(model, priority DESC, weight DESC) WHERE enabled` | 调度热路径 |
| `channel_rules` | `(channel_id) WHERE enabled` | 缓存重建 |
| `usage_logs` | `(created_at DESC)` | 时间范围查询 |
| `usage_logs` | `(model, created_at DESC)` | 按模型查询 |
| `usage_logs` | `(user_id, created_at DESC)` | 按用户查询（普通用户只看自己） |
| `usage_logs` | `(channel_id, created_at DESC)` | 按渠道查询、`usage_percent` 统计 |
| `usage_logs` | `(request_id, created_at DESC)` | 明细按 request_id 排查 |
| `usage_hourly` | `(bucket DESC)` | 仪表盘时间序列 |
| `audit_logs` | `(created_at DESC)` / `(object_type, object_id, created_at DESC)` / `(actor_user_id, created_at DESC)` | 审计查询 |

### 不建索引的地方

| 场景 | 原因 |
|---|---|
| `channels.base_url` | 不按 URL 查询 |
| `channels.model_mapping` | 只在渠道被选中后于内存中读取 |
| `usage_logs.status_code` | 错误率查询总带时间范围，靠时间索引 + 过滤 |

**原则**：每个索引都有写入成本。只在热路径建索引，冷查询容忍慢。

### 部分索引的用法

`WHERE enabled = true` / `WHERE status = 1` 这类部分索引体积小，适合"软删除"模型（大量历史 + 少量活跃）。查询必须带相同条件才能命中。

## 4. 事务边界

### 必须在一个事务内

| 操作 | 涉及表 |
|---|---|
| 创建渠道 | `channels` + `abilities` + `audit_logs` |
| 更新渠道（模型/优先级/权重/映射） | `channels` + `abilities` + `audit_logs` |
| 禁用渠道 | `channels.status` + `abilities.enabled` + `audit_logs` |
| 创建/修改/删除规则 | `channel_rules` + `audit_logs` |
| 创建令牌 | `tokens`（单表，但需唯一性检查） |
| 修改用户角色/状态 | `users` + `audit_logs` |
| 修改系统配置 | `settings` + `audit_logs` |

### 不需要事务

| 操作 | 原因 |
|---|---|
| 写 `usage_logs` | 单行/批量插入，失败可丢弃 |
| 更新 `usage_hourly` | 单条 upsert |
| 更新 `users.last_login_at` | 单行，失败不影响登录 |
| 读操作 | 无 |

### 事务注意事项

- **不要在事务内发 HTTP 请求**（会长时间持有锁）
- 事务尽量短，超过 100ms 要审视
- 用 `context.Context` 传递超时
- 渠道变更后**提交成功再触发缓存重建**，避免缓存读到未提交数据

## 5. 数据保留策略

| 表 | 保留期 | 处理方式 |
|---|---|---|
| `usage_logs` | 90 天 | 按月 `DROP PARTITION` |
| `usage_hourly` | 永久 | 数据量小，不清理 |
| `audit_logs` | 180 天 | 每天 `DELETE WHERE created_at < cutoff` |
| `channels` / `abilities` / `users` / `tokens` / `channel_rules` | 永久 | 软删除（status/disabled） |
| `settings` / `schema_migrations` | 永久 | — |

**分区清理任务**（每天跑一次）：解析 `usage_logs_*` 分区名里的年月，对整月早于 cutoff 的分区执行 `DROP TABLE`。执行前确认不需要归档。

## 6. 查询模式

### 鉴权（最热，每请求一次）

```sql
SELECT t.id AS token_id, t.user_id, t.expires_at,
       u.name, u.role, u.status AS user_status
FROM tokens t
JOIN users u ON u.id = t.user_id
WHERE t.key_hash = $1 AND t.status = 1
LIMIT 1;
```

命中 `idx_tokens_lookup`，预期 < 1ms。`role` 一并取出，供管理端权限判断。

### 模型列表

```sql
SELECT DISTINCT model
FROM abilities
WHERE enabled = true
ORDER BY model;
```

日志明细的 `model` 列表也可从 `usage_logs` 聚合，但 `/v1/models` 应以 `abilities` 为准。

### 调度（缓存重建时执行）

```sql
SELECT channel_id, model, priority, weight
FROM abilities
WHERE enabled = true
ORDER BY model, priority DESC, weight DESC;
```

**请求路径不查 DB**——渠道信息走进程内缓存（见 [04-channel-scheduling.md](04-channel-scheduling.md)）。

### 用量汇总

```sql
SELECT
  model,
  count(*) AS requests,
  sum(prompt_tokens) AS prompt_tokens,
  sum(completion_tokens) AS completion_tokens,
  count(*) FILTER (WHERE status_code >= 400) AS errors,
  avg(latency_ms) AS avg_latency_ms
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
  AND ($3 = 0 OR user_id = $3)   -- 非 admin 强制过滤自己
GROUP BY model
ORDER BY requests DESC;
```

**分区裁剪**：`created_at` 的范围条件会让 PG 只扫相关分区。

## 7. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 用 `TIMESTAMP` 而非 `TIMESTAMPTZ` | 时区歧义，跨时区查询错乱 | 全用 `TIMESTAMPTZ` |
| 分区表主键不含分区键 | 建表失败 | 主键必须含 `created_at` |
| 在事务内发 HTTP | 长时间持锁，拖垮 DB | 先查数据、再发请求、最后写回 |
| 忘写 `WHERE status=1` 导致部分索引不命中 | 退化为全表扫 | 查询条件与索引条件一致 |
| 用 `DELETE` 清理分区数据 | 大量死元组，需要 VACUUM | 用 `DROP PARTITION` |
| `array_length` 在空数组上返回 NULL | CHECK 约束失效 | 用 `array_length(models, 1) > 0` 配合 NOT NULL DEFAULT '{}' |
| 渠道与 abilities 分开提交 | 调度读到不一致数据 | 同一事务，提交后再重建缓存 |
| 规则变更不写审计 | 共享池下无法追溯 | 与业务变更同事务写 `audit_logs` |
| 普通用户查询用量不过滤 user_id | 越权看到他人用量 | handler 层强制 `user_id = 当前用户` |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版，7 表，group 三元组） |
| 2026-11-05 | 收敛：去掉 group/usage_hourly 可选化；新增 OIDC users、owner_id、model_mapping、channel_rules、audit_logs、settings；abilities 改二元组；usage_logs 增加协议/映射/重试字段 |
| 2026-11-18 | M5：补充分区保留清理规则、预聚合两小时回看与 UTC bucket 对齐说明 |
