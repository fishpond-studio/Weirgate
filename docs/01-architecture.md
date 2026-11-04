# 01 · 架构总览

## 1. 系统定位

Weirgate 是**单进程、单实例**的 AI 网关：

- 对外暴露 OpenAI 兼容协议与 Anthropic Claude 协议
- 对内把请求路由到多个上游渠道
- 记录每次请求的用量
- 定期把用量汇总推送到 IM

它**不做**：计费、多副本集群、插件系统、管理前端。

## 2. 分层结构

```
weirgate/
├── cmd/
│   └── weirgate/          main 入口
├── internal/
│   ├── config/            配置加载与热更新
│   ├── httpapi/           HTTP 路由与中间件
│   │   ├── router.go
│   │   ├── middleware/
│   │   └── handler/
│   ├── relay/             请求编排（核心流程）
│   │   ├── relay.go
│   │   ├── attempt.go     单次尝试
│   │   └── retry.go       重试决策
│   ├── channel/           渠道管理
│   │   ├── model.go       数据模型
│   │   ├── cache.go       进程内缓存
│   │   └── select.go      调度算法
│   ├── usage/             用量统计
│   │   ├── recorder.go    异步写入
│   │   ├── query.go       聚合查询
│   │   └── aggregator.go  预聚合任务
│   ├── notify/            通知推送
│   │   ├── notifier.go    接口定义
│   │   ├── telegram.go
│   │   ├── feishu.go
│   │   └── wecom.go
│   └── store/             数据访问层
│       ├── postgres/
│       └── redis/
├── protocol/              独立 Go module：协议 DTO 与转换
│   ├── dto/
│   │   ├── openai.go
│   │   └── claude.go
│   └── convert/
│       ├── openai_to_claude.go
│       └── claude_to_openai.go
├── migrations/            SQL 迁移文件
└── deploy/                Dockerfile、compose、脚本
```

### 为什么 `protocol/` 是独立 module

参照 new-api 的 `relaykit` 做法：

- 协议转换可以**单独测试**，不需要起 DB/Redis
- 可以被其他项目引用（例如客户端 SDK 复用 DTO）
- 构建隔离：改协议代码不会触发整个网关重编译

`protocol/go.mod` 只允许依赖：`google/uuid`、`samber/lo`、`tidwall/gjson`、`tidwall/sjson`。**不允许**依赖主模块或任何 DB/HTTP 框架。

## 3. 依赖方向

```
cmd → httpapi → relay → channel/usage/notify → store → postgres/redis
                ↓
            protocol（独立 module，无反向依赖）
```

**规则**：

- `protocol/` 不 import 主模块任何包
- `store/` 不 import `relay/`、`channel/`、`usage/`（只提供数据访问原语）
- `channel/` 不 import `relay/`（避免循环）
- `relay/` 可以 import `channel/`、`usage/`、`notify/`

违反依赖方向会导致循环 import，构建失败。评审时必须检查。

## 4. 一次请求的生命周期

以 `POST /v1/chat/completions` 为例：

```
┌─ HTTP 层 ────────────────────────────────────────────┐
│ 1. Recovery         panic 捕获，返回 500              │
│ 2. RequestID        生成/透传 X-Request-Id            │
│ 3. AccessLog        记录方法、路径、耗时、状态         │
│ 4. TokenAuth        解析 sk-xxx → SHA-256 → 查 token  │
│ 5. RateLimit        Redis INCR，超限 429              │
└──────────────────────────────────────────────────────┘
                        ↓
┌─ relay 层 ───────────────────────────────────────────┐
│ 6. ParseRequest     解析请求体，校验字段边界           │
│ 7. ResolveModel     模型名归一化、别名映射             │
│ 8. SelectChannel    (group, model) → 候选渠道列表      │
│                                                       │
│ ┌─ 重试循环 (最多 MaxRetries 次) ───────────────────┐ │
│ │ 9.  PickChannel   优先级降级 + 加权随机            │ │
│ │ 10. ConvertRequest 统一格式 → 上游格式             │ │
│ │ 11. DoRequest     发 HTTP（带 context 超时）       │ │
│ │ 12. DoResponse                                     │ │
│ │      ├─ 非流式：解析完整响应                       │ │
│ │      └─ 流式：逐事件转发 + 记录 StreamStatus       │ │
│ │ 13. 判定是否重试                                    │ │
│ └───────────────────────────────────────────────────┘ │
└──────────────────────────────────────────────────────┘
                        ↓
┌─ 收尾 ───────────────────────────────────────────────┐
│ 14. RecordUsage     组装 UsageRecord → 异步 channel  │
│ 15. Return          写响应给客户端                    │
└──────────────────────────────────────────────────────┘
```

### 关键状态对象

不使用 new-api 那种 1273 行的 `RelayInfo` 上帝对象。拆成三个：

