# 轻量 AI 网关技术方案（供团队评审）

> 分析对象：new-api（`QuantumNous/new-api`，rc.44 基线）
> 团队规模：**5 人**
> 协议覆盖：**OpenAI 兼容 + Anthropic Claude**（两套入口）
> 技术栈：Golang + PostgreSQL + Redis（单实例）
> 范围：**不含计费系统**；含用量统计 + Bot 推送

---

## 一、范围界定

### 本期做

| 能力 | 说明 |
|---|---|
| OpenAI 兼容入口 | `/v1/chat/completions`、`/v1/embeddings`（可后续加 `/v1/images`、`/v1/audio`） |
| Anthropic 入口 | `/v1/messages` |
| 渠道调度 | 分组 × 优先级 × 权重，支持失败重试与降级 |
| 鉴权 | API Key（只存哈希） |
| 限流 | 按 Key / 按模型 |
| 用量统计 | 记录每次请求的 token、延迟、状态；提供查询 API |
| Bot 推送 | 定时/阈值触发的用量汇总，推送到 IM |
| 流式转发 | SSE，含流中断结局分类 |

### 本期不做

| 不做 | 原因 |
|---|---|
| 计费 / 预扣 / 结算 | 按团队决定排除 |
| 多协议（Gemini / Responses / Realtime WS） | 收敛到两个入口 |
| 集群 / 多副本 | 单实例足够，见 §6 |
| 插件系统 | 复杂度不成比例 |
| 管理前端 | 用 REST API + 简单脚本 |
| 多数据库兼容 | 只支持 PostgreSQL |

> **注意**：不做计费不代表不需要额度概念。如果将来要加，`usage_logs` 里的 token 数就是现成的计费依据，本期把**用量数据记准**即可，不需要提前建额度表。

---

## 二、new-api 架构分析（只保留与本期相关的部分）

### 2.1 分层结构

```
router/        HTTP 路由注册
middleware/    鉴权、限流、渠道选择（Distribute）
controller/    请求编排（relay.go 是主入口）
service/       业务逻辑（渠道选择、用量统计）
model/         数据访问 + 内存缓存（channel_cache.go）
relay/         协议适配（40 个渠道适配器 + 流式处理）
relaykit/      独立的协议转换 Go module（可单独引用）
```

new-api 本身是重型的（97 个 service 文件、119 个 model 文件、40 个适配器、`relay_info.go` 单文件 1273 行）。本期只借鉴其中四块：**渠道调度、适配器分层、流式结局、用量记录**。

### 2.2 一次请求的完整链路

以 `POST /v1/chat/completions` 为例：

```
1. RouteTag("relay")               打请求标签，供性能统计
2. SystemPerformanceCheck()        系统过载时拒绝
3. TokenAuth()                     sk-xxx 校验 → 定位 token + user + group
4. ModelRequestRateLimit()         按模型/用户的限流
5. Distribute()                    读请求体的 model 字段 → 选渠道 → 写进 context
6. Relay(c, RelayFormatChat)       controller 层主流程
   ├─ GetAndValidateRequest        解析 + 校验请求体（含 max_tokens 边界）
   ├─ GenRelayInfo                 构造 RelayInfo（贯穿全程的上下文对象）
   ├─ for retry <= RetryTimes:     重试循环
   │   ├─ getChannel               选渠道（首次已由 Distribute 选好）
   │   ├─ adaptor.Init             初始化适配器
   │   ├─ ConvertXXXRequest        把统一格式转成上游格式
   │   ├─ DoRequest                发请求
   │   └─ DoResponse               解析响应 / 流式转发
   └─ 记录用量（本期替代 new-api 的结算步骤）
```

**关键设计点：`RelayInfo` 作为贯穿对象**

new-api 把一次请求的全部状态塞进一个 struct（1273 行）：token、user、group、渠道、模型映射、重试计数、流状态、性能指标。好处是适配器只需一个参数；坏处是它变成上帝对象。

