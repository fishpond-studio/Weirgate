# 04 · 渠道调度与规则引擎

渠道调度是网关最核心的性能路径——每次请求至少执行一次。规则引擎挂在调度之上，决定一个候选渠道**能不能用**。

## 1. 数据流

```
数据库                                  进程内缓存                  请求路径
──────────────────────────────────────────────────────────────────────────
channels ─┐
abilities ├─→ ChannelCache ──(atomic.Pointer)──→ SelectChannel
channel_rules ┘        ↑                              ↓
                       │                       优先级分档 + 加权随机
                 每 30s 重建                          ↓
                                                规则引擎准入过滤
                                                       ↓
                                                *Channel（完整信息）
```

**关键**：请求路径**不查 DB**。渠道、能力、规则、解密后的 Key 全部来自进程内缓存。

## 2. 缓存结构

```go
type ChannelCache struct {
    // model → 按优先级降序、同档按 weight 降序排列的渠道
    byModel map[string][]*Channel

    // channel ID → 完整渠道信息（含规则、解密后的 API Key）
    byID map[int64]*Channel

    // 缓存构建时间，用于监控
    builtAt time.Time
}

type Channel struct {
    ID           int64
    OwnerID      int64
    Name         string
    Type         Protocol            // OpenAI | Claude | Gemini
    BaseURL      string
    APIKey       string              // 已解密
    Models       []string            // 对外模型名
    ModelMapping map[string]string   // 对外名 → 上游名
    Priority     int64
    Weight       int
    Status       int
    Rules        []Rule              // 已启用的规则
}

var current atomic.Pointer[ChannelCache]

func Get() *ChannelCache { return current.Load() }
```

**为什么 `byModel` 存 `[]*Channel` 而不是 `[]int64`**：规则引擎和协议转换需要渠道的完整信息（类型、映射、规则），从缓存直接拿指针可以避免每次多一次 `byID` 查找。渠道数 < 1000 时内存开销可忽略。

**为什么用 `atomic.Pointer` 而不是 `sync.RWMutex`**：

- 读路径零锁开销（`atomic.Load` 是一条 CPU 指令）
- 写路径整体替换，读者要么看到完整旧版本，要么看到完整新版本，**不存在中间态**
- 重建期间读者继续用旧缓存，不受影响

## 3. 缓存重建

```go
func (m *CacheManager) rebuild(ctx context.Context) error {
    // 1. 一次性查出所有启用的渠道（含 owner、映射）
    channels, err := m.store.ListEnabledChannels(ctx)
    if err != nil {
        return err
    }

    // 2. 一次性查出所有启用的 abilities
    abilities, err := m.store.ListEnabledAbilities(ctx)
    if err != nil {
        return err
    }

    // 3. 一次性查出所有启用的规则，按 channel 分组
    rulesByChannel, err := m.store.ListEnabledRules(ctx)
    if err != nil {
        return err
    }

    // 4. 解密 Key、组装 byID（跳过解密失败的渠道并告警）
    byID := make(map[int64]*Channel, len(channels))
    for _, ch := range channels {
        key, err := m.cipher.Decrypt(ch.APIKeyEnc)
        if err != nil {
            m.logger.Error("decrypt channel key failed", "channel_id", ch.ID, "err", err)
            continue
        }
        ch.APIKey = key
        ch.Rules = rulesByChannel[ch.ID]
        byID[ch.ID] = ch
    }

    // 5. 构建 byModel，并按 priority desc、weight desc 排序
    byModel := make(map[string][]*Channel)
    for _, ab := range abilities {
        ch, ok := byID[ab.ChannelID]
        if !ok {
            continue // 渠道不存在、已禁用或解密失败
        }
        byModel[ab.Model] = append(byModel[ab.Model], ch)
    }
    for _, list := range byModel {
        sort.SliceStable(list, func(i, j int) bool {
            if list[i].Priority != list[j].Priority {
                return list[i].Priority > list[j].Priority
            }
            return list[i].Weight > list[j].Weight
        })
    }

    // 6. 原子替换
    current.Store(&ChannelCache{
        byModel: byModel,
        byID:    byID,
        builtAt: time.Now(),
    })
    return nil
}
```

