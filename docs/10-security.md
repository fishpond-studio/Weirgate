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
    return c.aead.Seal(nonce, nonce, []byte(plaintext), nil), nil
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

**为什么用 GCM 而不是 CBC**：GCM 是 AEAD，自带完整性校验；CBC 需要额外 HMAC，且容易用错（padding oracle）。

**密钥轮换**：

1. 用旧密钥启动，导出所有解密后的 key（临时明文，只在内网）
2. 用新密钥加密写回
3. 更换 `WEIRGATE_ENCRYPTION_KEY` 并重启

本期建议密钥一旦设置就不轮换；如果必须轮换，写一次性迁移工具，不要在线双密钥。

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

**为什么 SHA-256 而不是 bcrypt/argon2**：

- Token 是 256 位随机数，熵足够高，不存在字典攻击
- bcrypt 每次验证几十毫秒，会成为鉴权热路径瓶颈
- SHA-256 验证是微秒级

**对比**：密码（用户输入的低熵字符串）必须用 bcrypt/argon2；API Key（高熵随机串）用 SHA-256 即可。本项目不存密码。

### 1.3 会话密钥与 OIDC 密钥

- `WEIRGATE_SESSION_SECRET`：32 字节，用于 HMAC 会话 ID（Cookie 里放随机 ID，Redis 键用 HMAC 后的值，避免 Redis 里出现可直接用于伪造的原始 ID）
- `WEIRGATE_OIDC_CLIENT_SECRET`：只用于令牌交换，**不落库、不写日志**
- `WEIRGATE_ENCRYPTION_KEY`：渠道 Key 加解密

三者都只走环境变量，不存 DB。

### 1.4 自定义额度凭据

`channels.quota_key_enc BYTEA` 使用与渠道 API Key 相同的 AES-256-GCM 密钥加密，独立额度 Key 不进入 `quota_config` JSONB。渠道列表仅返回 `quota_key_configured: bool`；创建、更新、列表和额度快照响应均不回显明文。更新时留空保留旧凭据，切换为无鉴权/渠道 Key 或关闭自定义查询时清除密文。

查询时只解密实际需要的凭据：内置查询或 `channel_key` 解密渠道 API Key，`custom_key` 解密独立额度 Key，`none` 且无代理时不要求解密服务。解密后的字节切片立即清空；代理 URL 同样只在本次查询期间解密。

脚本模式仅向 Admin 开放，使用 Goja 隔离运行时，不暴露 `fetch`、`require`、文件系统、进程或网络 API；HTTP 请求仍由 Go 按 GET/POST、Header 黑名单、响应大小与重定向规则执行。`{{apiKey}}` / `{{quotaKey}}` 替换前做 JavaScript 字符串转义，鉴权来源必须与变量匹配；脚本错误与上游错误均不返回脚本内容、URL、请求头或凭据。脚本与提取器共享 5 秒中断预算，函数调用栈上限 256 层，HTTP 超时可配置且总体不超过 15 秒；Goja→Go 边界的 getter/导出异常（包括不可捕获的中断与栈溢出）会被转换为受控失败，不会导致后台刷新 goroutine panic。Goja 没有提供进程内堆内存硬上限，因此脚本模式仅面向可信 Admin；部署侧应通过容器/服务内存限制隔离单个脚本可能造成的内存峰值。官方套餐模板默认把渠道 Key 发往对应官方额度域名，不使用 OAuth/Cookie；模板仍是 Admin 可编辑脚本，不构成域名白名单。该隔离用于限制管理员误配置，不替代部署侧出站网络管控。

## 2. 身份认证

### 2.1 OIDC 授权码流程

