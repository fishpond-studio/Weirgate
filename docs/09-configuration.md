# 09 · 配置管理

配置分两层：**环境变量**（启动期，不可变）和**数据库配置**（运行期，可热更新）。

## 1. 环境变量

启动时必须提供，进程内不可变。

| 变量 | 必需 | 默认 | 说明 |
|---|---|---|---|
| `WEIRGATE_HTTP_ADDR` | ❌ | `:8080` | HTTP 监听地址 |
| `WEIRGATE_DB_DSN` | ✅ | — | PostgreSQL DSN |
| `WEIRGATE_REDIS_ADDR` | ✅ | — | Redis 地址（`host:port`） |
| `WEIRGATE_REDIS_PASSWORD` | ❌ | — | Redis 密码 |
| `WEIRGATE_REDIS_DB` | ❌ | `0` | Redis 库号 |
| `WEIRGATE_ADMIN_TOKEN` | ✅ | — | 管理接口的 Bearer Token |
| `WEIRGATE_ENCRYPTION_KEY` | ✅ | — | 渠道 API Key 加密密钥（32 字节 hex） |
| `WEIRGATE_LOG_LEVEL` | ❌ | `info` | `debug` / `info` / `warn` / `error` |
| `WEIRGATE_LOG_FORMAT` | ❌ | `json` | `json` / `text` |
| `TELEGRAM_BOT_TOKEN` | ❌ | — | Telegram Bot Token |
| `FEISHU_WEBHOOK_SECRET` | ❌ | — | 飞书签名密钥 |

**校验规则**：

- 缺少必需的变量 → 启动失败，打印清晰的错误
- `WEIRGATE_ENCRYPTION_KEY` 必须是 64 个 hex 字符（32 字节）
- `WEIRGATE_ADMIN_TOKEN` 长度 ≥ 32

```go
func LoadEnv() (*Env, error) {
    e := &Env{
        HTTPAddr:      getEnv("WEIRGATE_HTTP_ADDR", ":8080"),
        DBDSN:         os.Getenv("WEIRGATE_DB_DSN"),
        RedisAddr:     os.Getenv("WEIRGATE_REDIS_ADDR"),
        AdminToken:    os.Getenv("WEIRGATE_ADMIN_TOKEN"),
        EncryptionKey: os.Getenv("WEIRGATE_ENCRYPTION_KEY"),
        // ...
    }

    var missing []string
    if e.DBDSN == "" { missing = append(missing, "WEIRGATE_DB_DSN") }
    if e.RedisAddr == "" { missing = append(missing, "WEIRGATE_REDIS_ADDR") }
    if e.AdminToken == "" { missing = append(missing, "WEIRGATE_ADMIN_TOKEN") }
    if e.EncryptionKey == "" { missing = append(missing, "WEIRGATE_ENCRYPTION_KEY") }

    if len(missing) > 0 {
        return nil, fmt.Errorf("missing required env vars: %s", strings.Join(missing, ", "))
    }

    if len(e.AdminToken) < 32 {
        return nil, errors.New("WEIRGATE_ADMIN_TOKEN must be at least 32 characters")
    }

    key, err := hex.DecodeString(e.EncryptionKey)
    if err != nil || len(key) != 32 {
        return nil, errors.New("WEIRGATE_ENCRYPTION_KEY must be 64 hex characters (32 bytes)")
    }
    e.encryptionKeyBytes = key

    return e, nil
}
```

## 2. 数据库配置

运行期可变的配置存 `settings` 表。

```sql
CREATE TABLE settings (
  key         TEXT PRIMARY KEY,
  value       JSONB NOT NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_by  TEXT
);
```

### 2.1 配置项清单

| Key | 类型 | 默认 | 说明 |
|---|---|---|---|
| `rate_limit.token_per_minute` | int | `100` | 每 Token 每分钟请求上限 |
| `rate_limit.model_per_minute` | object | `{}` | 按模型的限制，如 `{"gpt-4o": 50}` |
| `rate_limit.ip_per_minute` | int | `20` | 未认证请求的 IP 限制 |
| `relay.max_retries` | int | `2` | 最大重试次数 |
| `relay.upstream_connect_timeout` | duration | `10s` | 连接上游超时 |
| `relay.upstream_first_byte_timeout` | duration | `30s` | 首字节超时 |
| `relay.stream_idle_timeout` | duration | `60s` | 流空闲超时 |
| `relay.max_request_body_bytes` | int | `10485760` | 请求体上限（10MB） |
| `channel.cache_sync_interval` | duration | `30s` | 渠道缓存重建间隔 |
| `channel.circuit_failure_threshold` | int | `5` | 熔断触发阈值 |
| `channel.circuit_open_duration` | duration | `60s` | 初始熔断时长 |
| `usage.batch_size` | int | `100` | 用量批量写入的行数 |
| `usage.flush_interval` | duration | `500ms` | 用量刷新间隔 |
| `usage.retain_days` | int | `90` | 用量明细保留天数 |
| `notify.error_rate_threshold` | float | `0.1` | 错误率告警阈值 |
| `notify.throttle_window` | duration | `5m` | 告警去重窗口 |

### 2.2 加载与校验

```go
type Settings struct {
    RateLimit struct {
        TokenPerMinute int            `json:"token_per_minute"`
        ModelPerMinute map[string]int `json:"model_per_minute"`
        IPPerMinute    int            `json:"ip_per_minute"`
    } `json:"rate_limit"`
    Relay struct {
        MaxRetries              int           `json:"max_retries"`
        UpstreamConnectTimeout  time.Duration `json:"upstream_connect_timeout"`
        // ...
    } `json:"relay"`
    // ...
}
```

**加载流程**：

