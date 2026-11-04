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
    // 3. 对每个未应用的版本：
    //    a. BEGIN
    //    b. 执行 SQL
    //    c. INSERT INTO schema_migrations
    //    d. COMMIT
    // 任一步失败则 ROLLBACK 并返回错误
}
```

**并发保护**：多个实例同时启动时可能重复执行。用 advisory lock：

```sql
SELECT pg_advisory_lock(12345678);
-- ... 执行迁移 ...
SELECT pg_advisory_unlock(12345678);
```

## 2. 表结构

### 2.1 channels —— 渠道

```sql
CREATE TABLE channels (
  id          BIGSERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  protocol    TEXT NOT NULL,
  base_url    TEXT NOT NULL,
  api_key_enc BYTEA NOT NULL,
  models      TEXT[] NOT NULL DEFAULT '{}',
  group_name  TEXT NOT NULL DEFAULT 'default',
  priority    BIGINT NOT NULL DEFAULT 0,
  weight      INT NOT NULL DEFAULT 0,
  status      SMALLINT NOT NULL DEFAULT 1,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT channels_name_unique UNIQUE (name),
  CONSTRAINT channels_protocol_check CHECK (protocol IN ('openai', 'claude')),
  CONSTRAINT channels_status_check CHECK (status IN (1, 2)),
  CONSTRAINT channels_weight_check CHECK (weight >= 0 AND weight <= 1000),
  CONSTRAINT channels_models_not_empty CHECK (array_length(models, 1) > 0)
);

CREATE INDEX idx_channels_group_status ON channels (group_name, status);
CREATE INDEX idx_channels_models_gin ON channels USING GIN (models);
```

| 字段 | 说明 |
|---|---|
| `name` | 唯一标识，用于日志和运维 |
| `protocol` | `openai` / `claude`，决定用哪个适配器 |
| `base_url` | 上游根地址，**不含路径**（如 `https://api.openai.com`） |
| `api_key_enc` | AES-GCM 加密后的 API Key，见 [10-security.md](10-security.md) |
| `models` | 该渠道支持的模型列表 |
| `group_name` | 所属分组 |
| `priority` | 优先级，降序；越高越优先 |
| `weight` | 同优先级内权重；0 表示"均匀" |
| `status` | `1` 启用 / `2` 禁用 |

**为什么 `api_key_enc` 用 BYTEA 而不是 TEXT**

AES-GCM 的输出是二进制（含 nonce + 密文 + tag）。用 BYTEA 避免 base64 编解码开销和存储膨胀。

**为什么 `models` 用 `TEXT[]` 而不是逗号分隔**

- 可用 GIN 索引做"该模型有哪些渠道"的反查
- 避免字符串解析，天然处理含逗号的模型名
- `array_length` 等函数直接可用

### 2.2 abilities —— 能力矩阵

```sql
CREATE TABLE abilities (
  group_name  TEXT NOT NULL,
  model       TEXT NOT NULL,
  channel_id  BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  priority    BIGINT NOT NULL DEFAULT 0,
  weight      INT NOT NULL DEFAULT 0,

  PRIMARY KEY (group_name, model, channel_id)
);

CREATE INDEX idx_abilities_dispatch
  ON abilities (group_name, model, priority DESC, weight DESC)
  WHERE enabled = true;
```

| 字段 | 说明 |
|---|---|
| `group_name` + `model` + `channel_id` | 联合主键，保证不重复 |
| `enabled` | 该组合是否可用；渠道禁用时同步置 false |
| `priority` / `weight` | **冗余存储**，来自 `channels`，用于调度时避免 JOIN |

**为什么冗余 priority/weight**

调度是最热的路径（每请求至少一次）。如果每次都要 `JOIN channels` 才能拿到 priority，会增加 DB 压力。写入时同步（渠道变更时更新 abilities），读取时零 JOIN。

**一致性保证**：`channels` 与 `abilities` 的更新必须在**同一事务**内。

```go
func (s *Store) UpdateChannel(ctx context.Context, ch *Channel) error {
    tx, err := s.db.BeginTx(ctx, nil)
    if err != nil { return err }
    defer tx.Rollback()

    // 1. 更新 channels
    // 2. 删除该渠道的旧 abilities
    // 3. 插入新 abilities
    // 4. 更新 channels.models 数组

    return tx.Commit()
}
```

### 2.3 users —— 用户

```sql
CREATE TABLE users (
  id          BIGSERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  group_name  TEXT NOT NULL DEFAULT 'default',
  status      SMALLINT NOT NULL DEFAULT 1,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT users_name_unique UNIQUE (name),
  CONSTRAINT users_status_check CHECK (status IN (1, 2))
);

CREATE INDEX idx_users_group ON users (group_name) WHERE status = 1;
```