> **本期的做法**：保留"单上下文对象"思路，但拆成三块——
> - `RequestContext`：不可变输入（原始请求、用户、group、token）
> - `AttemptState`：每次重试的状态（当前渠道、重试次数、上次错误）
> - `UsageRecord`：只读的用量产出，请求结束时落库

### 2.3 渠道选择算法（最值得抄的部分）

**数据模型**（`abilities` 表，联合主键 `(group, model, channel_id)`）：

| 字段 | 作用 |
|---|---|
| `group` | 用户分组（default / vip …），决定可用模型池 |
| `model` | 模型名 |
| `channel_id` | 渠道 |
| `priority` | 优先级，降序 |
| `weight` | 同优先级内的权重，加权随机 |
| `enabled` | 该组合是否启用 |

**调度逻辑**（`GetRandomSatisfiedChannel`）：

```
1. 查 (group, model) 的所有候选渠道
2. 按 priority 分组，降序排列 → 得到 uniquePriorities
3. retry 次数决定降级到第几档优先级（retry=0 用最高档）
4. 在同档渠道内按 weight 加权随机
   - 所有 weight=0 → 每渠道有效权重 100（均匀）
   - 平均 weight < 10 → 整体放大 100 倍（防止低权重饿死）
```

**分组×优先级×重试的三层嵌套**（`auto` 分组模式）：

```
Retry=0: GroupA, priority0
Retry=1: GroupA, priority1
Retry=2: GroupA 用完 → GroupB, priority0
Retry=3: GroupB, priority1
```

即"先把一个分组的所有优先级耗尽，再切下一个分组"。

**缓存策略**：

- 进程内维护 `map[group]map[model][]channelID`，按优先级排序
- 后台 goroutine 定期（30s）从 DB 全量重建
- 重建时用写锁整体替换，读路径只拿读锁
- 多 key 渠道保留轮询索引（重建时不丢状态）

> **启示**：渠道选择是网关的核心性能路径。new-api 选择"进程内全量缓存 + 周期重建"，而不是"每次查 DB 或 Redis"。渠道数 < 1000 时这是最快且最简单的方案，单实例部署正好适用。

### 2.4 协议适配层

new-api 的 `Adaptor` 接口有 14 个方法，覆盖 5 种协议入口 × 6 种能力：

```go
type Adaptor interface {
    Init(info *RelayInfo)
    GetRequestURL(info *RelayInfo) (string, error)
    SetupRequestHeader(c, req, info) error
    ConvertOpenAIRequest(...)        // OpenAI → 上游
    ConvertClaudeRequest(...)        // Claude → 上游
    ConvertGeminiRequest(...)
    ConvertEmbeddingRequest(...)
    ConvertAudioRequest(...)
    ConvertImageRequest(...)
    ConvertOpenAIResponsesRequest(...)
    ConvertRerankRequest(...)
    DoRequest(c, info, body) (any, error)
    DoResponse(c, resp, info) (usage any, err *NewAPIError)
    GetModelList() []string
    GetChannelName() string
}
```

**问题**：接口过宽。一个只需要 chat 的渠道也得实现 8 个 Convert 方法（通常返回 `nil, nil`）。

> **本期的做法**：本期只有两个协议入口（OpenAI / Claude）+ 两种能力（chat / embeddings），用**小接口组合**：
>
> ```go
> type ChatAdaptor interface {
>     BuildURL(baseURL string) string
>     SetHeaders(h http.Header, key string)
>     TransformRequest(req *ChatRequest) (any, error)      // 统一格式 → 上游格式
>     ParseResponse(resp *http.Response) (*ChatResponse, error)
>     ParseStream(r io.Reader) <-chan StreamEvent
> }
>
> type EmbeddingAdaptor interface {
>     BuildURL(baseURL string) string
>     SetHeaders(h http.Header, key string)
>     TransformRequest(req *EmbeddingRequest) (any, error)
>     ParseResponse(resp *http.Response) (*EmbeddingResponse, error)
> }
>
> // 渠道按需实现，运行时用类型断言组合
> type Channel struct {
>     Chat      ChatAdaptor      // 可为 nil
>     Embedding EmbeddingAdaptor // 可为 nil
> }
> ```
>
> 这样 OpenAI 渠道实现两个接口，Claude 渠道只实现 `Chat`，不会被迫写空方法。

