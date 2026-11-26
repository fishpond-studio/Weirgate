# 07 · 用量统计

用量统计的核心难点不是写入，而是**聚合查询的性能**和**不丢数据**。本版本还多一个消费者：规则引擎的 `usage_percent`。

## 1. 写入路径

```
请求结束
   ↓
组装 UsageRecord（每个请求只组装一次）
   ↓
usageCh <- record        (buffered channel，容量 10000)
   ↓
后台消费者 goroutine
   ↓
攒够 100 条 或 每 500ms
   ↓
批量 INSERT
   ↓
失败 → 重试 3 次 → 落盘本地文件
```

### 1.1 每个请求只写一条

- 重试不产生多条记录；最终记录里的 `channel_id` 是最后一次尝试的渠道，`retry_count` 是重试次数
- 被规则跳过的渠道不写记录
- 管理端的渠道连通性测试（`POST /api/channels/:id/test`）**不写** `usage_logs`
- 鉴权失败、限流、请求体非法等**在 relay 之前**失败的请求不写记录（没有上游用量）；如需审计，由访问日志承担

### 1.2 为什么异步

同步写入会让每个请求多一次 DB 往返（约 1–5ms）。对于延迟敏感的网关，这个开销不可接受。

异步的代价是**可能丢数据**——进程崩溃时 channel 里的记录会丢失。权衡：丢几条用量记录，比每个请求多 5ms 延迟更可接受；再用批量写入 + 本地落盘兜底把概率降到极低。

```go
type Recorder struct {
    ch     chan UsageRecord
    store  Store
    logger *slog.Logger
}

func (r *Recorder) Enqueue(rec UsageRecord) {
    select {
    case r.ch <- rec:
    default:
        // channel 满了 → 丢弃并计数
        metrics.UsageDropped.Inc()
        r.logger.Warn("usage channel full, dropping record",
            "request_id", rec.RequestID)
    }
}
```

**注意**：channel 满时**丢弃而不是阻塞**。阻塞会让请求卡住，比丢数据更糟。

### 1.3 批量写入

```go
func (r *Recorder) Run(ctx context.Context) {
    ticker := time.NewTicker(500 * time.Millisecond)
    defer ticker.Stop()

    batch := make([]UsageRecord, 0, 100)

    flush := func() {
        if len(batch) == 0 {
            return
        }
        if err := r.store.InsertUsageLogs(ctx, batch); err != nil {
            r.logger.Error("insert usage logs failed", "err", err, "count", len(batch))
            r.fallbackToFile(batch)
        }
        batch = batch[:0]
    }

    for {
        select {
        case <-ctx.Done():
            flush()   // 退出前把剩余的刷掉
            return
        case rec := <-r.ch:
            batch = append(batch, rec)
            if len(batch) >= 100 {
                flush()
            }
        case <-ticker.C:
            flush()
        }
    }
}
```

批量 INSERT 的 SQL：

```sql
INSERT INTO usage_logs (
  request_id, user_id, token_id, channel_id, entry_protocol, kind,
  model, upstream_model, is_stream, prompt_tokens, completion_tokens,
  status_code, error_code, end_reason, latency_ms, first_token_ms,
  retry_count, upstream_error, created_at
) VALUES
  ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19),
  ($20,$21, ...)
ON CONFLICT (request_id, created_at) DO NOTHING
```

一次 100 行约 2–5ms，远快于 100 次单行插入。