```go
func (m *Manager) Load(ctx context.Context) (*Settings, error) {
    rows, err := m.db.QueryContext(ctx, `SELECT key, value FROM settings`)
    if err != nil {
        return nil, err
    }
    defer rows.Close()

    raw := make(map[string]json.RawMessage)
    for rows.Next() {
        var k string
        var v json.RawMessage
        if err := rows.Scan(&k, &v); err != nil {
            return nil, err
        }
        raw[k] = v
    }

    s := DefaultSettings()
    // 逐项覆盖默认值
    if v, ok := raw["rate_limit.token_per_minute"]; ok {
        json.Unmarshal(v, &s.RateLimit.TokenPerMinute)
    }
    // ...

    if err := s.Validate(); err != nil {
        return nil, err
    }
    return s, nil
}
```

**校验规则**（`Validate()`）：

| 字段 | 规则 |
|---|---|
| `max_retries` | `[0, 5]` |
| `token_per_minute` | `> 0` |
| `upstream_connect_timeout` | `[1s, 60s]` |
| `usage.retain_days` | `[7, 365]` |
| `error_rate_threshold` | `(0, 1]` |

校验失败时**拒绝加载，保留旧配置**，并记录错误日志。

## 3. 热更新机制

### 3.1 快照 + 原子替换

```go
type Manager struct {
    db      *sql.DB
    current atomic.Pointer[Settings]
    trigger chan struct{}
}

func (m *Manager) Get() *Settings {
    return m.current.Load()
}

func (m *Manager) Reload(ctx context.Context) error {
    s, err := m.Load(ctx)
    if err != nil {
        return err
    }
    m.current.Store(s)
    return nil
}

func (m *Manager) Run(ctx context.Context) {
    ticker := time.NewTicker(30 * time.Second)
    defer ticker.Stop()

    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            if err := m.Reload(ctx); err != nil {
                slog.Error("settings reload failed, keeping previous", "err", err)
            }
        case <-m.trigger:
            if err := m.Reload(ctx); err != nil {
                slog.Error("settings reload failed, keeping previous", "err", err)
            }
        }
    }
}
```

**为什么用快照**

new-api 的做法是逐条 `updateOptionMap`，导致配置在加载过程中存在**中间态**——如果某个判定依赖两个配置项，在加载完第一个但还没加载第二个时，判定会出错。

new-api 曾经因为这个踩过坑：`IsPaymentComplianceConfirmed()` 是 `ComplianceConfirmed && TermsVersion == "v1"` 两个字段的 AND，在首次加载时 `TermsVersion` 还是空字符串，导致短暂返回 `false`。

**快照替换保证**：读路径拿到的永远是一个自洽的完整配置，不存在"一半新一半旧"。

### 3.2 管理接口触发

```go
func (h *AdminHandler) UpdateSetting(c *gin.Context) {
    var req struct {
        Key   string          `json:"key"`
        Value json.RawMessage `json:"value"`
    }
    if err := c.ShouldBindJSON(&req); err != nil {
        // ...
    }

    // 1. 校验 key 在白名单内
    if !validSettingKeys[req.Key] {
        // 返回 400
    }

    // 2. 写入 DB
    _, err := h.db.ExecContext(c, `
        INSERT INTO settings (key, value, updated_by)
        VALUES ($1, $2, $3)
        ON CONFLICT (key) DO UPDATE SET
          value = EXCLUDED.value,
          updated_at = now(),
          updated_by = EXCLUDED.updated_by
    `, req.Key, req.Value, "admin")
    if err != nil {
        // ...
    }

    // 3. 立即重载
    if err := h.settings.Reload(c); err != nil {
        // 返回错误，说明配置已写入但加载失败
    }

    c.JSON(200, gin.H{"success": true})
}
```

**关键**：写入 DB 后**立即重载**，不等 30s 定时器。

## 4. 配置的优先级

```
环境变量  >  数据库 settings  >  代码默认值
```

- 环境变量：启动期决定，不可改（改了要重启）
- 数据库：运行期可改
- 默认值：代码里写死，作为兜底

**冲突处理**：如果某个配置既在环境变量又在 DB 里（不应该发生），以环境变量为准，并记录警告。

## 5. 配置变更的审计

```sql
-- settings 表已有 updated_at 和 updated_by
-- 如果需要完整审计，另建表
CREATE TABLE settings_audit (
  id          BIGSERIAL PRIMARY KEY,
  key         TEXT NOT NULL,
  old_value   JSONB,
  new_value   JSONB NOT NULL,
  changed_by  TEXT NOT NULL,
  changed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

**本期可选**：如果团队只有几个人，`settings.updated_by` + `updated_at` 足够。需要完整审计再加表。

## 6. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 逐条更新配置 | 中间态导致判定错误 | 快照 + 原子替换 |
| 加载失败时清空配置 | 服务不可用 | 保留旧配置 |
| 校验在写入之后 | 脏数据进库 | 写入前校验 |
| 配置项无白名单 | 任意 key 写入 | 白名单校验 |
| 用 `time.Duration` 直接反序列化 | JSON 里 `"30s"` 解析失败 | 自定义 `Duration` 类型 |
| 环境变量和 DB 同时配置 | 优先级不清 | 明确优先级并告警 |
| 没有配置变更审计 | 出问题查不到谁改的 | `updated_by` + `updated_at` |

**自定义 Duration 类型**：

```go
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
    var s string
    if err := json.Unmarshal(b, &s); err != nil {
        return err
    }
    parsed, err := time.ParseDuration(s)
    if err != nil {
        return err
    }
    *d = Duration(parsed)
    return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
    return json.Marshal(time.Duration(d).String())
}
```

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