```go
// RequestContext —— 不可变输入，一次请求内只读
type RequestContext struct {
    RequestID   string
    Protocol    Protocol        // OpenAI | Claude
    Capability  Capability      // Chat | Embedding
    RawBody     []byte
    Parsed      any             // *ChatRequest | *EmbeddingRequest | *ClaudeRequest
    Model       string          // 归一化后的模型名
    Token       *Token
    User        *User
    Group       string
    StartedAt   time.Time
    ClientIP    string
}

// AttemptState —— 每次重试独立，重试时重建
type AttemptState struct {
    Index       int             // 第几次尝试（0 起）
    Channel     *Channel
    Priority    int64           // 本次选中的优先级档位
    StartedAt   time.Time
    UpstreamURL string
    Err         *GatewayError   // 本次失败的错
}

// UsageRecord —— 只读产出，请求结束时落库
type UsageRecord struct {
    RequestID        string
    UserID           int64
    TokenID          int64
    ChannelID        int64
    Protocol         string
    Model            string
    IsStream         bool
    PromptTokens     int
    CompletionTokens int
    StatusCode       int
    EndReason        string      // done | error | incomplete | client_gone
    LatencyMs        int
    FirstTokenMs    int
    UpstreamError    string      // 脱敏后的摘要
    CreatedAt        time.Time
}
```

**为什么这样拆**：

| 对象 | 生命周期 | 可变性 |
|---|---|---|
| `RequestContext` | 整个请求 | 只读（构造后不变） |
| `AttemptState` | 单次尝试 | 每次重试重建，不累积 |
| `UsageRecord` | 请求结束 | 只写一次 |

重试时不需要"清理"状态——直接新建一个 `AttemptState` 即可，不会残留上次的错误或渠道信息。

## 5. 并发模型

### 请求处理

- 每个 HTTP 请求一个 goroutine（Go net/http 默认）
- 单实例预期并发 1000–3000，取决于上游响应时间
- **不用 worker pool 限制并发**——限流在 Redis 层做，不需要应用层再排队

### 后台任务

| 任务 | 频率 | 实现 |
|---|---|---|
| 渠道缓存重建 | 30s | `time.Ticker` + 单独 goroutine |
| 用量批量写入 | 每 100 条 或 500ms | buffered channel + 单消费者 goroutine |
| 用量预聚合 | 每分钟 | `time.Ticker` |
| Bot 定时汇总 | 每小时/每天 | `time.Ticker` |
| 分区表创建 | 每天 | `time.Ticker` |
| 渠道健康检查 | 60s | `time.Ticker` |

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

只有两把锁：

```go
// 渠道缓存
var channelCache atomic.Pointer[ChannelCache]  // 读无锁，写原子替换

// 用量缓冲（channel 本身线程安全，不需要锁）
usageCh chan UsageRecord
```

**不用 `sync.RWMutex` 保护缓存**——用 `atomic.Pointer` 做整体替换，读路径零锁开销。

```go
type ChannelCache struct {
    // group → model → 按优先级降序排列的渠道 ID
    byGroupModel map[string]map[string][]int64
    // channel ID → 渠道完整信息
    byID map[int64]*Channel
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
| 上游原始错误 | 存入 `Upstream`，按客户端协议格式转换后返回 |
| `GatewayError` | 统一构造，`Retryable` 决定是否重试 |
| 内部 `error` | 只进日志，不暴露 |

### 错误码约定

| Code | Status | Retryable | 场景 |
|---|---|---|---|
| `invalid_request` | 400 | ❌ | 请求体格式错、必填字段缺失 |
| `model_not_found` | 404 | ❌ | 分组下无该模型 |
| `unauthorized` | 401 | ❌ | Token 无效/过期 |
| `rate_limited` | 429 | ❌ | 超过限流 |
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
| 缓存锁 | `sync.RWMutex` | `atomic.Pointer` 整体替换 |
| 配置更新 | 逐条 `updateOptionMap`（有中间态） | 快照 + 原子替换 |
| 数据库 | SQLite / MySQL / PostgreSQL 三方言 | 只支持 PostgreSQL |
| 计费 | 预扣/结算/退款 | 不做（只记用量） |
| 插件 | JS 沙箱 | 不做 |
| 部署 | 支持多副本 | 单实例（结构上预留扩展点） |

## 8. 模块边界与职责

| 包 | 职责 | 不做什么 |
|---|---|---|
| `httpapi` | 路由、中间件、请求/响应编解码 | 不直接访问 DB |
| `relay` | 编排流程、重试决策 | 不关心协议细节 |
| `channel` | 渠道数据、缓存、调度算法 | 不发起 HTTP 请求 |
| `usage` | 用量记录与查询 | 不参与请求决策 |
| `notify` | 消息推送 | 不查询业务数据（由调用方传入） |
| `store` | SQL/Redis 原语 | 不含业务逻辑 |
| `protocol` | DTO 定义与协议转换 | 不做 HTTP、不访问 DB |

**判断标准**：如果一个函数既查 DB 又发 HTTP，说明职责放错了地方。

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