**注意**：本期**不含额度字段**。如果将来加计费，再新增列（`quota BIGINT NOT NULL DEFAULT 0`），不需要现在预留。

### 2.4 tokens —— 访问令牌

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

**为什么 SHA-256 而不是 bcrypt**

API Key 是高熵随机串（32 字节），不需要抗暴力破解的慢哈希。SHA-256 足够，且验证快（bcrypt 每次验证要几十毫秒，会成为性能瓶颈）。

**索引注意**：`idx_tokens_lookup` 只索引 `status = 1`，因为鉴权只查启用的 token。

### 2.5 usage_logs —— 用量明细

```sql
CREATE TABLE usage_logs (
  id                BIGSERIAL,
  request_id        TEXT NOT NULL,
  user_id           BIGINT NOT NULL,
  token_id          BIGINT,
  channel_id        BIGINT,
  protocol          TEXT NOT NULL,
  model             TEXT NOT NULL,
  is_stream         BOOLEAN NOT NULL DEFAULT false,
  prompt_tokens     INT NOT NULL DEFAULT 0,
  completion_tokens INT NOT NULL DEFAULT 0,
  status_code       INT NOT NULL,
  end_reason        TEXT,
  latency_ms        INT,
  first_token_ms    INT,
  upstream_error    TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),

  PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
```

| 字段 | 说明 |
|---|---|
| `end_reason` | `done` / `error` / `incomplete` / `client_gone` |
| `first_token_ms` | 流式首字延迟；非流式为 NULL |
| `upstream_error` | 脱敏后的上游错误摘要，长度 ≤ 512 |

**为什么分区**

`usage_logs` 是增长最快的表（每请求一行）。按时间分区后：
- 查询"最近 7 天"只扫 1–2 个分区，不扫全表
- 老数据 `DROP PARTITION` 是 O(1)，`DELETE` 是 O(n) 且产生大量死元组

**分区表主键必须含分区键**（`PRIMARY KEY (id, created_at)`）——这是 PostgreSQL 的硬约束。

**分区管理**：启动时确保当前月和下个月的分区存在。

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
}
```

### 2.6 usage_hourly —— 预聚合

```sql
CREATE TABLE usage_hourly (
  bucket            TIMESTAMPTZ NOT NULL,
  model             TEXT NOT NULL,
  channel_id        BIGINT NOT NULL,
  protocol          TEXT NOT NULL,
  requests          BIGINT NOT NULL DEFAULT 0,
  prompt_tokens     BIGINT NOT NULL DEFAULT 0,
  completion_tokens BIGINT NOT NULL DEFAULT 0,
  errors            BIGINT NOT NULL DEFAULT 0,
  latency_sum_ms    BIGINT NOT NULL DEFAULT 0,

  PRIMARY KEY (bucket, model, channel_id, protocol)
);

CREATE INDEX idx_usage_hourly_bucket ON usage_hourly (bucket DESC);
```

**何时启用**：`usage_logs` 超过 1000 万行，或 `/api/usage/timeseries` 超过 1 秒。**在此之前不需要这张表**。

聚合任务每分钟跑一次，把上一小时的 `usage_logs` 汇总进来：

```sql
INSERT INTO usage_hourly (bucket, model, channel_id, protocol, requests, prompt_tokens, completion_tokens, errors, latency_sum_ms)
SELECT
  date_trunc('hour', created_at) AS bucket,
  model, channel_id, protocol,
  count(*),
  sum(prompt_tokens),
  sum(completion_tokens),
  count(*) FILTER (WHERE status_code >= 400),
  sum(latency_ms)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY 1, 2, 3, 4
ON CONFLICT (bucket, model, channel_id, protocol) DO UPDATE SET
  requests = EXCLUDED.requests,
  prompt_tokens = EXCLUDED.prompt_tokens,
  completion_tokens = EXCLUDED.completion_tokens,
  errors = EXCLUDED.errors,
  latency_sum_ms = EXCLUDED.latency_sum_ms;