```
GET /api/auth/login
  1. 生成 state（随机 32B）、nonce（随机 32B）、PKCE code_verifier + challenge
  2. 把 state/verifier 存 Redis，TTL 10 分钟
  3. 302 到 IdP authorization_endpoint
       response_type=code
       client_id=...
       redirect_uri=...
       scope=openid profile email
       state=...
       nonce=...
       code_challenge=...&code_challenge_method=S256

GET /api/auth/callback?code=...&state=...
  4. 校验 state 存在且未使用（一次性删除）
  5. POST token_endpoint 换 ID Token（带 code_verifier）
  6. 校验 ID Token：
       - 签名（JWKS，RS256/ES256）
       - iss == 配置的 issuer
       - aud 包含 client_id
       - exp / iat（允许 60s 时钟偏移）
       - nonce == 登录时生成的值  7. 按 (issuer, subject) upsert users
  8. 生成新会话 ID（防会话固定），写 Redis，设置 Cookie
  9. 302 到站内 redirect
```

**安全要点**：

- **PKCE 必须启用**（即使机密客户端）
- `state` 一次性使用，防 CSRF 式登录劫持
- `nonce` 防 ID Token 重放
- **不存储 IdP 的 access_token / refresh_token**——网关只需要身份，不需要代表用户访问其他资源
- 回调失败只返回通用错误页，不回显 IdP 的原始错误（可能含敏感信息）
- `redirect` 参数只允许站内相对路径（以 `/` 开头且不以 `//` 开头），防开放重定向

### 2.2 Bootstrap admin

- `WEIRGATE_BOOTSTRAP_ADMIN_EMAIL` 指定邮箱
- 首次登录时要求 `email_verified=true` 且 `lower(email)` 完全匹配
- 匹配后创建账号并置 `role=1`
- 之后由 admin 在面板中提升其他用户
- **系统至少保留一个 admin**：不能降级/禁用最后一个 admin

**风险**：如果 IdP 允许用户自行修改未验证邮箱，bootstrap 可能被冒用。部署时确保 IdP 的 email 可信，并优先使用受控 IdP。

### 2.3 会话

- 会话 ID：32 字节随机数，Cookie 值
- Redis 键：`sess:{hmac_sha256(session_id)}`，TTL 滑动续期
- Cookie：`HttpOnly; Secure; SameSite=Lax; Path=/`（本地 http 开发时关闭 Secure）
- 登录成功、角色变更时**重新生成会话 ID**（会话固定防护）

```json
{
  "user_id": 1,
  "role": "admin",
  "created_at": "2026-11-05T00:00:00Z",
  "last_seen_at": "2026-11-05T01:00:00Z"
}
```

**退出登录**：删除 Redis 键 + 清除 Cookie。

**Redis 故障时**：会话无法校验，管理接口返回 401/503；**AI 流量不受影响**（Bearer token 走 DB）。

### 2.4 API Token 鉴权

```
Authorization: Bearer sk-xxxxxxxx
        ↓
1. 提取 Bearer 后的字符串
        ↓
2. SHA-256 哈希
        ↓
3. 查 tokens 表（WHERE key_hash = $1 AND status = 1）
        ↓ 未找到 → 401
        ↓
4. 检查 expires_at（NULL 或 > now）
        ↓ 已过期 → 401
        ↓
5. JOIN users，检查 users.status = 1
        ↓ 禁用 → 401
        ↓
6. 把 user/token/role 放进 RequestContext
```

```sql
SELECT
  t.id AS token_id,
  t.user_id,
  t.expires_at,
  u.name AS user_name,
  u.role,
  u.status AS user_status
FROM tokens t
JOIN users u ON u.id = t.user_id
WHERE t.key_hash = $1 AND t.status = 1
LIMIT 1;
```

命中 `idx_tokens_lookup`，< 1ms。**本期不需要 token 内存缓存**——PG 单机能撑数千 QPS。

### 2.5 角色与权限

| 操作 | user | admin |
|---|---|---|
| 调用 `/v1/*` | ✅（自己的 token） | ✅ |
| 添加渠道 | ✅ | ✅ |
| 修改/删除渠道 | 仅自己的 | 全部 |
| 增删改渠道规则 | 仅自己的渠道 | 全部 |
| 创建/删除自己的 token | ✅ | ✅ |
| 查看自己的用量 | ✅ | ✅ |
| 查看全量用量 | ❌ | ✅ |
| 用户管理 | ❌ | ✅ |
| 系统配置 | ❌ | ✅ |
| 通知配置 | ❌ | ✅ |
| 审计日志 | ❌ | ✅ |

