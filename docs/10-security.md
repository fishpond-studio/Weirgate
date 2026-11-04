# 10 · 安全设计

## 1. 密钥存储

### 1.1 渠道 API Key

存 `channels.api_key_enc BYTEA`，用 AES-256-GCM 加密。

```go
type Cipher struct {
    aead cipher.AEAD
}

func NewCipher(key []byte) (*Cipher, error) {
    block, err := aes.NewCipher(key)
    if err != nil {
        return nil, err
    }
    aead, err := cipher.NewGCM(block)
    if err != nil {
        return nil, err
    }
    return &Cipher{aead: aead}, nil
}

func (c *Cipher) Encrypt(plaintext string) ([]byte, error) {
    nonce := make([]byte, c.aead.NonceSize())
    if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
        return nil, err
    }
    // nonce || ciphertext || tag
    out := c.aead.Seal(nonce, nonce, []byte(plaintext), nil)
    return out, nil
}

func (c *Cipher) Decrypt(data []byte) (string, error) {
    ns := c.aead.NonceSize()
    if len(data) < ns {
        return "", errors.New("ciphertext too short")
    }
    nonce, ct := data[:ns], data[ns:]
    plain, err := c.aead.Open(nil, nonce, ct, nil)
    if err != nil {
        return "", err
    }
    return string(plain), nil
}
```

**格式**：`nonce(12B) || ciphertext || tag(16B)`，整体存 BYTEA。

**为什么用 GCM 而不是 CBC**

GCM 是 AEAD（认证加密），自带完整性校验。CBC 需要额外的 HMAC，且容易用错（padding oracle 攻击）。

**密钥轮换**

`WEIRGATE_ENCRYPTION_KEY` 更换后，旧数据无法解密。轮换流程：

1. 用旧密钥启动，导出所有解密后的 key（临时明文，只在内网）
2. 用新密钥加密写回
3. 更换环境变量

**本期建议**：密钥一旦设置就不要轮换。如果必须轮换，写一个一次性迁移工具。

### 1.2 用户 Token

只存 SHA-256 哈希。

```go
func HashToken(plain string) string {
    h := sha256.Sum256([]byte(plain))
    return hex.EncodeToString(h[:])
}

func GenerateToken() string {
    b := make([]byte, 32)
    if _, err := io.ReadFull(rand.Reader, b); err != nil {
        panic(err)
    }
    return "sk-" + hex.EncodeToString(b)
}
```

**为什么 SHA-256 而不是 bcrypt/argon2**

- Token 是 256 位随机数，熵足够高，不存在字典攻击
- bcrypt 每次验证要几十毫秒，会成为鉴权热路径的瓶颈
- SHA-256 验证是微秒级

**对比**：密码（用户输入的低熵字符串）必须用 bcrypt/argon2；API Key（高熵随机串）用 SHA-256 即可。

### 1.3 管理 Token

存环境变量，启动时读入内存。**不落库、不写日志**。

比较时用**常量时间比较**防时序攻击：

```go
func secureCompare(a, b string) bool {
    return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
```

## 2. 鉴权流程

```
Authorization: Bearer sk-xxxxxxxx
        ↓
1. 提取 Bearer 后的字符串
        ↓
2. SHA-256 哈希
        ↓
3. 查 tokens 表（WHERE key_hash = ? AND status = 1）
        ↓ 未找到 → 401
        ↓
4. 检查 expires_at（NULL 或 > now）
        ↓ 已过期 → 401
        ↓
5. 查关联的 user（JOIN 一次完成）
        ↓ user.status != 1 → 401
        ↓
6. 把 user/token/group 放进 RequestContext
```

**SQL**：

```sql
SELECT
  t.id AS token_id,
  t.user_id,
  t.expires_at,
  u.name AS user_name,
  u.group_name,
  u.status AS user_status
FROM tokens t
JOIN users u ON u.id = t.user_id
WHERE t.key_hash = $1 AND t.status = 1
LIMIT 1;
```

命中 `idx_tokens_lookup`，< 1ms。

**优化：Token 缓存**

如果鉴权成为瓶颈（每秒数千请求），可以加一层内存缓存：

```go
type tokenCache struct {
    mu    sync.RWMutex
    items map[string]*CachedToken  // key_hash → token info
    ttl   time.Duration
}
```

**但本期不需要**——DB 查询 < 1ms，PG 单机能撑数千 QPS。

## 3. 限流

### 3.1 三个维度