**重建频率**：30 秒。渠道数 < 1000 时一次全量重建约 5–20ms，DB 压力可忽略。

**手动触发**：渠道或规则变更成功后，立即调用 `NotifyChange()`，不等 30s。用 `chan struct{}` 合并通知：

```go
func (m *CacheManager) NotifyChange() {
    select {
    case m.trigger <- struct{}{}:
    default: // 已有待处理通知，不重复
    }
}

func (m *CacheManager) Run(ctx context.Context) {
    ticker := time.NewTicker(30 * time.Second)
    defer ticker.Stop()
    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            m.rebuild(ctx)
        case <-m.trigger:
            m.rebuild(ctx)
        }
    }
}
```

**注意**：`channels` 与 `abilities` 的更新在同一个事务内完成；**事务提交成功后**再触发重建，避免缓存读到未提交数据。

## 4. 调度算法

### 4.1 优先级降级

```
候选渠道（按优先级降序）：
  Priority 10: ch1(weight=100), ch2(weight=50)
  Priority 5:  ch3(weight=100)
  Priority 0:  ch4(weight=0)

Tier 0 → 只用 Priority 10 的渠道（ch1 或 ch2，按权重随机）
Tier 1 → 只用 Priority 5 的渠道（ch3）
Tier 2 → 只用 Priority 0 的渠道（ch4）
Tier 3 → 所有档位已用完，返回错误
```

**语义**：`priority` 是"第几档"，`tier` 是"降到第几档"。高优先级渠道优先，失败或被规则跳过时才降级。

**关键区别**：被规则跳过的渠道**不消耗上游尝试次数**。只有真正发出上游请求并失败，才把 `tier` 加一。这样"某个渠道凌晨停用"不会导致请求直接失败。

### 4.2 加权随机

同一优先级内的多个渠道按 `weight` 抽样：

```go
func selectByWeight(channels []*Channel) *Channel {
    sumWeight := 0
    for _, ch := range channels {
        sumWeight += ch.Weight
    }

    smoothingFactor := 1
    smoothingAdjustment := 0
    if sumWeight == 0 {
        // 所有渠道 weight=0 → 视为均等，每渠道有效权重 100
        sumWeight = len(channels) * 100
        smoothingAdjustment = 100
    } else if sumWeight/len(channels) < 10 {
        // 平均权重过低时放大 100 倍，避免精度问题
        smoothingFactor = 100
    }

    totalWeight := sumWeight * smoothingFactor
    r := rand.Intn(totalWeight)
    for _, ch := range channels {
        r -= ch.Weight*smoothingFactor + smoothingAdjustment
        if r < 0 {
            return ch
        }
    }
    return channels[len(channels)-1]
}
```

| 场景 | 问题 | 解决 |
|---|---|---|
| 所有 weight=0 | 总权重为 0，无法抽样 | 每渠道有效权重设为 100（均等） |
| 平均权重 < 10 | 低权重渠道几乎抽不到 | 整体放大 100 倍，相对比例不变 |

**示例**：渠道 A=1、B=2、C=3，平均 2 < 10 → 放大 100 倍，有效权重 100/200/300，A 命中率 16.7%，与 1/6 相同。

### 4.3 规则过滤后的选择

```go
// SelectChannel 返回可用的渠道与需要在收尾时释放的租约。
// tier 由调用方维护；规则跳过不增加 tier，上游失败才增加。
func SelectChannel(
    ctx context.Context,
    model string,
    tier int,
    engine *rules.Engine,
    req rules.RequestMeta,
) (*Channel, rules.Lease, *GatewayError) {
    cache := current.Load()
    candidates := cache.byModel[model]
    if len(candidates) == 0 {
        return nil, nil, ErrModelNotFound
    }

    // 1. 按 priority 分档
    tiers := groupByPriority(candidates)
    if tier >= len(tiers) {
        return nil, nil, ErrChannelExhausted
    }

    // 2. 在当前档位内做"按权重无放回抽样"，直到找到通过规则的渠道
    pool := tiers[tier]
    for len(pool) > 0 {
        ch := selectByWeight(pool)
        decision := engine.Check(ctx, ch, req)
        if decision.Allowed {
            return ch, decision.Lease, nil
        }
        // 规则跳过：从 pool 移除，继续同档下一个
        pool = remove(pool, ch)
        if decision.HardReject {
            return nil, nil, decision.Error
        }
    }

    // 3. 本档全部被规则跳过 → 由调用方决定是否降档
    return nil, nil, ErrTierExhausted
}
```

