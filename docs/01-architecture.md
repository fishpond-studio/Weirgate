# 01 · 架构总览

## 1. 系统定位

Weirgate 是**单进程、单实例**的 AI 网关：

- 对外暴露 OpenAI 兼容协议（chat completions + Responses + embeddings）与 Anthropic Claude 协议（含流式）
- 对内把请求路由到 OpenAI 兼容 / Claude / Gemini 三类上游
- 在入口协议与上游协议之间做**完整互转**（以 canon 为中间表示）
- 按渠道执行用户可配置的**规则引擎**（时段、用量、并发、上下文、冷却、拒绝）
- 记录每次请求的用量，提供聚合查询、React 管理面板与 IM 推送

它**不做**：计费/额度、多副本集群、插件系统、多数据库方言、本地注册与密码登录。

## 2. 分层结构

```
weirgate/
├── cmd/
│   └── weirgate/             main 入口
├── internal/
│   ├── auth/                 OIDC 登录、会话、Token 鉴权
│   │   ├── oidc.go           授权码 + PKCE、ID Token 校验
│   │   ├── session.go        Redis 会话
│   │   └── token.go          sk- token 校验
│   ├── config/               环境变量 + 数据库配置快照
│   ├── httpapi/              HTTP 路由与中间件
│   │   ├── router.go
│   │   ├── middleware/       AccessLog / Auth / CSRF / RateLimit
│   │   └── handler/          ai.go / channel.go / rule.go / token.go / usage.go / user.go / auth.go / notify.go / audit.go
│   ├── webdist/              go:embed 的前端构建产物（make web 复制进 assets/）
│   ├── relay/                请求编排（核心流程）
│   │   ├── relay.go
│   │   ├── attempt.go        单次尝试
│   │   ├── retry.go          重试决策
│   │   └── passthrough.go    同协议透传路径
│   ├── channel/              渠道管理
│   │   ├── model.go          数据模型
│   │   ├── cache.go          进程内缓存（渠道 + 规则）
│   │   ├── select.go         调度算法
│   │   └── health.go         健康检查
│   ├── rules/                规则引擎
│   │   ├── engine.go         准入过滤 + 结果上报
│   │   ├── time_window.go
│   │   ├── usage_percent.go
│   │   ├── concurrency.go
│   │   ├── context_limit.go
│   │   ├── cooldown.go
│   │   ├── reject.go
│   │   └── usage_provider.go
│   ├── usage/                用量统计
│   │   ├── types.go          Record / 查询 DTO / 存储接口
│   │   ├── recorder.go       异步批量写入 + 落盘兜底 + 启动恢复
│   │   ├── relay_recorder.go relay.UsageRecorder 适配
│   │   ├── aggregate.go      每小时预聚合（两小时回看）
│   │   ├── provider.go       usage_percent 快照（60s 刷新）
│   │   ├── health.go         渠道健康快照（成功率 + 冷却状态）
│   │   └── partition.go      月度分区创建/清理
│   ├── notify/               通知推送
│   │   ├── notifier.go
│   │   ├── dispatcher.go
│   │   ├── telegram.go
│   │   ├── feishu.go
│   │   ├── wecom.go
│   │   └── slack.go
│   └── store/                数据访问层（含用量查询/聚合/分区 SQL 原语）
│       ├── postgres/
│       └── redis/
├── protocol/                 **独立 Go module**：DTO、canon、协议转换、流事件
│   ├── go.mod
│   ├── dto/
│   │   ├── openai.go
│   │   ├── claude.go
│   │   └── gemini.go
│   ├── canon/
│   │   ├── request.go
│   │   ├── response.go
│   │   └── stream.go
│   └── convert/
│       ├── openai_to_canon.go
│       ├── canon_to_openai.go
│       ├── claude_to_canon.go
│       ├── canon_to_claude.go
│       ├── gemini_to_canon.go
│       └── canon_to_gemini.go
├── web/                      React 管理面板（独立 npm 项目，构建产物嵌入 Go 二进制）
├── migrations/               SQL 迁移文件
└── deploy/                   Dockerfile、compose、脚本
```

### 为什么 `protocol/` 是独立 module

- 协议转换可以**单独测试**，不需要起 DB/Redis
- 三套协议的 DTO、canon、转换方向可以独立演进
- 黄金用例（固定输入 → 固定输出快照）只依赖这个 module
- 构建隔离：改协议代码不触发整个网关重编译

`protocol/go.mod` 运行时只允许依赖：`google/uuid`、`samber/lo`、`tidwall/gjson`、`tidwall/sjson`；测试可额外使用 `stretchr/testify`。**不允许**依赖主模块或任何 DB/HTTP 框架。