**relaykit 的模块化思路值得借鉴**：new-api 把协议转换抽成独立 Go module（`relaykit/relayconvert`），依赖只有 uuid / lo / gjson / sjson，不依赖主模块。本期照做：

```
gateway/                主模块
  ├─ router/
  ├─ middleware/
  ├─ controller/
  ├─ service/
  └─ model/
protocol/               独立 Go module
  ├─ openai/            OpenAI 请求/响应 DTO + 转换
  ├─ claude/            Claude DTO + 转换
  └─ convert/           OpenAI ⇄ Claude 双向转换
```

好处：协议转换可独立测试、可被其他项目引用、构建隔离。

### 2.5 错误系统

new-api 的错误类型是双层的：

```go
type NewAPIError struct {
    Err        error
    RelayError any            // 原始上游错误，透传用
    errorType  ErrorType      // openai_error / new_api_error / ...
    errorCode  ErrorCode      // 45 个枚举
    StatusCode int
    skipRetry  bool           // 是否跳过重试
    Metadata   json.RawMessage
}
```

设计要点：

- **双层**：`Err`（内部原因）+ `RelayError`（要透传给客户端的原始形态）
- **可重试性**通过 `skipRetry` 标记，由 `ShouldRetryRelayError` 统一决策
- **错误码枚举**而非字符串散落，便于日志聚合和客户端分支

> **启示**：`skipRetry` 这个显式标记很重要——某些错误（如 400 参数错）重试无意义，必须在错误构造时就想清楚。本期用精简版：
>
> ```go
> type GatewayError struct {
>     Code       string   // 稳定错误码，如 "model_not_found"
>     Status     int      // 返回给客户端的 HTTP 状态
>     Upstream   any      // 上游原始错误体，透传用
>     Retryable  bool     // 是否可重试
> }
> ```

### 2.6 流式处理（必须做对的点）

new-api 用 `StreamStatus` 记录一次流式响应的结局：

```go
type StreamStatus struct {
    EndReason        StreamEndReason  // done / error / incomplete / client_gone
    Errors           []StreamErrorEntry
    response         ResponseOutcome  // 上游协议层面的结局分类
    incompleteReason string
    expectsTerminal  bool
}
```

要点：

- 流式请求中，**HTTP 200 不代表成功**——中途可能插入错误事件
- 必须区分"上游主动结束"和"客户端断开"（后者不该算作上游故障）
- `expectsTerminal` 表示该协议要求有终止事件（如 OpenAI 的 `[DONE]`），缺失即异常

> **启示**：流式网关最容易出的 bug 是"客户端断开后仍按完整响应统计用量"。本期必须把 `client_gone` 作为独立结局，用量按已收到的 token 记。

### 2.7 用量统计（本期核心功能之一）

new-api 的日志模型：

- `logs` 表记录每次请求：user / token / channel / model / prompt_tokens / completion_tokens / latency / status
- 查询接口 `GET /api/log/stat` 返回 `{quota, rpm, tpm}`，支持按时间范围、模型、用户、渠道、分组过滤
- `GET /api/log/self/stat` 是用户自助版，非管理员被限制时间窗口

> **启示**：用量统计的难点不在写入，而在**聚合查询的性能**。new-api 靠 `usage_logs` 表 + 索引 + 时间范围限制解决。本期用 PostgreSQL 分区表 + 预聚合表，见 §4.3。

### 2.8 通知/推送的多后端抽象

new-api 的 `NotifyUser` 按 `NotifyType` 分派到四个后端：

```go
switch notifyType {
case dto.NotifyTypeEmail:   sendEmailNotify(...)
case dto.NotifyTypeWebhook: sendWebhookNotify(...)
case dto.NotifyTypeBark:    sendBarkNotify(...)
case dto.NotifyTypeGotify:  sendGotifyNotify(...)
}
```

