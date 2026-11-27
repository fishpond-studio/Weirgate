# 09 · 配置管理

配置分两层：**环境变量**（启动期，不可变）和**数据库配置**（运行期，可热更新）。

## 1. 环境变量

启动时必须提供（或使用默认值），进程内不可变。修改后需要重启。

| 变量 | 必需 | 默认 | 说明 |
|---|---|---|---|
| `WEIRGATE_HTTP_ADDR` | ❌ | `:8080` | HTTP 监听地址 |
| `WEIRGATE_PUBLIC_BASE_URL` | ✅ | — | 对外访问根地址，如 `https://gateway.example.com`；用于 OIDC 回调和 Origin 校验 |
| `WEIRGATE_TRUST_PROXY` | ❌ | `false` | 是否信任 `X-Forwarded-For` / `X-Forwarded-Proto`（仅当部署在可信反向代理后） |
| `WEIRGATE_DB_DSN` | ✅ | — | PostgreSQL DSN |
| `WEIRGATE_REDIS_ADDR` | ✅ | — | Redis 地址（`host:port`） |
| `WEIRGATE_REDIS_PASSWORD` | ❌ | — | Redis 密码 |
| `WEIRGATE_REDIS_DB` | ❌ | `0` | Redis 库号 |
| `WEIRGATE_ENCRYPTION_KEY` | ✅ | — | 渠道 API Key 加密密钥（32 字节 hex，64 个字符） |
| `WEIRGATE_SESSION_SECRET` | ✅ | — | 会话 ID 的 HMAC 密钥（32 字节 hex） |
| `WEIRGATE_OIDC_ISSUER_URL` | ✅ | — | IdP issuer，必须与发现文档里的 `issuer` 逐字符一致（含尾部斜杠），如 `https://auth.example.com` 或 `https://auth.example.com/application/o/gateway/` |
| `WEIRGATE_OIDC_CLIENT_ID` | ✅ | — | OIDC 客户端 ID |
| `WEIRGATE_OIDC_CLIENT_SECRET` | ✅ | — | OIDC 客户端密钥 |
| `WEIRGATE_OIDC_REDIRECT_URL` | ✅ | — | 回调地址，如 `https://gateway.example.com/api/auth/callback` |
| `WEIRGATE_OIDC_SCOPES` | ❌ | `openid profile email` | 授权 scope |
| `WEIRGATE_BOOTSTRAP_ADMIN_EMAIL` | ✅ | — | 首个 admin 的邮箱；首次 OIDC 登录匹配后授 admin |
| `WEIRGATE_LOG_LEVEL` | ❌ | `info` | `debug` / `info` / `warn` / `error` |
| `WEIRGATE_LOG_FORMAT` | ❌ | `json` | `json` / `text` |
| `WEIRGATE_DATA_DIR` | ❌ | `/var/lib/weirgate`（不存在且不可创建时回落 `./data`） | 本地数据目录；DB 故障时用量记录落盘到该目录下的 `usage-fallback-*.jsonl` |
| `TELEGRAM_BOT_TOKEN` | ❌ | — | Telegram Bot Token |
| `FEISHU_WEBHOOK_SECRET` | ❌ | — | 飞书签名密钥 |

**已移除**：`WEIRGATE_ADMIN_TOKEN`。管理面改为 OIDC 会话 + 角色，不再有静态 admin token。

**校验规则**：

- 缺少必需的变量 → 启动失败，打印清晰的错误
- `WEIRGATE_ENCRYPTION_KEY` / `WEIRGATE_SESSION_SECRET` 必须是 64 个 hex 字符（32 字节）
- `WEIRGATE_PUBLIC_BASE_URL` 必须是合法 `https://` URL（本地开发允许 `http://localhost`）
- `WEIRGATE_BOOTSTRAP_ADMIN_EMAIL` 必须是合法邮箱
- `WEIRGATE_OIDC_REDIRECT_URL` 的 origin 必须与 `WEIRGATE_PUBLIC_BASE_URL` 一致