```

用 `ON CONFLICT DO UPDATE` 保证幂等——重复跑不会重复累加。

### 2.7 notify_settings —— 通知配置

```sql
CREATE TABLE notify_settings (
  id          BIGSERIAL PRIMARY KEY,
  scene       TEXT NOT NULL,
  channel     TEXT NOT NULL,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  config      JSONB NOT NULL DEFAULT '{}',
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),

  CONSTRAINT notify_settings_unique UNIQUE (scene, channel),
  CONSTRAINT notify_settings_scene_check CHECK (
    scene IN ('usage_hourly', 'usage_daily', 'error_rate', 'channel_circuit')
  ),
  CONSTRAINT notify_settings_channel_check CHECK (
    channel IN ('telegram', 'feishu', 'wecom', 'slack')
  )
);
```

| 字段 | 说明 |
|---|---|
| `scene` | 告警场景 |
| `channel` | 推送渠道 |
| `config` | JSONB，各渠道自己的配置（webhook URL、token 等） |

**为什么用 JSONB 而不是拆表**

不同渠道的配置字段完全不同（Telegram 要 token + chat_id，飞书要 webhook + secret）。用 JSONB 避免为每种渠道建一张表。

**注意**：`config` 里的 webhook URL 本身是凭据，读取时需限制权限（见 [10-security.md](10-security.md)）。

## 3. 索引策略

### 现有索引清单

| 表 | 索引 | 用途 |
|---|---|---|
| `channels` | `(group_name, status)` | 按分组查启用渠道 |
| `channels` | GIN `models` | 反查"哪些渠道支持某模型" |
| `abilities` | `(group_name, model, priority DESC, weight DESC) WHERE enabled` | 调度热路径 |
| `users` | `(group_name) WHERE status=1` | 按分组查用户 |
| `tokens` | `(key_hash) WHERE status=1` | 鉴权热路径 |
| `tokens` | `(user_id) WHERE status=1` | 查用户令牌列表 |
| `usage_logs` | `(created_at DESC)` | 时间范围查询 |
| `usage_logs` | `(model, created_at DESC)` | 按模型查询 |
| `usage_logs` | `(user_id, created_at DESC)` | 按用户查询 |

### 不建索引的地方

| 场景 | 原因 |
|---|---|
| `usage_logs.channel_id` | 按渠道查用量是低频操作；分区后扫单分区可接受 |
| `usage_logs.request_id` | 只在排查单个请求时用，全表扫可接受 |
| `channels.base_url` | 不按 URL 查询 |

**原则**：每个索引都有写入成本。只在热路径建索引，冷查询容忍慢。

### 部分索引的用法

`WHERE enabled = true` / `WHERE status = 1` 这类部分索引：

- 索引体积小（只含有效数据）
- 查询必须带相同条件才能命中
- 适合"软删除"模型（大量历史数据 + 少量活跃数据）

## 4. 事务边界

### 必须在一个事务内

| 操作 | 涉及表 |
|---|---|
| 创建渠道 | `channels` + `abilities` |
| 更新渠道模型列表 | `channels` + `abilities`（删旧插新） |
| 禁用渠道 | `channels.status` + `abilities.enabled` |
| 创建令牌 | `tokens`（单表，但需唯一性检查） |

### 不需要事务

| 操作 | 原因 |
|---|---|
| 写 `usage_logs` | 单行插入，失败可丢弃 |
| 更新 `usage_hourly` | 单条 upsert |
| 读操作 | 无 |

### 事务注意事项

- **不要在事务内发 HTTP 请求**（会长时间持有锁）
- 事务尽量短，超过 100ms 要审视
- 用 `context.Context` 传递超时

## 5. 数据保留策略

| 表 | 保留期 | 处理方式 |
|---|---|---|
| `usage_logs` | 90 天 | 按月 `DROP PARTITION` |
| `usage_hourly` | 永久 | 数据量小，不需要清理 |
| `channels` / `abilities` / `users` / `tokens` | 永久 | 软删除 |
| `schema_migrations` | 永久 | — |

**分区清理任务**（每天跑一次）：

```go
func DropOldPartitions(ctx context.Context, db *sql.DB, retainDays int) error {
    cutoff := time.Now().UTC().AddDate(0, 0, -retainDays)
    // 查出所有 usage_logs_* 分区
    // 对 start < cutoff 的分区执行 DROP TABLE
}
```

**注意**：`DROP TABLE` 分区是不可逆的。执行前检查分区是否已被归档（如果需要长期保留，先导出到对象存储）。

## 6. 查询模式

### 鉴权（最热，每请求一次）

```sql
SELECT t.id, t.user_id, t.expires_at, u.name, u.group_name, u.status
FROM tokens t
JOIN users u ON u.id = t.user_id
WHERE t.key_hash = $1 AND t.status = 1
LIMIT 1;
```

命中 `idx_tokens_lookup`，预期 < 1ms。

### 调度（每请求 1–3 次，随重试次数）

```sql
SELECT channel_id, priority, weight
FROM abilities
WHERE group_name = $1 AND model = $2 AND enabled = true
ORDER BY priority DESC, weight DESC;
```

命中 `idx_abilities_dispatch`。

**但实际不查 DB**——渠道信息走进程内缓存（见 [04-channel-scheduling.md](04-channel-scheduling.md)）。这条 SQL 只在缓存重建时执行。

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

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