> **启示**：这个"统一入口 + 按类型分派"的模式直接适用于本期接 Bot。定义一个 `Notifier` 接口，Telegram / Slack / 飞书 / 企业微信各实现一个，配置里选哪个就装哪个。

---

## 三、方案（两套）

既然排除集群，就只剩"单实例起步"和"单实例+预留扩展"两套。差别在于**是否为将来的横向扩展留结构**。

### 方案 A：单实例起步（推荐）

**定位**：5 人团队 4–6 周可上线，支撑 10–100 个渠道。

```
┌─────────────────────────────────────────────┐
│ 单 Go 二进制（单实例）                        │
│                                             │
│  ┌──────────┐   ┌──────────┐   ┌─────────┐ │
│  │ HTTP 路由 │→ │ 渠道调度  │→ │ 适配器  │ │
│  │ (OpenAI/ │   │ (内存缓存)│   │ 注册表  │ │
│  │  Claude) │   └──────────┘   └─────────┘ │
│  └──────────┘         ↓              ↓     │
│  ┌──────────────────────────────────────┐  │
│  │ 用量记录（异步写入）                   │  │
│  └──────────────────────────────────────┘  │
│  ┌──────────────────────────────────────┐  │
│  │ Bot 推送（定时聚合 → IM）             │  │
│  └──────────────────────────────────────┘  │
└────────────┬───────────────┬───────────────┘
             ↓               ↓
      ┌────────────┐  ┌────────────┐
      │ PostgreSQL │  │   Redis    │
      │ 持久化+统计 │  │限流/健康   │
      └────────────┘  └────────────┘
```

**关键决策**

| 项 | 选择 | 理由 |
|---|---|---|
| 部署 | 单二进制、单实例 | 5 人团队，运维成本优先 |
| 渠道缓存 | 进程内，30s 周期重建 | 渠道 < 100 时最快；与 new-api 同策略 |
| 限流 | Redis 计数（`INCR` + `EXPIRE`） | 简单；Redis 挂了降级为内存限流 |
| 用量写入 | 异步 channel + 批量 insert | 不阻塞请求；批量写提升吞吐 |
| 协议转换 | 独立 Go module | 可测、可复用 |
| 管理面 | REST API only | 无前端，省人力 |
| Bot 推送 | `Notifier` 接口 + 多实现 | 按需接 Telegram/飞书/企微 |

**PostgreSQL 表结构**

```sql
-- 渠道
CREATE TABLE channels (
  id          BIGSERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  protocol    TEXT NOT NULL,           -- 'openai' | 'claude'
  base_url    TEXT NOT NULL,
  api_key     TEXT NOT NULL,           -- AES-GCM 加密存储
  models      TEXT[] NOT NULL,
  group_name  TEXT NOT NULL DEFAULT 'default',
  priority    BIGINT NOT NULL DEFAULT 0,
  weight      INT NOT NULL DEFAULT 0,
  status      SMALLINT NOT NULL DEFAULT 1,   -- 1 启用 2 禁用
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 能力矩阵（对应 new-api 的 abilities）
CREATE TABLE abilities (
  group_name  TEXT NOT NULL,
  model       TEXT NOT NULL,
  channel_id  BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  enabled     BOOLEAN NOT NULL DEFAULT true,
  priority    BIGINT NOT NULL DEFAULT 0,
  weight      INT NOT NULL DEFAULT 0,
  PRIMARY KEY (group_name, model, channel_id)
);
CREATE INDEX idx_abilities_lookup
  ON abilities (group_name, model, priority DESC, weight DESC)
  WHERE enabled;

-- 用户（不含额度，本期不计费）
CREATE TABLE users (
  id          BIGSERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  group_name  TEXT NOT NULL DEFAULT 'default',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 访问令牌
CREATE TABLE tokens (
  id          BIGSERIAL PRIMARY KEY,
  user_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key_hash    TEXT NOT NULL UNIQUE,      -- SHA-256，只存哈希
  name        TEXT,
  status      SMALLINT NOT NULL DEFAULT 1,
  expires_at  TIMESTAMPTZ,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_tokens_hash ON tokens (key_hash) WHERE status = 1;

-- 用量明细（按时间分区）
CREATE TABLE usage_logs (
  id                BIGSERIAL,
  request_id        TEXT NOT NULL,
  user_id           BIGINT NOT NULL,
  token_id          BIGINT,
  channel_id        BIGINT,
  protocol          TEXT NOT NULL,       -- 'openai' | 'claude'
  model             TEXT NOT NULL,
  is_stream         BOOLEAN NOT NULL DEFAULT false,
  prompt_tokens     INT NOT NULL DEFAULT 0,
  completion_tokens INT NOT NULL DEFAULT 0,
  status_code       INT NOT NULL,
  end_reason        TEXT,                -- done / error / incomplete / client_gone
  latency_ms        INT,
  first_token_ms    INT,                 -- 流式首字延迟
  upstream_error    TEXT,                -- 脱敏后的上游错误摘要
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);

-- 按月分区，提前建 3 个月
CREATE TABLE usage_logs_2026_11 PARTITION OF usage_logs
  FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');
CREATE TABLE usage_logs_2026_12 PARTITION OF usage_logs
  FOR VALUES FROM ('2026-12-01') TO ('2027-01-01');

CREATE INDEX idx_usage_logs_time ON usage_logs (created_at DESC);
CREATE INDEX idx_usage_logs_model_time ON usage_logs (model, created_at DESC);
CREATE INDEX idx_usage_logs_user_time ON usage_logs (user_id, created_at DESC);
```