**写入幂等**：迁移 `0003_usage_request_unique` 在 `(request_id, created_at)` 上建唯一索引
（分区表的唯一约束必须包含分区键，所以 `request_id` 与 `created_at` 成对）。建索引前先
`DELETE ... USING` 清理存量重复（每个键保留最小 `id`）——幂等化之前重试批次可能已写入重复行，
不去重会让 `CREATE UNIQUE INDEX` 失败、卡住启动。两条写入路径
（正常批量、恢复重放）都带 `ON CONFLICT DO NOTHING`：「INSERT 已提交但响应丢失」后的重试、
多实例并发重放同一份 fallback 文件，都不会重复计数。恢复路径的插入条数以
`RowsAffected` 为准，而不是「检查后认为缺失」的条数——先查后插在并发下会竞态。
注意 `ON CONFLICT` 不去重**同一条多行 INSERT 内部**的重复，恢复路径在 Go 侧先按
冲突键 `(request_id, created_at)` 做批内去重（`created_at` 取 `UnixMicro`，与 PG
`timestamptz` 的微秒精度一致）；只按 `request_id` 去重会误丢同 ID 不同时刻的合法行。

### 1.4 落盘兜底

DB 写入失败时，把记录写到本地文件：

```go
func (r *Recorder) fallbackToFile(batch []UsageRecord) {
    path := fmt.Sprintf("/var/lib/weirgate/usage-fallback-%d.jsonl", time.Now().Unix())
    f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
    if err != nil {
        r.logger.Error("fallback to file failed", "err", err)
        return
    }
    defer f.Close()

    enc := json.NewEncoder(f)
    for _, rec := range batch {
        if err := enc.Encode(rec); err != nil {
            r.logger.Error("encode fallback record failed", "err", err)
            return
        }
    }
}
```

**恢复任务**：启动时扫描 fallback 文件，尝试重新写入 DB，成功后删除文件。重放走
`ON CONFLICT DO NOTHING` 幂等写入（见 1.3），并发重放也不会重复计数。明细重放成功后
还要对文件内记录的时间范围补跑小时聚合（`AggregateRange`）；**聚合失败时文件保留**，
等下次启动重试——否则明细已入库、文件被删，旧小时桶在 `usage_hourly` 里永久缺失。
重放本身幂等，重试不会重复计数。

**注意**：落盘也可能失败（磁盘满）。这时只能记日志并放弃——不要让网关因为统计失败而不可用。

## 2. 查询路径

### 2.1 权限范围

所有查询都接受一个 `scopeUserID`：

- 普通用户：强制 `scopeUserID = 当前用户 ID`，忽略客户端传的 `user_id`
- admin：`scopeUserID = 0` 表示全量；传了 `user_id` 则按该用户过滤

**这条规则在 handler 层强制注入，不能依赖前端传参。**

### 2.2 汇总查询

```go
func (s *Store) UsageSummary(
    ctx context.Context,
    start, end time.Time,
    groupBy string,
    scopeUserID int64,
) (*SummaryResult, error) {
    // groupBy 白名单校验，防 SQL 注入
    columns := map[string]string{
        "model":          "model",
        "channel":        "channel_id",
        "user":           "user_id",
        "entry_protocol": "entry_protocol",
        "kind":           "kind",
    }
    col, ok := columns[groupBy]
    if !ok {
        return nil, ErrInvalidGroupBy
    }

    query := fmt.Sprintf(`
        SELECT
          %s AS key,
          count(*) AS requests,
          coalesce(sum(prompt_tokens), 0) AS prompt_tokens,
          coalesce(sum(completion_tokens), 0) AS completion_tokens,
          count(*) FILTER (WHERE status_code >= 400 OR end_reason IN ('error', 'incomplete')) AS errors,
          coalesce(avg(latency_ms), 0) AS avg_latency_ms
        FROM usage_logs
        WHERE created_at >= $1 AND created_at < $2
          AND ($3 = 0 OR user_id = $3)
        GROUP BY %s
        ORDER BY requests DESC
        LIMIT 100
    `, col, col)

    // ... 执行并组装结果
}
```

**注意**：`groupBy` 必须先映射到固定列名，不能直接拼用户输入。

**错误口径**：`errors` 统计 `status_code >= 400` 或 `end_reason` 为 `error` / `incomplete` 的请求；`client_gone` 不计为错误——即使非流式路径下客户端断开会产生传输层 499 状态码，也按 `end_reason` 排除。这样流式响应"HTTP 200 但中途出错"也能被仪表盘看见。

### 2.3 时间序列

