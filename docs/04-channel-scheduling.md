# 04 · 渠道调度

渠道调度是网关最核心的性能路径——每次请求至少执行一次。

## 1. 数据流

```
数据库                      进程内缓存                    请求路径
─────────────────────────────────────────────────────────────────
channels ─┐
          ├─→ ChannelCache ──(atomic.Pointer)──→ SelectChannel
abilities ┘       ↑                                    ↓
                  │                              加权随机
            每 30s 重建                              ↓
                                              *Channel（完整信息）
```

**关键**：请求路径**不查 DB**。所有渠道信息来自进程内缓存。

## 2. 缓存结构

```go
type ChannelCache struct {
    // group → model → 按优先级降序排列的渠道 ID 列表
    // 同一优先级内的渠道按 weight 降序（便于加权抽样）
    byGroupModel map[string]map[string][]int64

    // channel ID → 完整渠道信息（含解密后的 API Key）
    byID map[int64]*Channel

    // 缓存构建时间，用于监控
    builtAt time.Time
}

type Channel struct {
    ID        int64
    Name      string
    Protocol  Protocol
    BaseURL   string
    APIKey    string        // 已解密
    Models    []string
    GroupName string
    Priority  int64
    Weight    int
    Status    int
}

var current atomic.Pointer[ChannelCache]

func Get() *ChannelCache {
    return current.Load()
}
```

**为什么 `byGroupModel` 存 `[]int64` 而不是 `[]*Channel`**

- 减少指针间接层，缓存更紧凑
- 重建时可以先构建 ID 列表再统一填充 `byID`，避免重复
- 但调度时需要 `byID[id]` 查一次，多一次 map 查找（可忽略）

**为什么用 `atomic.Pointer` 而不是 `sync.RWMutex`**

- 读路径零锁开销（`atomic.Load` 是一条 CPU 指令）
- 写路径是整体替换，不需要细粒度锁
- 读者要么看到完整旧版本，要么看到完整新版本，**不存在中间态**

## 3. 缓存重建

```go
func (s *CacheManager) rebuild(ctx context.Context) error {
    // 1. 一次性查出所有启用的渠道
    channels, err := s.store.ListEnabledChannels(ctx)
    if err != nil {
        return err
    }

    // 2. 构建 byID
    byID := make(map[int64]*Channel, len(channels))
    for _, ch := range channels {
        byID[ch.ID] = ch
    }

    // 3. 一次性查出所有启用的 abilities
    abilities, err := s.store.ListEnabledAbilities(ctx)
    if err != nil {
        return err
    }

    // 4. 构建 byGroupModel
    byGroupModel := make(map[string]map[string][]int64)
    for _, ab := range abilities {
        ch, ok := byID[ab.ChannelID]
        if !ok {
            continue // 渠道不存在或已禁用，跳过
        }
        if byGroupModel[ab.GroupName] == nil {
            byGroupModel[ab.GroupName] = make(map[string][]int64)
        }
        byGroupModel[ab.GroupName][ab.Model] = append(
            byGroupModel[ab.GroupName][ab.Model], ab.ChannelID)
    }

    // 5. 按优先级降序排序（同优先级内按 weight 降序）
    for _, models := range byGroupModel {
        for _, ids := range models {
            sort.SliceStable(ids, func(i, j int) bool {
                a, b := byID[ids[i]], byID[ids[j]]
                if a.Priority != b.Priority {
                    return a.Priority > b.Priority
                }
                return a.Weight > b.Weight
            })
        }
    }

    // 6. 原子替换
    current.Store(&ChannelCache{
        byGroupModel: byGroupModel,
        byID:         byID,
        builtAt:      time.Now(),
    })

    return nil
}
```

**重建的并发安全**：

- 重建期间读者继续使用旧缓存，不受影响
- 多个重建同时发生（定时器 + 手动触发）时，后写的覆盖先写的——结果一致，无害
- **不持有任何锁**，不需要 `defer unlock`

**重建频率**：30 秒。这个间隔是权衡：

- 太短 → DB 压力大（每次全表查）
- 太长 → 渠道变更生效慢

渠道数 < 1000 时，一次全量重建约 5–20ms，30s 间隔下 DB 压力可忽略。

**手动触发**：管理接口修改渠道后，立即调用 `rebuild`（不等 30s）。用一个 `chan struct{}` 通知后台 goroutine：