```go
func LoadEnv() (*Env, error) {
    e := &Env{
        HTTPAddr:       getEnv("WEIRGATE_HTTP_ADDR", ":8080"),
        PublicBaseURL:  os.Getenv("WEIRGATE_PUBLIC_BASE_URL"),
        DBDSN:          os.Getenv("WEIRGATE_DB_DSN"),
        RedisAddr:      os.Getenv("WEIRGATE_REDIS_ADDR"),
        EncryptionKey:  os.Getenv("WEIRGATE_ENCRYPTION_KEY"),
        SessionSecret:  os.Getenv("WEIRGATE_SESSION_SECRET"),
        OIDCIssuer:     os.Getenv("WEIRGATE_OIDC_ISSUER_URL"),
        OIDCClientID:   os.Getenv("WEIRGATE_OIDC_CLIENT_ID"),
        OIDCClientSecret: os.Getenv("WEIRGATE_OIDC_CLIENT_SECRET"),
        OIDCRedirectURL:  os.Getenv("WEIRGATE_OIDC_REDIRECT_URL"),
        BootstrapAdminEmail: strings.ToLower(os.Getenv("WEIRGATE_BOOTSTRAP_ADMIN_EMAIL")),
    }

    var missing []string
    for _, item := range []struct{ name, value string }{
        {"WEIRGATE_PUBLIC_BASE_URL", e.PublicBaseURL},
        {"WEIRGATE_DB_DSN", e.DBDSN},
        {"WEIRGATE_REDIS_ADDR", e.RedisAddr},
        {"WEIRGATE_ENCRYPTION_KEY", e.EncryptionKey},
        {"WEIRGATE_SESSION_SECRET", e.SessionSecret},
        {"WEIRGATE_OIDC_ISSUER_URL", e.OIDCIssuer},
        {"WEIRGATE_OIDC_CLIENT_ID", e.OIDCClientID},
        {"WEIRGATE_OIDC_CLIENT_SECRET", e.OIDCClientSecret},
        {"WEIRGATE_OIDC_REDIRECT_URL", e.OIDCRedirectURL},
        {"WEIRGATE_BOOTSTRAP_ADMIN_EMAIL", e.BootstrapAdminEmail},
    } {
        if item.value == "" {
            missing = append(missing, item.name)
        }
    }
    if len(missing) > 0 {
        return nil, fmt.Errorf("missing required env vars: %s", strings.Join(missing, ", "))
    }

    if err := validateHexKey(e.EncryptionKey); err != nil {
        return nil, fmt.Errorf("WEIRGATE_ENCRYPTION_KEY: %w", err)
    }
    if err := validateHexKey(e.SessionSecret); err != nil {
        return nil, fmt.Errorf("WEIRGATE_SESSION_SECRET: %w", err)
    }
    // ... URL / email 校验
    return e, nil
}
```

### 1.1 OIDC 启动行为

启动时拉取 `{issuer}/.well-known/openid-configuration` 并缓存 JWKS。issuer 本身原样保留（只在拼接 well-known URL 时去掉尾部斜杠），因为 ID Token 校验要求它与发现文档里的 `issuer` 完全相等。

**OIDC 不可用不阻塞启动**：

- discovery 失败 → 记录 error，登录接口返回 503，AI 流量继续正常服务
- 后台每小时刷新 JWKS；失败时保留旧密钥
- 这保证 IdP 故障不会导致网关整体不可用

## 2. 数据库配置

运行期可变的配置存 `settings` 表。