```go
func (s *Store) UsageTimeseries(ctx, start, end, interval, model, channelID, scopeUserID) {
    switch interval {
    case "hour":
        // 已完成的整点读 usage_hourly；当前小时回落明细表
        return s.timeseriesHybrid(ctx, start, end, "hour", ...)
    case "day":
        // 已完成的天由 usage_hourly 聚合；当前天回落明细表
        return s.timeseriesHybrid(ctx, start, end, "day", ...)
    default:
        return nil, ErrInvalidInterval
    }
}
```

**数据源选择**：

| 范围 | 数据源 |
|---|---|
| 已完成的整点 | `usage_hourly` |
| 当前小时 | `usage_logs` |
| 已完成的天 | `usage_hourly` 按天聚合 |
| 当前天 | `usage_logs` |

边界必须精确：`usage_hourly` 的 bucket 是 `date_trunc('hour', created_at)`；查询范围包含当前小时时，不能用预聚合数据替代。

**时区**：预聚合与 timeseries 查询都在固定 `timezone = 'UTC'` 的连接上执行，bucket 始终按 UTC 对齐，不受 PG 服务器时区影响；`day` 即 UTC 自然日。

**用户过滤的例外**：`usage_hourly` 没有 user 维度。`scopeUserID != 0` 时，仅当查询范围内的渠道都只被该用户使用过，历史部分才读 `usage_hourly`；否则整个范围回落明细表，保证普通用户看不到他人流量。共享池下这是正确性优先的取舍。

**无渠道行也要参与独占判定**：小时聚合把 `NULL` 渠道折叠成 `channel_id = 0`（见 3.1），所以独占检查必须用 `coalesce(channel_id, 0)` 把无渠道行归入 0 号组一起判定，而不是 `channel_id IS NOT NULL` 跳过它们。否则他人的无渠道流量会落进 0 号桶，被任意 scoped 用户的历史快路径读到——泄漏他人用量。渠道 ID 从 1 起，0 永远不是真实渠道，折叠不会与真实渠道混淆。

### 2.4 明细查询

```go
func (s *Store) UsageLogs(ctx context.Context, filter UsageLogFilter) ([]UsageLog, int64, error) {
    // 1. 先查总数
    // 2. 再查分页数据
    // 3. 两个查询共享相同的 WHERE 条件
}
```

支持过滤：`start/end`、`request_id`、`model`、`channel_id`、`status`（success/error）、`scopeUserID`。

**分页**：用 `OFFSET/LIMIT`。数据量大时再改 keyset 分页（`WHERE id < last_id`），本期不做。

## 3. 预聚合

### 3.1 usage_hourly

从第一版启用。聚合任务每分钟跑一次，把**上一个完整小时**的数据汇总进来：

```sql
INSERT INTO usage_hourly (
  bucket, model, channel_id, entry_protocol, kind,
  requests, prompt_tokens, completion_tokens,
  errors, latency_sum_ms, latency_count
)
SELECT
  date_trunc('hour', created_at) AS bucket,
  model, channel_id, entry_protocol, kind,
  count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  count(*) FILTER (WHERE status_code >= 400 OR end_reason IN ('error', 'incomplete')),
  coalesce(sum(latency_ms), 0),
  count(latency_ms)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY 1, 2, 3, 4, 5
ON CONFLICT (bucket, model, channel_id, entry_protocol, kind) DO UPDATE SET
  requests          = EXCLUDED.requests,
  prompt_tokens     = EXCLUDED.prompt_tokens,
  completion_tokens = EXCLUDED.completion_tokens,
  errors            = EXCLUDED.errors,
  latency_sum_ms    = EXCLUDED.latency_sum_ms,
  latency_count     = EXCLUDED.latency_count;
```

**幂等性**：`ON CONFLICT DO UPDATE` 用 `EXCLUDED` 覆盖，不是累加；重复跑不会重复计数。