**PostgreSQL 用法要点**

- `BIGSERIAL` + `TIMESTAMPTZ`（不要 `TIMESTAMP`，避免时区歧义）
- `TEXT[]` 存模型列表，避免逗号分隔字符串（new-api 用字符串是历史包袱）
- `usage_logs` 按时间分区，老数据直接 `DROP PARTITION`，比 `DELETE` 快几个数量级
- 用量表索引只建三个（时间、模型+时间、用户+时间），够覆盖绝大多数查询
- 分区表主键必须包含分区键（`PRIMARY KEY (id, created_at)`），这是 PG 的硬要求

**Redis 用法要点**

| 用途 | 结构 | 说明 |
|---|---|---|
| 限流 | `INCR rate:{key}:{window}` + `EXPIRE` | 固定窗口，简单够用 |
| 渠道健康 | `SETEX health:{channel_id} 60 <state>` | 失败计数 + 熔断标记 |
| 渠道可用性 | `SADD disabled:channels <id>` | 熔断的渠道跳过 |
| 用量缓冲（可选） | `INCRBY usage:{hour}:{model}` | 用于 Bot 推送的快速聚合 |

**不要让 Redis 成为唯一真相源**：限流和健康状态可以丢（丢了重新统计即可），但 `usage_logs` 必须落 PG。

### 方案 B：单实例 + 预留横向扩展

**定位**：A 的完整版，结构上为将来加副本做准备，但**本期仍单实例部署**。

与 A 的差异只有三点：

| 项 | A | B |
|---|---|---|
| 渠道缓存刷新 | 30s 全量重建 | 30s 全量重建 + 变更时 Redis Pub/Sub 局部失效 |
| 用量写入 | 异步 channel + 批量 | 同上，但写入路径不持有任何进程内状态 |
| 限流计数 | 本地 + Redis | 纯 Redis（无本地缓存），多副本时天然一致 |

**为什么这样设计**：B 的代码结构与 A 差异很小（约多 5–8 人日），但一旦将来要加第二个副本，不需要改架构。**本期不必做，但值得知道差别在哪**。

> 如果不确定将来是否要扩容，选 B 更稳；如果明确长期单实例，选 A 更省。

---

## 四、核心模块设计

### 4.1 请求处理流程