```sql
CREATE TABLE settings (
  key         TEXT PRIMARY KEY,
  value       JSONB NOT NULL,
  updated_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

### 2.1 配置项清单

| Key | 类型 | 默认 | 热更新 | 说明 |
|---|---|---|---|---|
| `auth.session_ttl` | duration | `168h` | ✅ | 会话滑动过期时间 |
| `auth.login_ip_per_minute` | int | `10` | ✅ | 登录接口每 IP 每分钟上限 |
| `rate_limit.token_per_minute` | int | `100` | ✅ | 每 Token 每分钟请求上限 |
| `rate_limit.model_per_minute` | object | `{}` | ✅ | 按模型的限制，如 `{"gpt-4o": 50}` |
| `rate_limit.admin_per_minute` | int | `300` | ✅ | 管理接口每会话每分钟上限 |
| `rate_limit.ip_per_minute` | int | `20` | ✅ | 未认证请求的 IP 限制 |
| `relay.max_retries` | int | `2` | ✅ | 最大重试次数 |
| `relay.default_max_output_tokens` | int | `4096` | ✅ | 转 Claude 上游时 `max_tokens` 缺省值 |
| `relay.upstream_connect_timeout` | duration | `10s` | ✅ | 连接上游超时 |
| `relay.upstream_first_byte_timeout` | duration | `30s` | ✅ | 首字节超时 |
| `relay.non_stream_timeout` | duration | `5m` | ✅ | 非流式响应体（chat / embeddings）读取空闲超时，与 `stream_idle_timeout` 解耦 |
| `relay.stream_idle_timeout` | duration | `60s` | ✅ | 流空闲超时 |
| `relay.max_request_body_bytes` | int | `10485760` | ✅ | 请求体上限（10MB） |
| `channel.cache_sync_interval` | duration | `30s` | ❌ 需重启 | 渠道缓存重建间隔（ticker 启动时固定） |
| `channel.health_window` | duration | `5m` | ✅ | 健康快照统计窗口 |
| `rules.usage_snapshot_interval` | duration | `60s` | ✅ | `usage_percent` 快照刷新间隔 |
| `rules.usage_snapshot_stale_after` | duration | `5m` | ✅ | 快照过期后 fail-open |
| `usage.batch_size` | int | `100` | ✅ | 用量批量写入的行数 |
| `usage.flush_interval` | duration | `500ms` | ✅ | 用量刷新间隔 |
| `usage.retain_days` | int | `90` | ✅ | 用量明细保留天数 |
| `ranking.user_ranking_enabled` | int | `1` | ✅ | 用户排行榜对普通用户可见（0 关闭，管理员不受影响） |
| `notify.error_rate_threshold` | float | `0.1` | ✅ | 错误率告警阈值 |
| `notify.throttle_window` | duration | `5m` | ✅ | 告警去重窗口 |

**热更新边界**：标记 ❌ 的配置在启动时读取一次（驱动 ticker 的周期），改后需要重启进程。其余配置通过快照热更新。

### 2.2 加载与校验

```go
type Settings struct {
    Auth struct {
        SessionTTL        time.Duration `json:"session_ttl"`
        LoginIPPerMinute  int           `json:"login_ip_per_minute"`
    } `json:"auth"`
    RateLimit struct {
        TokenPerMinute int            `json:"token_per_minute"`
        ModelPerMinute map[string]int `json:"model_per_minute"`
        AdminPerMinute int            `json:"admin_per_minute"`
        IPPerMinute    int            `json:"ip_per_minute"`
    } `json:"rate_limit"`
    Relay struct {
        MaxRetries              int           `json:"max_retries"`
        DefaultMaxOutputTokens  int           `json:"default_max_output_tokens"`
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
    // 逐项覆盖默认值；未知 key 告警并忽略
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
| `admin_per_minute` | `> 0` |
| `session_ttl` | `[1h, 720h]` |
| `upstream_connect_timeout` | `[1s, 60s]` |
| `non_stream_timeout` | `[10s, 3600s]` |
| `stream_idle_timeout` | `[10s, 600s]` |
| `usage.retain_days` | `[7, 365]` |
| `ranking.user_ranking_enabled` | `{0, 1}` |
| `usage.batch_size` | `[1, 1000]` |
| `usage.flush_interval` | `[50ms, 10s]` |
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

**为什么用快照**：new-api 逐条 `updateOptionMap`，配置加载过程中存在中间态。如果某个判定依赖两个配置项，加载完第一个但还没加载第二个时，判定会出错。快照替换保证读路径拿到的永远是自洽的完整配置。

### 3.2 管理接口触发

```go
func (h *AdminHandler) UpdateSetting(w http.ResponseWriter, r *http.Request) {
    var req struct {
        Key   string          `json:"key"`
        Value json.RawMessage `json:"value"`
    }
    // 1. 校验 key 在白名单内
    // 2. 按类型校验 value（写入前校验，脏数据不进库）
    // 3. 同一事务：写 settings + 写 audit_logs
    // 4. 立即重载配置快照，不等 30s
}
```

**关键**：写入 DB 后**立即重载**；校验失败返回 400，不落库。

## 4. 配置的优先级

```
环境变量  >  数据库 settings  >  代码默认值
```

- 环境变量：启动期决定，不可改（改了要重启）
- 数据库：运行期可改
- 默认值：代码里写死，作为兜底

**冲突处理**：如果某个配置既在环境变量又在 DB 里（不应该发生），以环境变量为准，并记录警告。

## 5. 配置变更的审计

`audit_logs` 记录：

- `action = setting.update`
- `object_type = setting`
- `object_id = <key>`
- `before` / `after` 为 JSONB
- `actor_user_id` / `ip` / `created_at`

`sensitive` 配置（如未来可能出现的 webhook URL）在写审计前脱敏。

## 6. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 逐条更新配置 | 中间态导致判定错误 | 快照 + 原子替换 |
| 加载失败时清空配置 | 服务不可用 | 保留旧配置 |
| 校验在写入之后 | 脏数据进库 | 写入前校验 |
| 配置项无白名单 | 任意 key 写入 | 白名单校验 |
| 用 `time.Duration` 直接反序列化 | JSON 里 `"30s"` 解析失败 | 自定义 `Duration` 类型 |
| 环境变量和 DB 同时配置 | 优先级不清 | 明确优先级并告警 |
| 把 OIDC/加密密钥写进 DB | 密钥扩散 | 密钥只走环境变量 |
| 改 ticker 周期后不重启 | 配置看似生效实则没有 | 标注"需重启"并在 UI 提示 |
| OIDC discovery 失败导致启动失败 | IdP 抖动拖垮网关 | 不阻塞启动，登录返回 503 |
| 没有配置变更审计 | 出问题查不到谁改的 | `audit_logs` |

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
| 2026-11-05 | 初稿（工程版：ADMIN_TOKEN、无 OIDC） |
| 2026-11-05 | 收敛：移除 ADMIN_TOKEN，加入 OIDC/SESSION/PUBLIC_BASE_URL/TRUST_PROXY；配置项补规则引擎、OIDC 启动行为、热更新边界 |
| 2026-11-06 | 新增 `relay.non_stream_timeout`（默认 5m），将非流式响应体读取超时与 `stream_idle_timeout` 解耦 |
| 2026-11-18 | M5：新增 `WEIRGATE_DATA_DIR`（用量落盘兜底目录）；`usage.batch_size` / `usage.flush_interval` / `usage.retain_days` 与 `channel.health_window` 接入热更新快照，补充取值范围 |