**延迟数据**：异步写入可能让某条记录晚于聚合任务到达。聚合任务每次回看**上一个小时和上上个小时**（两小时窗口），用覆盖写修正迟到数据。更早的迟到记录概率极低，接受误差。

**聚合失败不能留永久空洞**：固定两小时回看只在「失败很快恢复」时够用。若插入正常但聚合持续失败超过两小时（或失败跨越进程重启），更早的小时桶会永久缺失，admin timeseries 静默少计（summary/logs 读明细表，不受影响）。两道防线：

- **失败水位线（运行期）**：`Aggregator` 记住最近一次失败窗口的起点 `pendingFrom`；每次聚合取 `min(当前整点-2h, pendingFrom)`，失败就保留水位线、成功才清零。于是任意时长的运行期故障，恢复后都能在一轮里把积压区间整段补回（区间上界受保留期约束）。
- **启动缺口探测（跨重启）**：内存水位线不跨重启。`Run` 启动时先调 `UsageHourlyGapStart`——只读比对每个整点的明细 `count(*)` 与 `usage_hourly` 的 `sum(requests)`，返回最早一个缺失或 stale（迟到数据 arriving 后未再聚合）的桶；有缺口就把它种进 `pendingFrom`，随后第一轮聚合即补齐。探测失败只记日志、退回两小时窗口，不阻塞启动。这是「定位缺口 + 覆盖写修复」，不是每次启动全量重建（避免写放大）。

### 3.2 查询当前小时

当前小时还没聚合，必须读明细表。实现上按 bucket 边界拆分查询：

```go
func (s *Store) timeseriesHybrid(ctx, start, end, trunc, ...) {
    now := time.Now().UTC()
    currentBucket := now.Truncate(time.Hour)
    if trunc == "day" {
        currentBucket = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
    }

    // 1. [start, min(end, currentBucket)) 读 usage_hourly
    // 2. [max(start, currentBucket), end) 读 usage_logs
    // 3. 合并相同 bucket 的结果
}
```

## 4. 为规则引擎提供用量快照

`usage_percent` 规则需要"某渠道在日/周/月周期内的用量"。这部分由 `usage` 包计算，`rules` 包通过接口读取，避免循环依赖。

```go
// internal/rules/usage_provider.go
type UsageProvider interface {
    // ChannelUsage 返回指定渠道、模型、基准与周期的已用量和快照时间。
    // model 仅在 basis=channel_model 时参与统计；metric 为 tokens/requests；
    // timezone 决定周期边界。
    ChannelUsage(channelID int64, model, basis, period, metric, timezone string, now time.Time) (used int64, updatedAt time.Time, ok bool)
}
```

`usage` 包实现该接口，并在内存中维护快照：

```go
type UsageSnapshot struct {
    // key: channelID|basis|model|period|metric|timezone
    items   map[string]UsageItem
    builtAt time.Time
}

var snapshot atomic.Pointer[UsageSnapshot]
```

**刷新频率**：60 秒。SQL 示例（`basis=channel_total`、`metric=tokens`、`period=day`）：

```sql
SELECT
  channel_id,
  coalesce(sum(prompt_tokens + completion_tokens), 0) AS used
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY channel_id;
```

- `basis=channel_total`：按渠道汇总，不加模型条件
- `basis=channel_model`：在上面的 SQL 基础上加 `AND model = $3`，快照 key 也带 model
- `basis=custom`：分母用规则里的 `baseline`，`used` 仍按上述维度统计
- `metric=tokens`（默认）：`used = sum(prompt_tokens + completion_tokens)`；`metric=requests`：`used = count(*)`
- `period` 按配置时区的自然日/周/月开始时间计算

**刷新范围**：快照任务从渠道缓存读取所有启用的 `usage_percent` 规则，只对实际出现的
`(basis, period, metric, timezone)` 维度组合执行聚合 SQL（每种组合一条 GROUP BY 查询），
避免对全渠道 × 全维度做无谓扫描。规则删除后对应快照条目在下一轮刷新时消失。