| 维度 | 默认 | 存储 | 说明 |
|---|---|---|---|
| Token | 100 次/分 | Redis | 每个 API Key 独立计数 |
| 模型 | 可配置 | Redis | 按 `token + model` 组合计数 |
| IP | 20 次/分 | Redis | 仅对**未认证**请求生效 |

**为什么 IP 限流只对未认证请求**

已认证请求已经有 Token 限流，再加 IP 限流会误伤（同一 NAT 后的多个用户共享 IP）。

### 3.2 固定窗口实现

```go
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error) {
    // 窗口对齐到整分钟/整秒
    now := time.Now().UnixNano()
    windowNs := int64(window)
    bucket := now / windowNs

    redisKey := fmt.Sprintf("rate:%s:%d", key, bucket)

    // INCR + EXPIRE
    count, err := l.redis.Incr(ctx, redisKey).Result()
    if err != nil {
        return true, 0, err  // Redis 故障时放行
    }

    if count == 1 {
        l.redis.Expire(ctx, redisKey, window)
    }

    remaining := limit - int(count)
    if remaining < 0 {
        remaining = 0
    }
    return count <= int64(limit), remaining, nil
}
```

**固定窗口的问题**：边界效应。如果限制是 100/分钟，在 00:59 打 100 个，在 01:00 再打 100 个，两个窗口内共 200 个，但都合法。

**更精确的方案**：滑动窗口（用 Redis 的有序集合）。但复杂度高，本期不需要。

### 3.3 Redis 故障时的降级

```go
if err != nil {
    // Redis 不可用 → 降级到进程内限流
    return l.localAllow(key, limit, window)
}
```

进程内限流用简单的计数器 + 定时清理：

```go
type localLimiter struct {
    mu      sync.Mutex
    buckets map[string]*localBucket
}

type localBucket struct {
    count   int
    resetAt time.Time
}
```

**权衡**：降级后多实例无法共享计数（但本期是单实例，无影响）。

**绝不因为 Redis 故障而拒绝所有请求**——可用性优先。

## 4. 请求体限制

| 限制 | 值 | 实现 |
|---|---|---|
| 总大小 | 10MB | `http.MaxBytesReader` |
| `messages` 长度 | 10000 | 解析后检查 |
| `tools` 长度 | 128 | 解析后检查 |
| 单条 message content | 1MB | 解析后检查 |

```go
func ParseRequest(w http.ResponseWriter, r *http.Request) (*dto.ChatRequest, error) {
    // 1. 限制总大小
    r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)

    // 2. 解析
    var req dto.ChatRequest
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        if errors.As(err, &maxBytesError) {
            return nil, ErrBodyTooLarge
        }
        return nil, ErrInvalidJSON
    }

    // 3. 字段边界
    if len(req.Messages) > 10000 {
        return nil, ErrTooManyMessages
    }
    if len(req.Tools) > 128 {
        return nil, ErrTooManyTools
    }

    return &req, nil
}
```

**为什么要限制**

- 无限制的请求体会耗尽内存
- 超大的 `messages` 会让 token 估算变慢
- 恶意的超长 `tools` schema 可能触发上游拒绝

## 5. 敏感信息脱敏

### 5.1 日志脱敏

所有日志在写入前经过脱敏：

```go
var (
    keyPattern     = regexp.MustCompile(`(sk-|key-)[A-Za-z0-9_-]{16,}`)
    bearerPattern  = regexp.MustCompile(`(Bearer\s+)[A-Za-z0-9_-]{16,}`)
    urlQueryPattern = regexp.MustCompile(`\?[^\s"']+`)
)

func Sanitize(s string) string {
    s = keyPattern.ReplaceAllString(s, "[REDACTED]")
    s = bearerPattern.ReplaceAllString(s, "$1[REDACTED]")
    s = urlQueryPattern.ReplaceAllString(s, "?[REDACTED]")
    return s
}
```

**使用位置**：

- 错误日志
- `usage_logs.upstream_error`
- 通知内容
- 审计日志

### 5.2 错误响应脱敏

不要把上游的内部错误直接透传：

| 上游状态 | 处理 |
|---|---|
| 4xx | 透传上游 `error.message`（通常是客户端的问题） |
| 5xx | 用网关自己的消息，不透传（可能含上游内部信息） |

```go
func buildErrorResponse(err *GatewayError, protocol string) any {
    if err.Status >= 500 {
        return map[string]any{
            "error": map[string]any{
                "message": "The upstream service is temporarily unavailable. Please retry later.",
                "type":    "server_error",
                "code":    "upstream_error",
            },
        }
    }
    // 4xx 透传上游消息
    // ...
}
```

**例外**：如果上游 5xx 的错误消息明确是客户端问题（如"prompt too long"），可以透传。但这需要白名单判断，本期不做。

## 6. 数据库安全

### 6.1 连接

- 用 TLS 连接 PG（`sslmode=require`）
- 用最小权限账号（只有 `SELECT/INSERT/UPDATE/DELETE`，无 `DROP`）
- 连接池大小：`MaxOpenConns = 25`，`MaxIdleConns = 10`

```go
dsn := "postgres://user:pass@host:5432/weirgate?sslmode=require&pool_max_conns=25"
```

### 6.2 SQL 注入

- **所有查询用参数化**（`$1`, `$2`），不拼接用户输入
- 唯一需要动态拼接的是 `GROUP BY` 字段，用**白名单校验**

```go
var validGroupBy = map[string]bool{"model": true, "channel": true, "user": true, "protocol": true}