**规则语义的两类**：

| 类型 | 例子 | 行为 |
|---|---|---|
| **渠道级跳过** | `time_window`、`usage_percent`、`cooldown`、`reject`、并发拒绝 | 跳过该渠道，尝试同档其他渠道；若全档都跳过，降档 |
| **请求级硬拒绝** | `context_limit` | 立即返回 400，不再尝试其他渠道 |

**全部候选被规则跳过时**：如果其中有 `reject` 规则命中，返回该规则配置的 `status_code` / `message`；否则返回 `channel_unavailable`（503）。`context_limit` 的硬拒绝立即返回，不参与降档。

**为什么并发规则放最后**：并发租约需要释放，如果先获取再被其他规则跳过，会增加无谓的 Redis 往返。引擎内部按固定顺序评估，最后才 `INCR`。

## 5. 模型名归一化与模型映射

### 5.1 归一化（查找用）

```
客户端 model
    ↓
1. 精确匹配 abilities 里的 model
    ↓ 命中 → 使用
    ↓ 未命中
2. 归一化后匹配（去空格、转小写、去日期型版本后缀）
    ↓ 命中 → 使用
    ↓ 未命中
3. 返回 model_not_found
```

**归一化只用于查找，不改变实际发给上游的模型名。**

### 5.2 模型映射（转发用）

渠道的 `model_mapping` 决定上游实际收到的模型名：

```json
{
  "gpt-4o": "gpt-4o-2024-08-06",
  "claude-sonnet": "claude-sonnet-4-6",
  "gemini-pro": "gemini-2.5-pro"
}
```

```go
func upstreamModel(ch *Channel, publicModel string) string {
    if mapped, ok := ch.ModelMapping[publicModel]; ok && mapped != "" {
        return mapped
    }
    return publicModel
}
```

- 映射发生在**选中渠道之后**，因为不同渠道可以对同一个对外模型名映射到不同的上游模型。
- `usage_logs` 同时记录 `model`（对外）和 `upstream_model`（实际），便于排查。
- 映射结果为空字符串时按未映射处理，不回退到空模型名。

## 6. 规则引擎

### 6.1 规则类型总览

| 类型 | 触发判定 | 动作 | 状态存储 |
|---|---|---|---|
| `time_window` | 当前时间落在配置时段内 | 跳过（默认）或拒绝 | 无 |
| `usage_percent` | 周期内用量达到基准的 X% | 跳过 | 进程内快照（60s 刷新） |
| `concurrency` | 活跃并发数 ≥ 上限 | 排队等待（带超时）或拒绝 | Redis + 本地降级 |
| `context_limit` | 预估 prompt + 输出 tokens 超上限 | **硬拒绝 400** | 无 |
| `cooldown` | 滑动窗口失败率/连续失败数超阈值 | 冷却 N 分钟 | Redis |
| `reject` | 手动启用（可带到期时间） | 渠道级拒绝 | 无 |

### 6.2 各规则的 config

**time_window**

```json
{
  "windows": [
    {"days": ["mon", "tue", "wed", "thu", "fri"], "start": "00:00", "end": "06:00"},
    {"days": ["sat", "sun"], "start": "00:00", "end": "12:00"}
  ],
  "timezone": "Asia/Shanghai",
  "action": "skip"
}
```

- `days` 支持 `mon`–`sun`；为空表示每天
- 支持跨天窗口（`start > end`，如 23:00–02:00）；**跨天窗口的凌晨部分按窗口开始日匹配 `days`**（`fri 23:00–02:00` 覆盖周六 00:00–02:00，但不覆盖周五 00:00–02:00）
- 时区默认 `Asia/Shanghai`；显式配置避免服务器时区影响
- `action`：`skip`（默认）或 `reject`