**权限判断在 handler 层**：`canEditChannel(user, ch)`，`scopeUserID(user)`。不要依赖前端隐藏按钮。

## 3. 限流

### 3.1 维度

| 维度 | 默认 | 存储 | 说明 |
|---|---|---|---|
| Token | 100 次/分 | Redis | 每个 API Key 独立计数 |
| 模型 | 可配置 | Redis | 按 `token + model` 组合计数 |
| 管理会话 | 300 次/分 | Redis | 每个会话独立计数 |
| IP | 20 次/分 | Redis | 未认证请求；登录接口单独 10 次/分 |

**为什么 IP 限流只对未认证请求和登录接口**：已认证请求已有 Token/会话限流，再加 IP 限流会误伤同一 NAT 后的多个用户。

### 3.2 固定窗口实现

```go
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error) {
    now := time.Now().UnixNano()
    bucket := now / int64(window)
    redisKey := fmt.Sprintf("rate:%s:%d", key, bucket)

    count, err := l.redis.Incr(ctx, redisKey).Result()
    if err != nil {
        return true, 0, err   // Redis 故障时放行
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

固定窗口有边界效应（窗口交界处可能放行 2 倍流量），本期可接受；需要更精确时再换滑动窗口。

### 3.3 Redis 故障时的降级

```go
if err != nil {
    return l.localAllow(key, limit, window)
}
```

进程内限流用简单计数器 + 定时清理。**绝不因为 Redis 故障而拒绝所有请求**——可用性优先。

单实例部署下，本地计数与 Redis 计数等价；降级只影响跨重启的连续性。

## 4. 请求体限制

| 限制 | 值 | 实现 |
|---|---|---|
| 总大小 | 10MB | `http.MaxBytesReader` |
| `messages` 长度 | 10000 | 解析后检查 |
| `tools` 长度 | 128 | 解析后检查 |
| 单条 message content | 1MB | 解析后检查 |

```go
func ParseRequest(w http.ResponseWriter, r *http.Request) (*dto.ChatRequest, error) {
    r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)

    var req dto.ChatRequest
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        if errors.As(err, &maxBytesError) {
            return nil, ErrBodyTooLarge
        }
        return nil, ErrInvalidJSON
    }

    if len(req.Messages) > 10000 {
        return nil, ErrTooManyMessages
    }
    if len(req.Tools) > 128 {
        return nil, ErrTooManyTools
    }
    return &req, nil
}
```

**为什么必须限制**：无限制的请求体会耗尽内存；超大的 `messages` 会让 token 预估变慢；恶意的超长 `tools` schema 可能触发上游拒绝。

## 5. 敏感信息脱敏

### 5.1 日志脱敏

```go
var (
    keyPattern      = regexp.MustCompile(`(sk-|key-)[A-Za-z0-9_-]{16,}`)
    bearerPattern   = regexp.MustCompile(`(Bearer\s+)[A-Za-z0-9_-]{16,}`)
    urlQueryPattern = regexp.MustCompile(`\?[^\s"']+`)
    cookiePattern   = regexp.MustCompile(`(weirgate_session=)[^;]+`)
)