### 为什么 canon 是核心

跨协议互转不能写成 N×N 个转换函数。所有入口协议先转成 canon，再从 canon 转成上游协议：

```
OpenAI 入口 ─┐                     ┌─→ OpenAI 上游
Claude 入口 ─┼─→ canon ────────────┼─→ Claude 上游
             ┘                     └─→ Gemini 上游
```

新增协议只需要实现「→ canon」和「canon →」两个方向，转换方向数量从 N×N 降到 2N。

## 3. 依赖方向

```
cmd → httpapi → relay → channel / rules / usage / notify → store → postgres / redis
                   ↓
               protocol（独立 module，无反向依赖）

httpapi → auth → store
httpapi → config
```

**规则**：

- `protocol/` 不 import 主模块任何包
- `store/` 不 import `relay/`、`channel/`、`rules/`（只提供数据访问原语）；
  `store/postgres` 的用量查询方法实现 `usage` 包定义的接口，因此允许 import `usage` 的纯 DTO 类型（`usage` 不反向 import `store`，无循环）
- `channel/` 不 import `relay/`（避免循环）
- `rules/` 不 import `relay/`；它只接收渠道与请求摘要，返回准入结论
- `relay/` 可以 import `channel/`、`rules/`；不 import `usage/`——relay 只依赖自身的
  `UsageRecorder` 接口，由 `usage` 包提供适配器并在 main 装配（`usage` → `relay` 单向）
- `auth/` 不被 `relay/` import（请求进入 relay 前已完成鉴权）

违反依赖方向会导致循环 import，构建失败。评审时必须检查。

## 4. 一次请求的生命周期

以 `POST /v1/chat/completions` 为例：

```
┌─ HTTP 层 ────────────────────────────────────────────┐
│ 1. Recovery         panic 捕获，返回 500              │
│ 2. RequestID        生成/透传 X-Request-Id            │
│ 3. AccessLog        记录方法、路径、耗时、状态         │
│ 4. Auth             按路径分流：                       │
│                     /v1/*  → Bearer sk- token         │
│                     /api/* → OIDC 会话 Cookie          │
│ 5. CSRF             仅 /api/* 的写操作校验 Origin/Token │
│ 6. RateLimit        Redis INCR，超限 429              │
└──────────────────────────────────────────────────────┘
                        ↓
┌─ relay 层 ───────────────────────────────────────────┐
│ 7. ParseRequest     按入口协议解析 + 字段边界校验      │
│ 8. ResolveModel     模型名归一化，查 abilities 候选     │
│ 9. SelectChannel    (model) → 按优先级分档的候选列表    │
│                                                       │
│ ┌─ 重试循环 (最多 MaxRetries 次) ───────────────────┐ │
│ │ 10. PickChannel   优先级降级 + 加权随机            │ │
│ │ 11. RuleCheck     规则引擎准入过滤                 │ │
│ │     ├─ 跳过 → 尝试同档下一个渠道                    │ │
│ │     └─ 拒绝 → 返回规则指定的错误                    │ │
│ │ 12. ConvertRequest 入口协议 → canon → 上游协议      │ │
│ │     （同协议且无需映射时走透传快路径）              │ │
│ │ 13. DoRequest     发 HTTP（带 context 超时）         │ │
│ │ 14. DoResponse                                     │ │
│ │      ├─ 非流式：上游 → canon → 入口协议             │ │
│ │      └─ 流式：上游 SSE → canon 事件 → 入口 SSE      │ │
│ │ 15. 判定是否重试 + 上报规则引擎结果                 │ │
│ └───────────────────────────────────────────────────┘ │
└──────────────────────────────────────────────────────┘
                        ↓
┌─ 收尾 ───────────────────────────────────────────────┐
│ 16. ReleaseRule    释放并发计数等规则占用              │
│ 17. RecordUsage    组装 UsageRecord → 异步 channel    │
│ 18. Return         写响应给客户端                      │
└──────────────────────────────────────────────────────┘
```

### 关键状态对象

不使用 new-api 那种 1273 行的 `RelayInfo` 上帝对象。拆成三个：