```
POST /v1/chat/completions
  ↓
[1] TokenAuth         解析 sk-xxx → SHA-256 → 查 tokens → 加载 user/group
  ↓
[2] RateLimit         Redis INCR，超限返回 429
  ↓
[3] ParseRequest      解析请求体，校验 max_tokens 上界、messages 结构
  ↓
[4] SelectChannel     (group, model) → 内存缓存 → 优先级降级 + 加权随机
  ↓
[5] ConvertRequest    protocol 模块：统一格式 → 上游格式
  ↓
[6] DoRequest         发 HTTP 请求（含超时、context 传递）
  ↓
[7] DoResponse        非流式：解析完整响应
                     流式：逐事件转发 + 记录 StreamStatus
  ↓
[8] RecordUsage       异步写 usage_logs
  ↓
[9] 返回响应
```

**重试策略**：`[4]→[7]` 之间可重试。触发条件：
- 上游 5xx / 网络错误 / 超时
- `Retryable = true` 的错误
- 未超过 `MaxRetries`（建议 2）
- 每次重试重新选渠道（降级到下一优先级）

**不重试**：4xx（参数错）、已开始向客户端输出流的请求。

### 4.2 适配器分层

```
protocol/                         独立 module
  ├─ dto/openai.go                统一请求/响应结构
  ├─ dto/claude.go                Claude 请求/响应结构
  ├─ convert/openai_to_claude.go  双向转换
  └─ convert/claude_to_openai.go
        ↓ 被引用
gateway/relay/
  ├─ adaptor.go                   小接口定义
  ├─ openai/chat.go               ChatAdaptor 实现
  ├─ openai/embedding.go          EmbeddingAdaptor 实现
  └─ claude/chat.go               ChatAdaptor 实现
```

**转换方向**：客户端用哪种协议进来，就用哪种协议出去（不做自动转换），除非渠道声明了 `model_mapping`。这样转换逻辑最少，出错面最小。

> 如果确实需要"Claude 客户端 → OpenAI 渠道"，在 `protocol/convert` 里做一层转换，但**只在这两个协议之间**，不要做通用转换矩阵。

### 4.3 用量统计设计

**写入路径**（不阻塞请求）：

```
请求结束
  ↓
组装 UsageRecord（内存）
  ↓
发送到 buffered channel（容量 10000，满了丢弃并计数）
  ↓
后台 goroutine 每 100 条 或 每 500ms 批量 INSERT
  ↓
失败重试 3 次后落盘到本地文件（防止丢数据）
```

**查询 API**

| 端点 | 用途 |
|---|---|
| `GET /api/usage/summary?start=&end=&group_by=model` | 按维度聚合 |
| `GET /api/usage/timeseries?start=&end=&interval=hour` | 时间序列 |
| `GET /api/usage/logs?...` | 明细分页 |
| `GET /api/usage/self/...` | 用户自助（限制时间窗口） |

**预聚合表**（可选，数据量大时加）：

```sql
CREATE TABLE usage_hourly (
  bucket        TIMESTAMPTZ NOT NULL,   -- 整点
  model         TEXT NOT NULL,
  channel_id    BIGINT NOT NULL,
  requests      BIGINT NOT NULL,
  prompt_tokens BIGINT NOT NULL,
  completion_tokens BIGINT NOT NULL,
  errors        BIGINT NOT NULL,
  PRIMARY KEY (bucket, model, channel_id)
);
```

由定时任务每分钟把上一小时的 `usage_logs` 聚合进来。查询"最近 7 天趋势"时读这张表，比扫明细快 2–3 个数量级。

> 何时加：`usage_logs` 超过 1000 万行，或趋势查询超过 1s。之前不需要。

### 4.4 Bot 推送设计

**接口抽象**（借鉴 new-api 的多后端分派）：

```go
type Notifier interface {
    Name() string
    Send(ctx context.Context, msg Message) error
}

type Message struct {
    Title    string
    Markdown string            // 富文本正文
    Severity Severity          // info / warning / critical
}

// 各实现
type TelegramNotifier struct { Token, ChatID string }
type FeishuNotifier   struct { WebhookURL, Secret string }
type WecomNotifier    struct { WebhookURL string }
type SlackNotifier    struct { WebhookURL string }
```

**推送场景**