if !validGroupBy[groupBy] {
    return nil, ErrInvalidGroupBy
}
```

### 6.3 权限分离（可选）

如果团队规模扩大，可以拆分：

| 角色 | 权限 |
|---|---|
| `weirgate_app` | 业务表读写 |
| `weirgate_migrate` | DDL（只在迁移时用） |
| `weirgate_readonly` | 只读（用于报表） |

本期单角色足够。

## 7. Redis 安全

- 密码认证（`requirepass`）
- 绑定内网地址（`bind 127.0.0.1` 或内网 IP）
- 禁用危险命令（`rename-command FLUSHALL ""`、`rename-command CONFIG ""`）
- 用非默认端口

**注意**：Redis 里存的数据（限流计数、熔断状态）不是敏感数据，但也不能让外部访问。

## 8. HTTP 安全

| 措施 | 实现 |
|---|---|
| TLS | 由反向代理（nginx/Caddy）终止 |
| HSTS | 反向代理配置 |
| 请求体大小限制 | `http.MaxBytesReader` |
| 超时 | 见 [06-streaming.md](06-streaming.md#9-超时控制) |
| 不暴露内部头 | 移除 `X-Powered-By` 等 |

**本期不做**：

- CORS（网关主要被服务端调用，不是浏览器）
- CSRF（无 Cookie 认证）
- 速率限制之外的 WAF

## 9. 依赖安全

| 措施 | 实现 |
|---|---|
| 依赖扫描 | `govulncheck` 在 CI 中跑 |
| 锁定版本 | `go.sum` 提交 |
| 最小依赖 | `protocol` module 只允许 4 个依赖 |
| 定期更新 | 每月检查一次 `go list -m -u all` |

```bash
# CI 里跑
go install golang.org/x/vuln/cmd/govulncheck@latest
govulncheck ./...
```

## 10. 安全检查清单

上线前逐项确认：

- [ ] `WEIRGATE_ENCRYPTION_KEY` 是随机生成的 32 字节，不是硬编码
- [ ] `WEIRGATE_ADMIN_TOKEN` 长度 ≥ 32，随机生成
- [ ] 渠道 API Key 在 DB 里是加密的（`SELECT api_key_enc FROM channels LIMIT 1` 确认不是明文）
- [ ] 用户 Token 在 DB 里是哈希（`SELECT key_hash FROM tokens LIMIT 1` 确认不是 `sk-` 开头）
- [ ] 日志里搜不到 `sk-` 开头的字符串
- [ ] PG 连接用 TLS
- [ ] Redis 有密码且不对外暴露
- [ ] 反向代理终止 TLS，HTTP 端口不对外
- [ ] `govulncheck` 无高危漏洞
- [ ] 限流在 Redis 故障时降级而非拒绝
- [ ] 错误响应不透传上游 5xx 的内部消息

## 11. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 渠道 Key 明文存 DB | 拖库即泄露 | AES-GCM 加密 |
| 用户 Token 明文存 DB | 同上 | 只存 SHA-256 |
| 用 bcrypt 存 API Key | 鉴权延迟几十毫秒 | SHA-256 |
| 管理 Token 用 `==` 比较 | 时序攻击 | `subtle.ConstantTimeCompare` |
| 日志打印完整请求头 | 泄露 Authorization | 脱敏函数 |
| 5xx 错误透传上游消息 | 泄露上游内部信息 | 网关自己的消息 |
| Redis 故障时拒绝所有请求 | 服务不可用 | 降级到本地限流 |
| 动态拼接 `GROUP BY` | SQL 注入 | 白名单 |
| 请求体无大小限制 | 内存耗尽 | `MaxBytesReader` |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