```go
type CacheManager struct {
    trigger chan struct{}
    // ...
}

func (m *CacheManager) NotifyChange() {
    select {
    case m.trigger <- struct{}{}:
    default: // 已有待处理的通知，不重复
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

## 4. 调度算法

### 4.1 优先级降级

```
候选渠道（按优先级降序）：
  Priority 10: ch1(weight=100), ch2(weight=50)
  Priority 5:  ch3(weight=100)
  Priority 0:  ch4(weight=0)

Retry=0 → 只用 Priority 10 的渠道（ch1 或 ch2，按权重随机）
Retry=1 → 只用 Priority 5 的渠道（ch3）
Retry=2 → 只用 Priority 0 的渠道（ch4）
Retry=3 → 所有优先级已用完，返回错误
```

**语义**：`priority` 是"第几档"，`retry` 是"降到第几档"。这保证高优先级渠道优先，且失败时才降级。

### 4.2 加权随机

同一优先级内的多个渠道按 `weight` 抽样：

```go
func selectByWeight(channels []*Channel) *Channel {
    // 1. 计算总权重
    sumWeight := 0
    for _, ch := range channels {
        sumWeight += ch.Weight
    }

    // 2. 处理权重全为 0 的情况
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

    // 3. 随机抽样
    totalWeight := sumWeight * smoothingFactor
    r := rand.Intn(totalWeight)
    for _, ch := range channels {
        r -= ch.Weight*smoothingFactor + smoothingAdjustment
        if r < 0 {
            return ch
        }
    }

    // 理论不可达（浮点/整数问题兜底）
    return channels[len(channels)-1]
}
```

**为什么要 `smoothingFactor` 和 `smoothingAdjustment`**

这是从 new-api 抄的细节，解决两个问题：

| 场景 | 问题 | 解决 |
|---|---|---|
| 所有 weight=0 | 总权重为 0，无法抽样 | 每渠道有效权重设为 100（均等） |
| 平均权重 < 10 | 低权重渠道几乎抽不到（例如 weight=1 在总权重 1000 中只占 0.1%） | 整体放大 100 倍，让相对比例保持不变但精度更高 |

**示例**：

```
渠道 A: weight=1, B: weight=2, C: weight=3
平均 = 2 < 10 → smoothingFactor = 100
有效权重: A=100, B=200, C=300，总 600
A 被抽中的概率 = 100/600 = 16.7%（与 1/6 相同）
```

放大前后**概率不变**，只是让整数运算的精度更细。

### 4.3 完整调度流程

```go
func SelectChannel(
    group string,
    model string,
    retry int,
) (*Channel, error) {
    cache := current.Load()

    // 1. 查候选渠道 ID
    ids := cache.byGroupModel[group][model]
    if len(ids) == 0 {
        return nil, ErrModelNotFound
    }

    // 2. 按 priority 分组（ids 已按 priority 降序）
    var priorities []int64
    var lastPriority int64 = math.MinInt64
    for _, id := range ids {
        ch := cache.byID[id]
        if ch.Priority != lastPriority {
            priorities = append(priorities, ch.Priority)
            lastPriority = ch.Priority
        }
    }

    // 3. retry 决定用第几档
    if retry >= len(priorities) {
        return nil, ErrChannelExhausted
    }
    targetPriority := priorities[retry]

    // 4. 收集该档位的所有渠道
    var candidates []*Channel
    for _, id := range ids {
        ch := cache.byID[id]
        if ch.Priority == targetPriority {
            candidates = append(candidates, ch)
        }
    }
    if len(candidates) == 0 {
        return nil, ErrChannelExhausted
    }

    // 5. 加权随机
    return selectByWeight(candidates), nil
}
```

**复杂度**：

- 步骤 2：O(n)，n = 该模型下的渠道数
- 步骤 4：O(n)
- 步骤 5：O(m)，m = 该档位下的渠道数

n 通常 < 20，所以整体是微秒级。

**优化空间**（如果 n 很大）：

预计算每个 `(group, model, priority)` 的渠道列表，缓存到 `map[group][model]map[priority][]int64`。这样步骤 2/4 变成 O(1)。**渠道数 < 500 时不需要**。

## 5. 模型名归一化

客户端传的模型名可能与渠道声明的不同。归一化流程：

```
客户端 model
    ↓
1. 精确匹配 abilities 里的 model
    ↓ 命中 → 使用
    ↓ 未命中