| 场景 | 触发 | 内容 |
|---|---|---|
| 定时用量汇总 | 每小时 / 每天 | 总请求数、token 数、Top 模型、Top 渠道、错误率 |
| 错误率告警 | 5 分钟窗口错误率 > 阈值 | 错误率、Top 错误码、涉及渠道 |
| 渠道熔断 | 渠道自动禁用 / 恢复 | 渠道名、失败原因、持续时长 |
| 配额预警（若将来加计费） | 用户余额低于阈值 | 用户名、剩余额度 |

**实现要点**

- **异步发送**：推送失败不能阻塞主流程，用 goroutine + 重试
- **去重/节流**：同类告警 5 分钟内只发一次（Redis `SETNX` + `EXPIRE`）
- **可配置**：每个场景独立开关，存在 `notify_settings` 表或环境变量
- **脱敏**：推送内容不能含 API Key、完整请求体

**聚合查询复用**：定时汇总直接读 `usage_hourly` 表，不要每次扫明细。

### 4.5 配置热更新

new-api 的做法是逐条 `updateOptionMap`，**有中间态风险**（曾经因为"合规确认 + 条款版本"两字段 AND 判定，在首次加载时出现短暂 `false`）。

> **本期做法**：配置用**整表快照 + 原子替换**：
>
> ```go
> type Config struct {
>     RateLimits    map[string]LimitRule
>     NotifyRules   []NotifyRule
>     RetryTimes    int
>     ...
> }
>
> var current atomic.Pointer[Config]   // 读路径无锁
>
> func reload() {
>     cfg := loadFromDB()              // 完整加载
>     current.Store(cfg)               // 原子替换
> }
> ```
>
> 读路径 `current.Load()` 拿到的永远是一个自洽的快照，不存在中间态。

---

## 五、必须提前定的决策

### 5.1 用量单位

`usage_logs` 里的 token 数用 `INT`（单次请求不会超过 2^31）。
如果将来加计费，再引入额度字段——不要现在提前设计。

### 5.2 密钥存储

| 对象 | 存储方式 |
|---|---|
| 渠道 API Key | AES-GCM 加密，密钥来自环境变量；**不要明文入库** |
| 用户 Token | 只存 SHA-256 哈希，原文只在创建时返回一次 |
| Bot Webhook URL | 明文可接受（本身就是凭据），但要限制读取权限 |

> new-api 的渠道 Key 是明文存 `Key string gorm:"not null"`（无任何加密逻辑），这是它的短板，别抄。

### 5.3 失败与流中断的统计口径

三种结局分别记：

| 结局 | `end_reason` | 用量记录 |
|---|---|---|
| 正常完成 | `done` | 完整 token 数 |
| 上游失败 | `error` | 0（或已收到的部分） |
| 流中断（上游） | `incomplete` | 已收到的 token 数 |
| 客户端断开 | `client_gone` | 已收到的 token 数 |

**关键**：`client_gone` 不能记为 0，否则会掩盖真实用量；也不能记为完整响应，否则虚高。

### 5.4 单实例的运维边界

单实例意味着：

- **进程重启会丢正在处理的请求**——需要优雅关闭（收到 SIGTERM 后停止接新请求，等在途请求完成，最多 30s）
- **内存缓存重建有 30s 窗口**——期间渠道变更新配置未生效，可接受
- **无法水平扩容**——单机上限取决于上游并发能力，通常单实例可支撑数千 QPS

如果将来确实需要扩容，按方案 B 的三点改动即可，不需要重构。

---

## 六、为什么不建议现在做集群

| 集群带来的 | 当前是否需要 |
|---|---|
| 水平扩容 | 单实例可支撑数千 QPS，5 人团队的业务量远未到瓶颈 |
| 高可用 | 单实例 + 快速重启（< 10s）已足够；上游本身也有故障 |
| 配置一致性 | 单实例天然一致，不需要 Pub/Sub |
| 运维复杂度 | 集群需要处理会话、缓存一致性、滚动发布，5 人团队负担重 |

**结论**：先单实例跑起来，用真实流量验证瓶颈在哪。如果瓶颈是 CPU/网络（可加副本），如果瓶颈是 DB 查询（先加索引/预聚合）。**在不知道瓶颈前做集群是浪费**。