**快照过期**：`rules` 读取时若 `now - updatedAt > 5min`，该规则**放行并告警**（fail-open）。统计故障不应导致所有渠道被熔断。

**为什么不用实时查询**：`usage_percent` 是分钟级精度就够的准入判断；每请求查一次聚合 SQL 会打爆 DB。60 秒快照是刻意的取舍。

## 5. 分区管理

```go
func (m *PartitionManager) Run(ctx context.Context) {
    m.ensurePartitions(ctx)   // 启动时立即执行

    ticker := time.NewTicker(24 * time.Hour)
    defer ticker.Stop()
    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            m.ensurePartitions(ctx)
            m.dropOldPartitions(ctx)
        }
    }
}
```

- 启动时确保当前月和后两个月分区存在
- `CREATE TABLE IF NOT EXISTS ... PARTITION OF` 幂等
- 保留 90 天（`usage.retain_days` 可配）：对整月早于 cutoff 的分区执行 `DROP TABLE`
- **DEFAULT 分区按行过期**：落在所有月分区之外的记录（如恢复的超旧数据）进 `usage_logs_default`，
  该分区永不 DROP；清理任务随后按同一 cutoff 逐行 `DELETE` 其中的过期记录，保证 retain_days 不留死角
- `DROP TABLE` 分区**不可逆**，执行前确认不需要归档
- **`usage_hourly` 不参与保留清理**：`DROP TABLE` 只删 `usage_logs` 明细分区，预聚合 bucket 永久保留（每渠道×模型×小时一行，体量可忽略）。因此查询范围超出 `usage.retain_days` 时，timeseries（读 `usage_hourly`）仍有数据，而 summary / logs（读明细表）没有——两者口径不一致是预期行为，不是数据丢失

## 6. 监控指标

| 指标 | 类型 | 说明 |
|---|---|---|
| `weirgate_usage_records_total` | Counter | 已记录的总数 |
| `weirgate_usage_dropped_total` | Counter | 因 channel 满而丢弃的数量 |
| `weirgate_usage_batch_flush_total` | Counter | 批量写入次数（按成功/失败分） |
| `weirgate_usage_batch_size` | Histogram | 每批的行数分布 |
| `weirgate_usage_fallback_file_total` | Counter | 落盘兜底次数 |
| `weirgate_usage_aggregate_total` | Counter | 预聚合任务次数（按成功/失败分） |
| `weirgate_usage_snapshot_age_seconds` | Gauge | `usage_percent` 快照年龄 |
| `weirgate_data_dir_writable` | Gauge | 数据目录是否可写（1/0，启动写探测置位） |

**告警阈值**：

- `data_dir_writable == 0` → 数据目录不可用，落盘兜底已失效（Critical；此时 `fallback_file_total` 不会动，必须靠这条发现）
- `usage_dropped_total > 0` 持续 5 分钟 → channel 容量不足或 DB 太慢
- `usage_batch_flush_total{status="error"} > 0` → DB 写入有问题
- `usage_fallback_file_total > 0` → 已进入降级模式
- `usage_snapshot_age_seconds > 300` → `usage_percent` 规则已 fail-open