```go
// RequestContext —— 不可变输入，一次请求内只读
type RequestContext struct {
    RequestID     string
    EntryProtocol Protocol        // OpenAI | Claude
    Capability    Capability      // Chat | Embedding
    RawBody       []byte
    Parsed        any             // *dto.ChatRequest | *dto.EmbeddingRequest | *dto.ClaudeRequest
    Model         string          // 归一化后的对外模型名
    IsStream      bool
    User          *User           // 仅管理端 / 用量归属
    Token         *Token          // AI 接口调用者
    Role          Role            // user | admin
    StartedAt     time.Time
    ClientIP      string
}

// AttemptState —— 每次重试独立，重试时重建
type AttemptState struct {
    Index          int             // 第几次尝试（0 起）
    Channel        *Channel
    Priority       int64           // 本次选中的优先级档位
    UpstreamModel  string          // model_mapping 后的实际模型名
    UpstreamURL    string
    StartedAt      time.Time
    RuleLeases     []RuleLease     // 需要在收尾时释放的规则占用（如并发计数）
    Err            *GatewayError   // 本次失败的错
}

// UsageRecord —— 只读产出，请求结束时落库
type UsageRecord struct {
    RequestID        string
    UserID           int64
    TokenID          int64
    ChannelID        int64
    EntryProtocol    string        // openai | anthropic
    Kind             string        // chat | embeddings
    Model            string        // 对外模型名
    UpstreamModel    string        // 映射后的上游模型名
    IsStream         bool
    PromptTokens     int
    CompletionTokens int
    StatusCode       int
    ErrorCode        string
    EndReason        string        // done | error | incomplete | client_gone
    LatencyMs        int
    FirstTokenMs     int
    RetryCount       int
    UpstreamError    string        // 脱敏后的摘要
    CreatedAt        time.Time
}
```

**为什么这样拆**：

| 对象 | 生命周期 | 可变性 |
|---|---|---|
| `RequestContext` | 整个请求 | 只读（构造后不变） |
| `AttemptState` | 单次尝试 | 每次重试重建，不累积 |
| `UsageRecord` | 请求结束 | 只写一次 |

重试时不需要"清理"状态——直接新建一个 `AttemptState` 即可，不会残留上次的错误、渠道信息或规则占用。`RuleLeases` 在每次尝试结束时释放，避免并发计数泄漏。

## 5. 并发模型

### 请求处理

- 每个 HTTP 请求一个 goroutine（Go net/http 默认）
- 单实例预期并发 1000–3000，取决于上游响应时间
- **不用 worker pool 限制并发**——限流在 Redis 层做；渠道级并发由规则引擎控制

### 后台任务

| 任务 | 频率 | 实现 |
|---|---|---|
| 渠道 + 规则缓存重建 | 30s | `time.Ticker` + 单独 goroutine |
| 渠道健康快照 | 60s | `usage.HealthSnapshot`，读最近窗口 usage_logs 成功率 + 冷却状态；只供展示，不参与路由 |
| 用量批量写入 | 每 100 条 或 500ms | buffered channel + 单消费者 goroutine |
| 用量预聚合（hourly） | 每分钟 | `time.Ticker` |
| `usage_percent` 统计刷新 | 60s | 聚合查询后写入进程内快照 |
| IM 定时汇总 | 每小时/每天 | `time.Ticker` |
| 分区创建/清理 | 每天 | `time.Ticker` |
| OIDC JWKS 刷新 | 1h（并可失败重试） | 后台 goroutine |

**统一生命周期管理**：

```go
// cmd/weirgate/main.go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

var wg sync.WaitGroup
wg.Add(1)
go func() {
    defer wg.Done()
    channel.RunCacheSync(ctx)   // ctx 取消时退出
}()

// ... 所有后台任务都接受 ctx，收到取消信号后退出

// 优雅关闭
wg.Wait()
```

### 锁的层级

只有两类共享状态：

```go
// 渠道 + 规则缓存
var channelCache atomic.Pointer[ChannelCache]  // 读无锁，写原子替换

// 配置快照
var settings atomic.Pointer[Settings]

// 用量缓冲（channel 本身线程安全，不需要锁）
usageCh chan UsageRecord
```

**不用 `sync.RWMutex` 保护缓存**——用 `atomic.Pointer` 做整体替换，读路径零锁开销。

```go
type ChannelCache struct {
    // model → 按优先级降序排列的渠道 ID
    byModel map[string][]int64
    // channel ID → 渠道完整信息（含规则、解密后的 API Key）
    byID map[int64]*Channel
    // 缓存构建时间
    builtAt time.Time
}

var current atomic.Pointer[ChannelCache]

func Get() *ChannelCache { return current.Load() }

func rebuild(ctx context.Context) {
    c := loadFromDB()
    current.Store(c)   // 原子替换，读者要么看到旧的要么看到新的
}
```

## 6. 错误处理原则

### 三层错误