func Sanitize(s string) string {
    s = keyPattern.ReplaceAllString(s, "[REDACTED]")
    s = bearerPattern.ReplaceAllString(s, "$1[REDACTED]")
    s = urlQueryPattern.ReplaceAllString(s, "?[REDACTED]")
    s = cookiePattern.ReplaceAllString(s, "$1[REDACTED]")
    return s
}
```

**使用位置**：

- 错误日志
- `usage_logs.upstream_error`
- 通知内容
- `audit_logs` 的 `before` / `after`
- 访问日志（不记录 Authorization / Cookie 原文）

### 5.2 错误响应脱敏

| 上游状态 | 处理 |
|---|---|
| 4xx | 透传上游 `error.message`（通常是客户端的问题），先转成入口协议格式 |
| 5xx | 用网关自己的消息，不透传（可能含上游内部信息） |
| 上游错误体解析失败 | 通用 `upstream_error` |

**例外**：如果上游 5xx 的错误消息明确是客户端问题（如 "prompt too long"），可以透传，但需要白名单判断，本期不做。

### 5.3 审计脱敏

`audit_logs.before/after` 中的以下字段必须替换为 `"[REDACTED]"`：

- `api_key` / `api_key_enc`
- webhook URL 中的 query/token
- 任何以 `sk-` 开头的值

## 6. 数据库安全

### 6.1 连接

- 用 TLS 连接 PG（`sslmode=require`）
- 用最小权限账号（只有 `SELECT/INSERT/UPDATE/DELETE`，无 `DROP`；DDL 由迁移账号执行）
- 连接池：`MaxOpenConns = 25`，`MaxIdleConns = 10`

```go
dsn := "postgres://user:pass@host:5432/weirgate?sslmode=require&pool_max_conns=25"
```

### 6.2 SQL 注入

- **所有查询参数化**（`$1`, `$2`），不拼接用户输入
- 唯一需要动态拼接的是 `GROUP BY` / `ORDER BY` 字段，用**白名单映射**
- 表名/分区名只来自代码，不来自请求

```go
var validGroupBy = map[string]string{
    "model":          "model",
    "channel":        "channel_id",
    "user":           "user_id",
    "entry_protocol": "entry_protocol",
    "kind":           "kind",
}
```

### 6.3 权限分离（可选）

| 角色 | 权限 |
|---|---|
| `weirgate_app` | 业务表读写 |
| `weirgate_migrate` | DDL（只在迁移时用） |
| `weirgate_readonly` | 只读（用于报表） |

本期单角色 + 迁移账号足够。

## 7. Redis 安全

- 密码认证（`requirepass`）
- 绑定内网地址（`bind 127.0.0.1` 或内网 IP）
- 禁用危险命令（`rename-command FLUSHALL ""`、`rename-command CONFIG ""`）
- 用非默认端口
- Redis 里存会话、限流计数、冷却状态、并发计数——不能让外部访问

## 8. HTTP 安全

| 措施 | 实现 |
|---|---|
| TLS | 由反向代理（nginx/Caddy）终止 |
| HSTS | 反向代理配置 |
| 请求体大小限制 | `http.MaxBytesReader` |
| 安全响应头 | `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer` |
| CSP | `default-src 'self'; img-src 'self' data:; connect-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'` |
| CORS | **不开启**。前端与 API 同源，由网关静态托管 |
| CSRF | SameSite=Lax + Origin 校验 + 双提交 Token |
| 开放重定向 | `redirect` 只允许站内相对路径 |
| 上游额度探测 | 仅 admin；内置查询复用渠道密钥，自定义查询可复用渠道 Key 或独立加密 Key；复用代理；禁跟随重定向；10s 超时、响应体 ≤1 MiB；错误不回显上游响应体 |
| 自定义额度 URL | 仅 Admin 显式配置；允许内网/私有上游；URL 禁止 userinfo/fragment，凭据不得放 query；部署侧限制管理权限与网关出站网络 |
| 自定义请求头 | 最多 20 项，禁止覆盖鉴权、Cookie、Host、长度与连接管理头；名称/值长度与换行校验 |

**为什么不做 CORS**：管理面板和 API 同源部署；开放 CORS 会增加被第三方页面利用的风险。

## 9. 依赖安全

| 措施 | 实现 |
|---|---|
| 依赖扫描 | `govulncheck` 在 CI 中跑 |
| 锁定版本 | `go.sum` 提交 |
| 最小依赖 | `protocol` module 运行时只允许 4 个依赖（测试可加 testify） |
| 定期更新 | 每月检查一次 `go list -m -u all` |