**usage_percent**

```json
{
  "basis": "channel_total",
  "period": "day",
  "metric": "tokens",
  "timezone": "Asia/Shanghai",
  "threshold_percent": 80,
  "action": "skip"
}
```

| 字段 | 取值 | 说明 |
|---|---|---|
| `basis` | `channel_total` / `channel_model` / `custom` | 统计该渠道总量、该渠道上该模型用量、或自定义基准 |
| `period` | `day` / `week` / `month` | 自然日/自然周/自然月，按 `timezone` 切分 |
| `metric` | `tokens` / `requests` | 默认 `tokens`（prompt + completion） |
| `timezone` | IANA 时区 | 默认 `Asia/Shanghai`；决定周期边界 |
| `threshold_percent` | 1–100 | 达到即触发 |
| `baseline` | 正整数 | `basis=custom` 时必填，单位与 `metric` 一致 |

**状态来源**：`usage` 包的聚合任务每 60 秒按 `(channel, model, period, timezone)` 汇总并写入进程内快照；规则判定只读快照。`basis=channel_model` 时使用当前请求的模型名。快照超过 5 分钟未刷新时，该规则**放行并告警**（fail-open），避免统计故障导致全渠道熔断。
`metric=tokens`（默认）统计 `prompt_tokens + completion_tokens`；`metric=requests` 统计请求数。快照维度与刷新细节见 [07-usage-stats.md](07-usage-stats.md#4-为规则引擎提供用量快照)。

**concurrency**

```json
{
  "limit": 8,
  "action": "queue",
  "queue_timeout_seconds": 5
}
```

- 进程内租约表是**权威记账**：每次获取都先登记本地租约，再登记 Redis
- Redis 键：`rule:conc:{channel_id}`，使用**有序集合**，member 为唯一租约 ID、**score 为该 member 自己的过期时间**；释放时按 member 精确删除，**不使用 `DECR`**
- **每个 member 独立过期**：每次获取先清理 score 已过期的 member；活动租约通过心跳只刷新**自己**的 member，因此长流式请求不会被误清，而崩溃遗留的 member 仍按自己的时间表回收
- 键 TTL 10 分钟只是粗粒度兜底，不承担正确性：遗留 member 由自身 score 回收，健康流量不会为它们续命
- `action=queue`：每 50ms 重试获取，超时则跳过该渠道
- `action=reject`：立即跳过该渠道
- Redis 故障时只依赖进程内租约表（已包含此前经 Redis 获取的租约），因此故障切换不会超发，并记录告警
- **同一渠道的多条 `concurrency` 规则合并为一次获取**：请求只占一个槽位，取所有规则中最低的 `limit`；存在 `reject` 规则时优先拒绝，否则保留 `queue` 语义（不会被降级成立即跳过）

**context_limit**

```json
{
  "max_context_tokens": 128000,
  "max_output_tokens": 4096
}
```

- 预估 prompt tokens + 输出预算；输出预算按 **用户指定值 → 渠道 `max_output_tokens` → 全局默认** 解析一次，**准入与转发复用同一结果**
- 输出预算必须**写入最终上游请求**：OpenAI 透传补 `max_tokens`，Gemini 写 `generationConfig.maxOutputTokens`，Claude 写 `max_tokens`；客户端已指定时以其为准
- **OpenAI 透传的"已指定"判定**：`max_tokens` 或 `max_completion_tokens` 中任一为**正整数**即视为已指定；`null` 视为未指定（补预算）；客户端只传 `max_completion_tokens` 时**不得**再注入 `max_tokens`，因为 o-series 模型拒绝该参数
- **embeddings 请求不预留输出预算**（不产生生成内容）
- **prompt tokens 从解析后的消息内容估算**，不使用原始 JSON 字节数：空白、转义与图片 base64 载荷都不得计入文本 token；图片按固定块计算；**工具定义的名称、描述与 input schema 同样计入**
- 同一渠道有多条 `context_limit` 规则时，**先确定最终输出预算，再用该预算检查每一条规则的 `max_context_tokens`**；逐条使用各自的 `max_output_tokens` 会让宽松规则掩盖严格规则
- 超过 `max_context_tokens` → 400 `context_limit_exceeded`，不转发
- token 预估用保守启发式：ASCII 约 4 字符/token，CJK 约 1 字符/token，再加每条消息的固定开销。**这是估算，不是精确分词**；规则目的是拦截明显超限的请求，不追求逐 token 精确。

**cooldown**

```json
{
  "consecutive_failures": 5,
  "failure_rate": 0.5,
  "min_requests": 10,
  "window_seconds": 60,
  "cooldown_seconds": 300,
  "max_cooldown_seconds": 600
}
```

- 触发条件（满足任一）：连续失败 ≥ `consecutive_failures`；窗口内请求数 ≥ `min_requests` 且失败率 ≥ `failure_rate`
- 冷却状态写 Redis：`rule:cooldown:{channel_id}`，TTL = `cooldown_seconds`
- 冷却到期后进入**半开**：允许 1 个探测请求；成功则关闭并清零，失败则重新打开，时长翻倍（上限 `max_cooldown_seconds`）
- **半开探测绑定请求身份**：只有被接纳为探测的那个请求，其结束事件（成功、失败或取消）才能改变熔断状态；其他在途请求的任何结局都不得释放、关闭或重新打开该探测。**探测取消后槽位空闲时同样如此**——旧的普通请求结束时不得改变状态，必须等待下一次探测
- **同一渠道的多条 `cooldown` 规则共享同一个熔断状态**，因此一次请求中所有规则**合并判定**：逐条评估会让第一条规则占住探测、第二条规则拒绝同一请求，导致渠道永久阻塞
- **结果上报时每条规则各自记账**：每条规则维护自己的连续失败计数与滑动窗口，按自己的阈值与窗口独立判定是否触发。**不能把多条规则按字段取极值合并**——「低失败率 + 高样本下限」与「高失败率 + 低样本下限」合并后会同时产生误触发与漏触发。任一规则触发即熔断，冷却时长取该规则的值
- **`client_gone` 不计为失败**；`incomplete` 计为失败；`done` 计为成功

**reject**

```json
{
  "status_code": 503,
  "message": "channel temporarily disabled by operator",
  "until": "2026-11-06T00:00:00Z"
}
```

- 手动"暂时返回报错"的开关
- `until` 为空表示一直生效直到规则被禁用
- 返回错误体按入口协议格式化；消息不包含上游内部信息

### 6.3 评估顺序与租约

```go
type Decision struct {
    Allowed     bool
    HardReject  bool
    Error       *GatewayError
    Lease       Lease       // 需要释放的占用（并发计数等）
}

func (e *Engine) Check(ctx context.Context, ch *Channel, req RequestMeta) Decision {
    // 1. time_window     （纯内存）
    // 2. reject          （纯内存）
    // 3. context_limit   （纯内存，硬拒绝）
    // 4. usage_percent   （读快照）
    // 5. concurrency     （Redis INCR，成功后持有 lease）
    // 6. cooldown        （读 Redis/本地缓存）
}
```

- **先便宜后昂贵**：纯内存规则在前，Redis 规则在后
- **并发租约最后获取**：前序规则跳过时不碰 Redis
- 一次尝试结束时，无论成功失败都调用 `lease.Release()`；`AttemptState.RuleLeases` 统一管理，避免泄漏
- 失败/成功结果通过 `Engine.Report(channelID, Outcome)` 上报，更新 cooldown 计数

### 6.4 与重试的关系

```
for tier := 0; tier <= maxTier; tier++ {
    ch, lease, err := SelectChannel(ctx, model, tier, engine, meta)
    if err == ErrTierExhausted {
        continue          // 本档全被规则跳过：直接降档，不算上游尝试
    }
    if err != nil {
        return err
    }
    outcome := doAttempt(ch, lease)
    engine.Report(ch.ID, outcome)
    lease.Release()

    if outcome.Success || !outcome.Retryable {
        return outcome
    }
    retryCount++
    if retryCount > maxRetries {
        return ErrChannelExhausted
    }
}
```

**规则**：

- 规则跳过 → 换渠道/降档，**不消耗 `max_retries`**
- 上游失败且可重试 → `retryCount++`，`tier++`
- 已开始向客户端输出 → 不可重试（见 [06-streaming.md](06-streaming.md)）

### 6.5 规则变更与审计

- 规则增删改：渠道 owner 或 admin
- 变更与 `audit_logs` 写入在**同一事务**
- 事务提交后 `NotifyChange()` 立即重建缓存
- 规则配置写入前做结构校验（`rule_type` 与 `config` schema 匹配），非法配置拒绝入库

## 7. 渠道健康状态

### 7.1 健康快照

每 60 秒从最近 5 分钟的 `usage_logs` 聚合每个渠道的成功率，写入进程内快照：

| 状态 | 条件 |
|---|---|
| `ok` | 成功率 ≥ 95% |
| `degraded` | 成功率 50%–95% |
| `down` | 成功率 < 50%，或 cooldown 处于打开状态 |
| `unknown` | 最近 5 分钟无请求 |

**这不是主动探测**——不额外发上游请求。目的是给管理面板和通知提供可观测性，不用来决定是否路由（路由由规则引擎负责）。

### 7.2 健康状态与前端

- `GET /api/channels` 返回每个渠道的 `health` 字段
- 前端每 30s 轮询一次（SSE 留作后续优化）
- 健康状态**不自动禁用渠道**；自动跳过由 `cooldown` 规则完成

### 7.3 上游额度快照

额度与健康状态是两条独立维度：健康状态来自本地请求统计，额度来自上游主动查询。渠道列表附带最近一次 `quota` 快照，Admin 可手动或按页批量刷新；列表读取本身不触发上游请求。

支持 OpenRouter、DeepSeek、Moonshot、new-api、sub2api 的余额/额度接口，以及 OpenAI 兼容速率限制响应头回退。未开启自定义查询时，OpenAI 官方与 Claude 渠道不主动查询额度；Gemini 不保证有可查询接口，上游未提供时显示“不支持”，不得用本地 token 用量冒充上游余额。

每个渠道可配置 `quota_config.enabled` 的自定义额度接口，优先于内置 provider，因此 OpenAI 官方、Claude 等协议也可展示自定义额度。支持 `declarative` 表单配置（GET/POST、静态头、JSON 请求体、无鉴权/渠道 Key/独立加密 Key、JSON Pointer 多额度项、除数和重置时间），以及 `script` 脚本配置（Goja 隔离执行、request + extractor、变量替换、模板与保存前测试）。脚本模板包含 Kimi、智谱、MiniMax、OpenCode Go、Ollama Cloud、MiMo 官方编程套餐，默认使用渠道 Key 请求官方额度域名；提取器可一次返回多个窗口。完整字段与校验见 [02-api-contract.md](02-api-contract.md#51-渠道管理admin)。关闭自定义查询后恢复内置识别，额度始终不参与调度、不自动禁用渠道，也不写 `usage_logs`。

`timeout_seconds` 控制单次 HTTP 超时；`refresh_interval_minutes>0` 时，Admin 打开渠道管理页后按各渠道 `checked_at` 判断是否到期，每 30 秒检查一次并批量强制刷新；页面隐藏时暂停，0 表示仅手动。自动刷新不弹通知，静默失败也不会立即重试，仍按 30 秒轮询节流；仍受进程内缓存、singleflight、批量并发 4 与总体超时约束。脚本草稿测试不落库、不更新缓存。

快照在进程内缓存：成功 5 分钟、错误 1 分钟、不支持 1 小时。额度查询失败只记录快照错误，**不影响路由、健康状态、自动禁用或 AI 请求**。接口与安全边界见 [02-api-contract.md](02-api-contract.md#51-渠道管理admin)。

## 8. 监控指标

| 指标 | 类型 | 说明 |
|---|---|---|
| `weirgate_channel_cache_age_seconds` | Gauge | 缓存构建至今的秒数 |
| `weirgate_channel_cache_rebuild_total` | Counter | 重建次数（按成功/失败分） |
| `weirgate_channel_select_total` | Counter | 调度次数（按 model 分） |
| `weirgate_channel_select_no_candidate_total` | Counter | 无可用渠道次数 |
| `weirgate_rule_filter_total` | Counter | 规则过滤次数（按 rule_type/action） |
| `weirgate_rule_cooldown_open` | Gauge | 当前冷却中的渠道数 |
| `weirgate_rule_concurrency_inflight` | Gauge | 各渠道活跃并发 |

**告警阈值**：

- `cache_age_seconds > 120` → 缓存重建卡住了
- `no_candidate_total` 5 分钟内 > 100 → 渠道配置有问题
- `rule_cooldown_open` 持续 5 分钟 > 0 → 上游持续故障

## 9. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 重建时持有锁，读路径等锁 | 请求延迟尖刺 | `atomic.Pointer`，不持锁 |
| 调度时查 DB | 每请求一次 DB 往返 | 只查缓存 |
| 规则跳过消耗重试次数 | 凌晨停用导致请求直接失败 | 规则跳过不增加 `tier`/`retryCount` |
| 并发租约获取后被其他规则跳过 | Redis 计数泄漏 | 并发规则最后评估；`AttemptState` 统一释放 |
| `client_gone` 计入失败率 | 客户端取消触发误熔断 | 结局分类后上报 |
| 权重全为 0 时 `rand.Intn(0)` | panic | 特殊处理为均等 |
| 冷却状态每请求查 Redis | 延迟增加 | 进程内缓存 + 5s 同步 |
| 归一化改变实际发给上游的模型名 | 上游 404 | 归一化只用于查找；映射单独处理 |
| `usage_percent` 快照过期仍按旧值熔断 | 统计故障导致全渠道停用 | 快照过期 fail-open + 告警 |
| 规则变更不写审计 | 共享池下无法追溯 | 与变更同事务写 `audit_logs` |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版，group 三元组，简单熔断） |
| 2026-11-05 | 收敛：去掉 group；加入 model_mapping、六类规则引擎、规则租约、健康快照 |
| 2026-11-08 | 按 PR #6 审核意见修正规则语义：并发改为租约成员集合记账并合并同渠道多条规则、半开探测被取消时释放占位、跨天窗口按开始日匹配星期、context_limit 区分输出额度来源并从解析内容估算 prompt |
| 2026-11-08 | 第二轮审核修复：探测绑定请求身份、多条冷却规则合并判定、合并并发规则保留 queue、租约不按时间清理、输出预算准入与转发共用、工具定义计入 prompt 估算 |
| 2026-11-08 | 第三轮审核修复：输出预算写入透传与 Gemini 请求、冷却上报评估全部规则、探测身份校验覆盖成功/失败、多条 context 规则共用最终预算、被拒绝的获取不再续期 Redis 键 |
| 2026-11-08 | 第四轮审核修复：冷却规则改为逐条独立记账（不按字段合并）、探测取消后空闲半开态忽略旧结果、`max_completion_tokens` 优先且 `null` 视为未指定、并发租约改为每 member 独立过期 + 心跳只续自己 |
| 2026-11-18 | M5：`usage_percent` 快照与渠道健康快照由 `usage` 包真实供给；补充 metric 维度说明 |
| 2026-11-27 | 新增上游额度快照：OpenRouter、DeepSeek、Moonshot、new-api、sub2api、响应头回退；进程内缓存，Admin 手动/批量刷新，不影响路由 |
| 2026-11-27 | 新增渠道自定义额度查询：GET/POST、三种鉴权、独立加密 Key、JSON Pointer 多额度项；优先于内置 provider，关闭后恢复原识别 |
| 2026-11-27 | 新增脚本额度模式、保存前草稿测试与面板按渠道间隔自动刷新；脚本 5 秒中断、HTTP 超时可配置 |
| 2026-11-28 | 自动额度刷新的静默失败按 30 秒轮询节流，不再立即重试 |
