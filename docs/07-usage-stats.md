# 07 · 用量统计

用量统计的核心难点不是写入，而是**聚合查询的性能**和**不丢数据**。

## 1. 写入路径

```
请求结束
   ↓
组装 UsageRecord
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

### 为什么异步

同步写入会让每个请求多一次 DB 往返（约 1–5ms）。对于延迟敏感的网关，这个开销不可接受。

异步的代价是**可能丢数据**——进程崩溃时 channel 里的记录会丢失。权衡：

- 丢几条用量记录，比每个请求多 5ms 延迟更可接受
- 通过批量写入 + 本地落盘兜底，把丢失概率降到极低

### 实现

```go
type Recorder struct {
    ch      chan UsageRecord
    store   Store
    logger  *slog.Logger
}

func NewRecorder(store Store, logger *slog.Logger) *Recorder {
    r := &Recorder{
        ch:     make(chan UsageRecord, 10000),
        store:  store,
        logger: logger,
    }
    return r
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

### 批量写入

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
            flush()  // 退出前把剩余的刷掉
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

**批量 INSERT 的 SQL**：

```sql
INSERT INTO usage_logs (
  request_id, user_id, token_id, channel_id, protocol, model,
  is_stream, prompt_tokens, completion_tokens, status_code,
  end_reason, latency_ms, first_token_ms, upstream_error, created_at
) VALUES
  ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15),
  ($16,$17, ...)
```

一次 100 行约 2–5ms，远快于 100 次单行插入（约 100–300ms）。

### 落盘兜底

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

**恢复任务**：启动时扫描 fallback 文件，尝试重新写入 DB，成功后删除文件。

**注意**：落盘也可能失败（磁盘满）。这时只能记日志并放弃——不要让网关因为统计失败而不可用。

## 2. 查询路径

### 2.1 汇总查询

```go
func (s *Store) UsageSummary(
    ctx context.Context,
    start, end time.Time,
    groupBy string,
) (*SummaryResult, error) {
    // groupBy 白名单校验，防 SQL 注入
    valid := map[string]bool{"model": true, "channel": true, "user": true, "protocol": true}
    if !valid[groupBy] {
        return nil, ErrInvalidGroupBy
    }

    query := fmt.Sprintf(`
        SELECT
          %s AS key,
          count(*) AS requests,
          coalesce(sum(prompt_tokens), 0) AS prompt_tokens,
          coalesce(sum(completion_tokens), 0) AS completion_tokens,
          count(*) FILTER (WHERE status_code >= 400) AS errors,
          coalesce(avg(latency_ms), 0) AS avg_latency_ms
        FROM usage_logs
        WHERE created_at >= $1 AND created_at < $2
        GROUP BY %s
        ORDER BY requests DESC
        LIMIT 100
    `, groupBy, groupBy)

    // ... 执行并组装结果
}
```

**注意**：`groupBy` 必须用白名单，不能直接拼用户输入。

### 2.2 时间序列

```go
func (s *Store) UsageTimeseries(
    ctx context.Context,
    start, end time.Time,
    interval string,
    model string,
) ([]TimeseriesPoint, error) {
    var trunc string
    switch interval {
    case "hour":
        trunc = "hour"
    case "day":
        trunc = "day"
    default:
        return nil, ErrInvalidInterval
    }

    query := fmt.Sprintf(`
        SELECT
          date_trunc('%s', created_at) AS bucket,
          count(*) AS requests,
          coalesce(sum(prompt_tokens), 0) AS prompt_tokens,
          coalesce(sum(completion_tokens), 0) AS completion_tokens,
          count(*) FILTER (WHERE status_code >= 400) AS errors
        FROM usage_logs
        WHERE created_at >= $1 AND created_at < $2
          AND ($3 = '' OR model = $3)
        GROUP BY bucket
        ORDER BY bucket
    `, trunc)

    // ...
}
```

**性能注意**：按 `hour` 聚合 7 天的数据，如果每天 100 万请求，要扫 700 万行。这时应该读 `usage_hourly` 预聚合表。

### 2.3 明细查询

```go
func (s *Store) UsageLogs(
    ctx context.Context,
    filter UsageLogFilter,
) ([]UsageLog, int64, error) {
    // 1. 先查总数
    // 2. 再查分页数据
    // 3. 两个查询共享相同的 WHERE 条件
}
```

**分页**：用 `OFFSET/LIMIT`。数据量大时用 keyset 分页（`WHERE id < last_id`），但本期不需要。

## 3. 预聚合

### 3.1 何时启用

| 条件 | 动作 |
|---|---|
| `usage_logs` < 1000 万行 | 直接查明细表 |
| `usage_logs` ≥ 1000 万行 | 启用 `usage_hourly` |
| 时间序列查询 > 1s | 启用 `usage_hourly` |

**不要提前建这张表**——它会增加写入复杂度和存储。

### 3.2 聚合任务

```go
func (a *Aggregator) Run(ctx context.Context) {
    ticker := time.NewTicker(time.Minute)
    defer ticker.Stop()

    for {
        select {
        case <-ctx.Done():
            return
        case <-ticker.C:
            // 聚合上一小时的数据
            end := time.Now().UTC().Truncate(time.Hour)
            start := end.Add(-time.Hour)
            if err := a.aggregate(ctx, start, end); err != nil {
                a.logger.Error("aggregate usage failed", "err", err)
            }
        }
    }
}
```

**幂等性**：用 `ON CONFLICT DO UPDATE`，重复跑不会重复累加。

```sql
INSERT INTO usage_hourly (bucket, model, channel_id, protocol, requests, prompt_tokens, completion_tokens, errors, latency_sum_ms)
SELECT
  date_trunc('hour', created_at),
  model, channel_id, protocol,
  count(*),
  coalesce(sum(prompt_tokens), 0),
  coalesce(sum(completion_tokens), 0),
  count(*) FILTER (WHERE status_code >= 400),
  coalesce(sum(latency_ms), 0)
FROM usage_logs
WHERE created_at >= $1 AND created_at < $2
GROUP BY 1, 2, 3, 4
ON CONFLICT (bucket, model, channel_id, protocol) DO UPDATE SET
  requests          = EXCLUDED.requests,
  prompt_tokens     = EXCLUDED.prompt_tokens,
  completion_tokens = EXCLUDED.completion_tokens,
  errors            = EXCLUDED.errors,
  latency_sum_ms    = EXCLUDED.latency_sum_ms;
```

### 3.3 查询时选择数据源

```go
func (s *Store) Timeseries(ctx, start, end, interval) {
    // 如果查询范围完全在已聚合的时间段内 → 读 usage_hourly
    if end.Before(time.Now().Truncate(time.Hour)) && interval == "hour" {
        return s.timeseriesFromHourly(ctx, start, end)
    }
    // 否则读明细表（可能包含当前小时未聚合的数据）
    return s.timeseriesFromLogs(ctx, start, end)
}
```

**注意边界**：当前小时的数据还没聚合，必须读明细表。

## 4. 分区管理

```go
func (m *PartitionManager) Run(ctx context.Context) {
    // 启动时立即执行一次
    m.ensurePartitions(ctx)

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

func (m *PartitionManager) ensurePartitions(ctx context.Context) error {
    now := time.Now().UTC()
    for i := 0; i < 3; i++ {  // 提前建 3 个月
        start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0)
        end := start.AddDate(0, 1, 0)
        name := fmt.Sprintf("usage_logs_%s", start.Format("2006_01"))

        sql := fmt.Sprintf(`
            CREATE TABLE IF NOT EXISTS %s
            PARTITION OF usage_logs
            FOR VALUES FROM ('%s') TO ('%s')
        `, name, start.Format("2006-01-02"), end.Format("2006-01-02"))

        if _, err := m.db.ExecContext(ctx, sql); err != nil {
            return fmt.Errorf("create partition %s: %w", name, err)
        }
    }
    return nil
}

func (m *PartitionManager) dropOldPartitions(ctx context.Context) error {
    cutoff := time.Now().UTC().AddDate(0, 0, -90)  // 保留 90 天

    rows, err := m.db.QueryContext(ctx, `
        SELECT tablename FROM pg_tables
        WHERE tablename LIKE 'usage_logs_%'
          AND tablename != 'usage_logs'
    `)
    // ... 解析分区名里的年月，与 cutoff 比较
    // ... 执行 DROP TABLE
}
```

**注意**：

- `CREATE TABLE IF NOT EXISTS ... PARTITION OF` 是幂等的，重复执行无副作用
- `DROP TABLE` 分区**不可逆**，执行前确认不需要归档

## 5. 监控指标

| 指标 | 类型 | 说明 |
|---|---|---|
| `weirgate_usage_records_total` | Counter | 已记录的总数 |
| `weirgate_usage_dropped_total` | Counter | 因 channel 满而丢弃的数量 |
| `weirgate_usage_batch_flush_total` | Counter | 批量写入次数（按成功/失败分） |
| `weirgate_usage_batch_size` | Histogram | 每批的行数分布 |
| `weirgate_usage_fallback_file_total` | Counter | 落盘兜底次数 |

**告警阈值**：

- `usage_dropped_total > 0` 持续 5 分钟 → channel 容量不足或 DB 太慢
- `usage_batch_flush_total{status="error"} > 0` → DB 写入有问题
- `usage_fallback_file_total > 0` → 已进入降级模式

## 6. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 同步写 usage_logs | 每请求 +5ms 延迟 | 异步 channel |
| channel 满时阻塞 | 请求卡住 | 丢弃 + 计数 |
| `groupBy` 直接拼 SQL | SQL 注入 | 白名单校验 |
| 提前建 `usage_hourly` | 增加复杂度，数据量小时无收益 | 按阈值启用 |
| 聚合任务不幂等 | 重复累加，数据虚高 | `ON CONFLICT DO UPDATE` |
| 查询当前小时却读 `usage_hourly` | 数据缺失 | 判断边界，当前小时读明细 |
| `DROP PARTITION` 前没归档 | 数据永久丢失 | 先导出再删 |
| 落盘文件不清理 | 磁盘占满 | 恢复后删除 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