方案 B 已经把"将来加副本需要改什么"写清楚了，到时候改 3 个地方即可。

---

## 七、实施顺序（5 人 × 4–6 周）

```
第 1 周：地基
  ├─ PG 表结构 + 迁移工具
  ├─ TokenAuth（哈希存储 + 查询）
  ├─ 渠道 CRUD API
  └─ 渠道缓存 + 调度算法（用假上游验证加权随机与优先级降级）

第 2 周：转发
  ├─ protocol 模块：OpenAI DTO + 转换
  ├─ ChatAdaptor 实现（OpenAI 渠道）
  ├─ 非流式转发 + 错误映射
  └─ 接入 1 个真实 OpenAI 兼容渠道

第 3 周：流式 + Claude
  ├─ SSE 流式转发 + StreamStatus 结局分类
  ├─ Claude DTO + ChatAdaptor
  └─ 接入 1 个真实 Claude 渠道

第 4 周：用量
  ├─ 异步写入 usage_logs
  ├─ 查询 API（summary / timeseries / logs）
  └─ 分区表自动创建任务

第 5 周：Bot + 限流
  ├─ Notifier 接口 + 2 个实现（按团队用的 IM 选）
  ├─ 定时汇总 + 错误率告警
  └─ Redis 限流 + 渠道熔断

第 6 周：打磨
  ├─ 优雅关闭
  ├─ 压测与调优
  ├─ 文档 + 部署脚本
  └─ 内测
```

**关键里程碑**：第 2 周末应该能接受"只有一个渠道、只支持 OpenAI 非流式"的内测。**不要在第 1 周就想做通用适配器框架**。

---

## 附录 A：new-api 关键文件索引

| 关注点 | 文件 |
|---|---|
| 请求主流程 | `controller/relay.go` |
| 渠道选择入口 | `middleware/distributor.go` |
| 选择算法 | `service/channel_select.go` |
| 加权随机 + 缓存 | `model/channel_cache.go` |
| 能力矩阵表 | `model/ability.go` |
| 适配器接口 | `relay/channel/adapter.go` |
| 错误类型 | `relaykit/types/error.go` |
| 流式结局 | `relay/common/stream_status.go` |
| 协议转换（独立模块） | `relaykit/relayconvert/` |
| 用量统计查询 | `controller/log.go`（`GetLogsStat`） |
| 通知多后端 | `service/user_notify.go` |

## 附录 B：与 new-api 的取舍对照

### 抄

| 设计 | 理由 |
|---|---|
| `abilities` 表 + 优先级/权重调度 | 数据模型极简，调度语义清晰 |
| 进程内渠道缓存 + 周期重建 | 渠道 < 1000 时性能最优，单实例正好适用 |
| 小接口组合的适配器（改进版） | 单能力渠道不被迫实现空方法 |
| `skipRetry` 显式可重试性标记 | 避免无意义重试放大故障 |
| 流式结局分类（含 `client_gone`） | 避免客户端断开被误统计 |
| 错误码枚举 + 原始错误透传双层结构 | 便于日志聚合与客户端分支 |
| 协议转换独立 module | 可测试、可复用、构建隔离 |
| 通知多后端分派 | 直接适用于 Bot 推送 |

### 不抄

| 反模式 | 问题 |
|---|---|
| `RelayInfo` 上帝对象（1273 行） | 拆成三块：`RequestContext` / `AttemptState` / `UsageRecord` |
| `Adaptor` 14 方法巨型接口 | 用小接口组合 |
| 97 个 service 文件 | 5 人团队不需要这么多切分 |
| 插件系统（JS 沙箱） | 复杂度不成比例 |
| 多数据库三方言兼容 | 只支持 PostgreSQL |
| 逐条配置热更新 | 用快照原子替换 |
| 渠道 Key 明文存储 | 用 AES-GCM 加密 |
| 前端全量嵌入二进制 | 本期只提供 REST API |
| 计费系统 | 本期排除 |
| 集群 / 多副本 | 单实例足够，见 §6 |