```go
// 1. 网关内部错误 —— 不暴露给客户端
type GatewayError struct {
    Code      string   // 稳定错误码，如 "channel_unavailable"
    Status    int      // 返回给客户端的 HTTP 状态
    Message   string   // 客户端可见的消息
    Upstream  any      // 上游原始错误体（透传用，可能为 nil）
    Retryable bool     // 是否可重试
    Cause     error    // 内部原因，只进日志
}
```

| 层 | 处理方式 |
|---|---|
| 上游原始错误 | 存入 `Upstream`，按入口协议格式转换后返回 |
| `GatewayError` | 统一构造，`Retryable` 决定是否重试 |
| 内部 `error` | 只进日志，不暴露 |

### 错误码约定

| Code | Status | Retryable | 场景 |
|---|---|---|---|
| `invalid_request` | 400 | ❌ | 请求体格式错、必填字段缺失 |
| `unauthorized` | 401 | ❌ | Token 无效/过期、会话失效 |
| `forbidden` | 403 | ❌ | 无权限操作该渠道/规则 |
| `model_not_found` | 404 | ❌ | 无渠道提供该模型 |
| `rate_limited` | 429 | ❌ | 超过限流 |
| `context_limit_exceeded` | 400 | ❌ | 预估上下文超过渠道规则上限 |
| `rule_rejected` | 可配置 | ❌ | 渠道的 `reject` 规则生效 |
| `conversion_error` | 500 | ❌ | 入口协议与上游协议无法转换 |
| `channel_unavailable` | 503 | ✅ | 所有渠道失败 |
| `upstream_error` | 502 | ✅ | 上游 5xx/网络错 |
| `upstream_timeout` | 504 | ✅ | 上游超时 |
| `stream_interrupted` | — | ❌ | 已开始输出后中断（无法重试） |

**关键**：一旦开始向客户端输出流，`Retryable` 必须为 `false`。重试会导致客户端收到重复内容。

## 7. 与 new-api 的架构差异

| 维度 | new-api | Weirgate |
|---|---|---|
| 上下文对象 | `RelayInfo`（1273 行，上帝对象） | 拆成 `RequestContext` / `AttemptState` / `UsageRecord` |
| 适配器 | 14 方法巨型接口 | `ChatAdaptor` + `EmbeddingAdaptor` 小接口组合 |
| 协议转换 | 多套独立转换 | canon 中间表示，2N 个转换方向 |
| 缓存锁 | `sync.RWMutex` | `atomic.Pointer` 整体替换 |
| 配置更新 | 逐条 `updateOptionMap`（有中间态） | 快照 + 原子替换 |
| 数据库 | SQLite / MySQL / PostgreSQL 三方言 | 只支持 PostgreSQL |
| 计费 | 预扣/结算/退款 | 不做（只记用量） |
| 插件 | JS 沙箱 | 不做 |
| 部署 | 支持多副本 | 单实例（结构上预留扩展点） |
| 用户体系 | 本地注册/密码 | OIDC/OAuth2 托管身份 |

## 8. 模块边界与职责

| 包 | 职责 | 不做什么 |
|---|---|---|
| `httpapi` | 路由、中间件、请求/响应编解码 | 不直接访问 DB |
| `auth` | OIDC 登录、会话、Token 校验 | 不做业务权限判断（由 handler 做） |
| `relay` | 编排流程、重试决策、协议选择 | 不关心具体协议字段 |
| `channel` | 渠道数据、缓存、调度算法、健康状态 | 不发起业务 HTTP 请求 |
| `rules` | 规则准入、状态上报、冷却/并发状态 | 不写 usage_logs |
| `usage` | 用量记录与查询 | 不参与请求决策 |
| `notify` | 消息推送 | 不查询业务数据（由调用方传入） |
| `store` | SQL/Redis 原语 | 不含业务逻辑 |
| `protocol` | DTO、canon、协议转换、流事件 | 不做 HTTP、不访问 DB |

**判断标准**：如果一个函数既查 DB 又发 HTTP，说明职责放错了地方。

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版） |
| 2026-11-05 | 收敛为「会议版范围 + 工程版规范」：加入 auth / rules / 前端模块，调度改二元组，protocol 改为 canon 互转 |
| 2026-11-18 | M5 落地：更新 usage 包文件清单与依赖方向（usage→relay 适配器、store 实现 usage 接口）；渠道健康改为 usage 包的展示型快照 |
| 2026-11-25 | M6 选型：前端由 Vue3 改为 React 19 + shadcn/ui；webdist 嵌入位置修正为 `internal/webdist/assets/`（与代码一致） |