2. 归一化后匹配（去空格、转小写、去版本后缀）
    ↓ 命中 → 使用
    ↓ 未命中
3. 查 model_alias 配置（若配置了别名映射）
    ↓ 命中 → 使用
    ↓ 未命中
返回 model_not_found
```

**归一化规则**（`protocol/dto/normalize.go`）：

```go
func NormalizeModelName(s string) string {
    s = strings.TrimSpace(s)
    s = strings.ToLower(s)
    // 去掉常见的版本后缀，如 "gpt-4o-2024-08-06" → "gpt-4o"
    // 注意：只去掉日期型后缀，不去掉语义型后缀（如 "-mini"）
    if m := dateSuffixRe.FindString(s); m != "" {
        s = strings.TrimSuffix(s, m)
    }
    return s
}
```

**注意**：归一化只用于**查找**，不改变实际发给上游的模型名。上游收到的是渠道配置里声明的那个名字。

## 6. 渠道健康与熔断

### 6.1 健康状态

```go
type HealthState struct {
    ConsecutiveFailures int
    LastFailureAt       time.Time
    CircuitOpen         bool      // 熔断是否打开
    CircuitOpenUntil    time.Time // 熔断到期时间
}
```

存储在 Redis：

```
HSET health:{channel_id} failures <n> last_failure_at <ts> circuit_open <0|1> circuit_open_until <ts>
EXPIRE health:{channel_id} 3600
```

### 6.2 熔断规则

| 条件 | 动作 |
|---|---|
| 连续失败 ≥ 5 次 | 打开熔断，持续 60s |
| 熔断期间 | 调度时跳过该渠道 |
| 熔断到期 | 半开状态：允许 1 个请求试探 |
| 试探成功 | 关闭熔断，清零计数 |
| 试探失败 | 重新打开熔断，持续时间翻倍（最多 10 分钟） |

**为什么要熔断**

如果上游持续故障，不熔断会导致每个请求都重试到坏渠道，浪费 1–2 次重试预算。熔断后请求直接走备用渠道，降低延迟。

### 6.3 与调度的集成

```go
func SelectChannel(group, model string, retry int) (*Channel, error) {
    // ... 前面的步骤 ...

    // 过滤掉熔断中的渠道
    candidates = lo.Filter(candidates, func(ch *Channel, _ int) bool {
        return !health.IsCircuitOpen(ch.ID)
    })

    if len(candidates) == 0 {
        // 该档位所有渠道都熔断，降级到下一档
        return nil, ErrChannelExhausted
    }
    // ...
}
```

**注意**：熔断状态存在 Redis，每次调度查一次 Redis 会增加延迟（约 0.1–0.5ms）。

**优化**：把熔断状态也放进进程内缓存，每 5 秒同步一次 Redis。牺牲 5 秒的一致性换取性能。

```go
type ChannelCache struct {
    // ...
    circuitOpen map[int64]bool  // 熔断中的渠道
}
```

## 7. 监控指标

| 指标 | 类型 | 说明 |
|---|---|---|
| `weirgate_channel_cache_age_seconds` | Gauge | 缓存构建至今的秒数 |
| `weirgate_channel_cache_rebuild_total` | Counter | 重建次数（按成功/失败分） |
| `weirgate_channel_select_total` | Counter | 调度次数（按 group/model 分） |
| `weirgate_channel_select_no_candidate_total` | Counter | 无可用渠道次数 |
| `weirgate_channel_circuit_open` | Gauge | 当前熔断中的渠道数 |

**告警阈值**：

- `cache_age_seconds > 120` → 缓存重建卡住了
- `no_candidate_total` 5 分钟内 > 100 → 渠道配置有问题
- `circuit_open > 0` 持续 5 分钟 → 上游持续故障

## 8. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 重建时持有锁，读路径等锁 | 请求延迟尖刺 | 用 `atomic.Pointer`，不持锁 |
| 调度时查 DB | 每请求一次 DB 往返，延迟 +5ms | 只查缓存 |
| `retry` 超过优先级档数 | 返回空指针 panic | 显式检查 `retry >= len(priorities)` |
| 权重全为 0 时 `rand.Intn(0)` | panic | 特殊处理为均等 |
| 熔断状态每请求查 Redis | 延迟增加 | 缓存到进程内，5s 同步 |
| 归一化改变实际发给上游的模型名 | 上游 404 | 归一化只用于查找 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