## 7. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 同步写 usage_logs | 每请求 +5ms 延迟 | 异步 channel |
| channel 满时阻塞 | 请求卡住 | 丢弃 + 计数 |
| `groupBy` 直接拼 SQL | SQL 注入 | 白名单映射到固定列名 |
| 每个重试写一条记录 | 用量虚高 | 每请求只写一条，`retry_count` 记次数 |
| 聚合任务只回看一小时 | 迟到数据丢失 | 回看两小时，覆盖写 |
| 聚合任务用累加而不是覆盖 | 重复跑数据虚高 | `ON CONFLICT DO UPDATE` + `EXCLUDED` |
| 聚合失败超回看窗口 / 跨重启 | 小时桶永久缺失、timeseries 少计 | 失败水位线 + 启动缺口探测补跑 |
| 独占检查跳过 NULL 渠道 | 他人无渠道流量泄漏进历史快路径 | `coalesce(channel_id,0)` 与聚合同口径分组 |
| 查询当前小时却读 `usage_hourly` | 数据缺失 | 边界拆分，当前 bucket 读明细 |
| `usage_percent` 每请求查聚合 SQL | DB 被打爆 | 60s 内存快照 |
| 快照过期仍按旧值熔断 | 统计故障导致全渠道停用 | fail-open + 告警 |
| 普通用户查询不带 user_id | 越权看到他人用量 | handler 强制注入 |
| `DROP PARTITION` 前没归档 | 数据永久丢失 | 先导出再删 |
| 落盘文件不清理 | 磁盘占满 | 恢复后删除 |
| 提交成功但响应丢失后重试 | 用量翻倍 | 唯一索引 + `ON CONFLICT DO NOTHING` |
| 恢复时先查存在再插入 | 并发重放竞态重复 | 直接幂等插入，以 `RowsAffected` 计数 |
| 明细重放成功但聚合失败就删文件 | 旧小时桶永久缺失 | 文件保留到聚合也成功 |
| 停机先停 recorder 再等 handler | 尾部请求用量丢失 | 等活跃 handler 排空（有界宽限）再停 |

## 8. 渠道健康快照

`usage` 包同时维护渠道健康快照（供 `GET /api/channels` 的 `health` 字段使用，见
[04-channel-scheduling.md](04-channel-scheduling.md#7-渠道健康状态)）：每 60 秒对最近
`channel.health_window`（默认 5 分钟）的 `usage_logs` 按渠道聚合成功率：

- 成功率 = 非错误请求数 / 总请求数；错误口径与 summary 相同（`status_code >= 400` 或 `end_reason IN ('error','incomplete')`，`client_gone` 一律排除）
- `ok` ≥ 95%，`degraded` 50%–95%，`down` < 50%；窗口内无请求为 `unknown`
- cooldown 打开的渠道强制为 `down`（由 rules 引擎提供打开状态；该状态只读本机内存、不查 Redis，其他实例打开的熔断在下一次请求准入同步时收敛）
- 健康只用于展示与通知，不参与路由决策

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：7 表、usage_hourly 按阈值启用） |
| 2026-11-05 | 收敛：预聚合默认启用、每请求一条记录、权限范围、usage_percent 快照供给、迟到数据修正 |
| 2026-11-18 | M5 落地：UsageProvider 增加 metric 维度；快照按启用规则的维度组合刷新；补充渠道健康快照的统计口径；落盘目录由 `WEIRGATE_DATA_DIR` 配置 |
| 2026-11-22 | PR #7 评审修正：明确 `usage_hourly` 不随 retain_days 清理（timeseries 与 summary/logs 超保留期口径不一致属预期）；健康快照的熔断状态改为本机内存视图 |
| 2026-11-23 | PR #7 二轮评审修正：写入幂等化（迁移 0003 唯一索引 + `ON CONFLICT DO NOTHING`，恢复计数以 `RowsAffected` 为准）；DEFAULT 分区按行过期；聚合失败保留 fallback 文件；停机等活跃 handler 排空后再停 recorder |
| 2026-11-24 | PR #7 三轮评审修正：迁移 0003 建索引前先清理存量重复（保留最小 id）；批内去重改按冲突键 `(request_id, created_at)`（微秒精度） |
| 2026-11-24 | PR #7 四轮评审修正：用户级 timeseries 独占检查把 NULL 渠道按 `coalesce(channel_id,0)` 归组（与小时聚合同口径），杜绝他人无渠道流量泄漏；聚合增加失败水位线 + 启动缺口探测（`UsageHourlyGapStart`），修复超两小时故障 / 跨重启留下的小时桶永久空洞 |
| 2026-11-27 | PR #13 复审修正：新增 `weirgate_data_dir_writable` gauge（启动写探测置位）与对应 Critical 告警阈值——数据目录不可用时 `fallback_file_total` 恒为 0，原有告警覆盖不到该场景 |