```bash
go install golang.org/x/vuln/cmd/govulncheck@latest
govulncheck ./...
```

## 10. 安全检查清单

上线前逐项确认：

- [ ] `WEIRGATE_ENCRYPTION_KEY` / `WEIRGATE_SESSION_SECRET` 是随机生成的 32 字节，不是硬编码
- [ ] OIDC `client_secret` 只走环境变量，不在仓库/镜像/日志里
- [ ] 渠道 API Key 在 DB 里是加密的（`SELECT api_key_enc FROM channels LIMIT 1`）
- [ ] 自定义额度 Key 在 DB 里是加密的（`SELECT quota_key_enc FROM channels WHERE quota_key_enc IS NOT NULL LIMIT 1`），响应中只有 `quota_key_configured`
- [ ] 自定义额度 URL/Header/Body 未写入审计，错误响应未回显上游响应体
- [ ] 额度脚本仅由可信 Admin 配置，进程已设置容器/服务内存限制
- [ ] 用户 Token 在 DB 里是哈希（`SELECT key_hash FROM tokens LIMIT 1` 不是 `sk-` 开头）
- [ ] 日志里搜不到 `sk-`、`Bearer`、`weirgate_session`
- [ ] 会话 Cookie 是 `HttpOnly; Secure; SameSite=Lax`
- [ ] 写操作有 CSRF 校验
- [ ] `redirect` 参数不能跳出站外
- [ ] 至少保留一个 admin，且不能降级自己
- [ ] PG 连接用 TLS
- [ ] Redis 有密码且不对外暴露
- [ ] `/metrics` 只监听内网或由反向代理限制
- [ ] 反向代理终止 TLS，HTTP 端口不对外
- [ ] `govulncheck` 无高危漏洞
- [ ] 限流在 Redis 故障时降级而非拒绝
- [ ] 错误响应不透传上游 5xx 的内部消息
- [ ] 审计日志中的 `before/after` 已脱敏

## 11. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 渠道 Key 明文存 DB | 拖库即泄露 | AES-GCM 加密 |
| 用户 Token 明文存 DB | 同上 | 只存 SHA-256 |
| 用 bcrypt 存 API Key | 鉴权延迟几十毫秒 | SHA-256 |
| 静态 admin token | 无法审计到人、泄露即全权 | OIDC 会话 + 角色 |
| 会话 ID 登录后不轮换 | 会话固定攻击 | 登录成功重新生成 |
| 只靠 SameSite 防 CSRF | 旧浏览器/同站子域场景失效 | Origin 校验 + 双提交 Token |
| OIDC 不校验 nonce/state | 登录 CSRF / Token 重放 | 一次性 state + nonce |
| bootstrap 不校验 email_verified | 冒用未验证邮箱提权 | 强制 `email_verified=true` |
| 日志打印完整请求头 | 泄露 Authorization/Cookie | 脱敏函数 |
| 5xx 错误透传上游消息 | 泄露上游内部信息 | 网关自己的消息 |
| Redis 故障时拒绝所有请求 | 服务不可用 | 降级到本地限流 |
| 动态拼接 `GROUP BY` | SQL 注入 | 白名单映射 |
| 前端隐藏按钮当权限 | 直接调 API 越权 | handler 层强制校验 |
| `audit_logs` 记录明文 Key | 审计库成为泄露源 | 写入前脱敏 |
| 请求体无大小限制 | 内存耗尽 | `MaxBytesReader` |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：静态 ADMIN_TOKEN、无 OIDC） |
| 2026-11-05 | 收敛：OIDC/PKCE/state/nonce、Redis 会话、CSRF、角色权限、审计脱敏、开放重定向防护 |
| 2026-11-28 | 额度脚本补充 Goja 调用栈上限与 getter/导出异常收敛，避免脚本配置导致进程崩溃 |