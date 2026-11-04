# 06 · 流式处理

流式是网关最容易出 bug 的地方。HTTP 200 不代表成功，客户端断开不等于上游失败。

## 1. 核心原则

| 原则 | 说明 |
|---|---|
| **HTTP 200 ≠ 成功** | 流式响应中，中途可能插入错误事件 |
| **客户端断开 ≠ 上游失败** | 客户端取消不应记为错误 |
| **必须识别终止事件** | OpenAI 的 `[DONE]`、Claude 的 `message_stop` |
| **开始输出后不可重试** | 重试会导致客户端收到重复内容 |
| **按已产生的 token 统计** | 中断时不能按完整响应用量 |

## 2. 结局分类

```go
type StreamEndReason string

const (
    // 正常完成：收到终止事件
    EndReasonDone StreamEndReason = "done"

    // 上游错误：上游返回错误事件或连接异常中断
    EndReasonError StreamEndReason = "error"

    // 不完整：上游连接关闭但没收到终止事件（可能被截断）
    EndReasonIncomplete StreamEndReason = "incomplete"

    // 客户端断开：客户端主动关闭连接
    EndReasonClientGone StreamEndReason = "client_gone"
)
```

**四种结局的判定**：

| 结局 | 判定条件 | 用量记录 |
|---|---|---|
| `done` | 收到 `[DONE]` / `message_stop` | 完整 token 数 |
| `error` | 上游返回错误事件，或读取时网络错误 | 已收到的 token 数（通常为 0） |
| `incomplete` | 上游 EOF 但无终止事件 | 已收到的 token 数 |
| `client_gone` | 写响应时客户端连接已断 | 已收到的 token 数 |

**为什么区分 `incomplete` 和 `error`**

- `error`：上游明确报错，可重试（如果还没输出的话）
- `incomplete`：上游静默截断，可能是上游 bug 或网络问题，**不可重试**（已输出部分内容）

## 3. StreamStatus

```go
type StreamStatus struct {
    mu              sync.Mutex
    EndReason       StreamEndReason
    EndError        error
    ChunksReceived  int
    BytesReceived   int64
    FirstTokenAt    time.Time
    LastChunkAt     time.Time
    ExpectsTerminal bool          // 协议是否要求终止事件
    GotTerminal     bool          // 是否收到终止事件
}

func (s *StreamStatus) MarkDone() {
    s.mu.Lock()
    defer s.mu.Unlock()
    s.EndReason = EndReasonDone
    s.GotTerminal = true
}

func (s *StreamStatus) MarkError(err error) {
    s.mu.Lock()
    defer s.mu.Unlock()
    if s.EndReason == "" {  // 只记录第一个原因
        s.EndReason = EndReasonError
        s.EndError = err
    }
}

func (s *StreamStatus) MarkClientGone() {
    s.mu.Lock()
    defer s.mu.Unlock()
    if s.EndReason == "" {
        s.EndReason = EndReasonClientGone
    }
}

func (s *StreamStatus) Finalize() {
    s.mu.Lock()
    defer s.mu.Unlock()
    if s.EndReason == "" {
        if s.ExpectsTerminal && !s.GotTerminal {
            s.EndReason = EndReasonIncomplete
        } else {
            s.EndReason = EndReasonDone
        }
    }
}
```

**为什么要锁**

流式转发在多个 goroutine 中进行：

- 主 goroutine 读上游、写客户端
- 另一个 goroutine 监听客户端断开（`ctx.Done()`）

两者都可能标记结局，需要同步。

## 4. 转发流程

```go
func relayStream(
    ctx context.Context,
    w http.ResponseWriter,
    flusher http.Flusher,
    events <-chan StreamEvent,
    status *StreamStatus,
    recorder *UsageRecorder,
) {
    // 1. 设置 SSE 响应头
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Accel-Buffering", "no")  // 禁用 nginx 缓冲
    w.WriteHeader(http.StatusOK)
    flusher.Flush()

    // 2. 监听客户端断开
    clientCtx, cancel := context.WithCancel(ctx)
    defer cancel()

    go func() {
        <-clientCtx.Done()
        status.MarkClientGone()
    }()

    // 3. 逐事件转发
    for {
        select {
        case <-clientCtx.Done():
            status.MarkClientGone()
            return

        case evt, ok := <-events:
            if !ok {
                // channel 关闭 = 上游结束
                status.Finalize()
                return
            }

            switch evt.Type {
            case EventChunk:
                if status.FirstTokenAt.IsZero() {
                    status.FirstTokenAt = time.Now()
                }
                // 写 SSE
                if err := writeSSE(w, evt); err != nil {
                    // 写失败通常是客户端断开
                    status.MarkClientGone()
                    return
                }
                flusher.Flush()
                status.ChunksReceived++

            case EventDone:
                if err := writeSSE(w, evt); err != nil {
                    status.MarkClientGone()
                    return
                }
                flusher.Flush()
                status.MarkDone()
                return

            case EventError, EventParseError:
                status.MarkError(evt.Err)
                // 如果还没输出任何内容，可以返回错误
                // 如果已输出，只能关闭连接
                return
            }
        }
    }
}
```

**关键点**

1. **`X-Accel-Buffering: no`**：如果前面有 nginx，默认会缓冲 SSE 响应，导致流式失效
2. **每次写完 `Flush()`**：不 flush 客户端收不到
3. **写失败 = 客户端断开**：`w.Write` 返回错误通常是 `broken pipe`
4. **`EventDone` 要转发给客户端**：客户端依赖 `[DONE]` 判断结束

## 5. 客户端断开的检测

Go 的 `http.ResponseWriter` 在客户端断开时，`Write` 会返回错误。但也有延迟——如果长时间不写，不会立即发现断开。

**两种检测方式**：

### 方式一：靠 Write 失败

```go
if err := writeSSE(w, evt); err != nil {
    status.MarkClientGone()
    return
}
```

简单，但有延迟：只有下次写时才检测到。

### 方式二：监听 `Request.Context().Done()`

```go
go func() {
    <-ctx.Done()
    // 客户端断开或请求超时
    status.MarkClientGone()
    cancel()  // 取消上游请求
}()
```

**推荐两者都用**：`ctx.Done()` 快速检测，`Write` 失败作为兜底。

## 6. 上游中断的处理

上游在流式过程中关闭连接（`events` channel 被关闭）时：

```go
case evt, ok := <-events:
    if !ok {
        // 上游结束，检查是否收到终止事件
        status.Finalize()  // 自动判断 done 还是 incomplete
        return
    }
```

`Finalize()` 逻辑：

- 收到过终止事件 → `done`
- 没收到但协议要求终止事件 → `incomplete`
- 没收到且协议不要求 → `done`

**为什么"不要求终止事件"的协议可以算 `done`**

某些上游实现不发 `[DONE]`，直接关连接。如果强行要求，会误判为 `incomplete`。所以按协议特性区分。

## 7. 用量统计

流式请求的 token 数从哪里来：

| 来源 | 可靠性 | 说明 |
|---|---|---|
| 上游最后一个 chunk 的 `usage` 字段 | 高 | OpenAI 需 `stream_options.include_usage: true` |
| 上游 `message_delta` 的 `usage` | 高 | Claude 流式自带 |
| 本地估算 | 中 | 上游不返回 usage 时的兜底 |

**实现**：

```go
func (r *UsageRecorder) RecordStreamUsage(status *StreamStatus, finalUsage *dto.Usage) {
    rec := UsageRecord{
        IsStream:    true,
        EndReason:   string(status.EndReason),
        LatencyMs:   int(time.Since(start).Milliseconds()),
    }

    if status.FirstTokenAt.IsZero() == false {
        rec.FirstTokenMs = int(status.FirstTokenAt.Sub(start).Milliseconds())
    }

    if finalUsage != nil {
        rec.PromptTokens = finalUsage.PromptTokens
        rec.CompletionTokens = finalUsage.CompletionTokens
    } else {
        // 兜底：按已收到的 chunk 估算
        rec.CompletionTokens = estimateTokens(status.ChunksReceived)
    }

    r.Enqueue(rec)
}
```

**关键**：`client_gone` 时也要记录已收到的 token，不能记 0。

## 8. 协议差异

| 项 | OpenAI | Claude |
|---|---|---|
| 内容类型 | `text/event-stream` | `text/event-stream` |
| 数据行 | `data: {...}` | `event: <type>` + `data: {...}` |
| 终止事件 | `data: [DONE]` | `event: message_stop` |
| usage 位置 | 最后一个 chunk（需 `include_usage`） | `message_delta` 事件 |
| 错误事件 | 可能在流中插入 `{"error": {...}}` | `event: error` |

**OpenAI 的流中错误**：

```
data: {"error":{"message":"...","type":"..."}}

```

这类错误 chunk 没有 `choices` 字段。解析时要识别：

```go
if chunk.Error != nil {
    ch <- StreamEvent{Type: EventError, Err: fmt.Errorf("%s", chunk.Error.Message)}
    return
}
```

## 9. 超时控制

| 超时 | 建议值 | 说明 |
|---|---|---|
| 建立连接 | 10s | 连不上上游就换渠道 |
| 首字节 | 30s | 上游响应慢，可重试 |
| 流空闲 | 60s | 两个 chunk 之间超过 60s 视为卡死 |
| 总时长 | 无上限 | 长文本生成可能几分钟 |

**流空闲超时**的实现：

```go
idleTimer := time.NewTimer(60 * time.Second)
defer idleTimer.Stop()

for {
    select {
    case evt, ok := <-events:
        if !ok { /* ... */ }
        idleTimer.Reset(60 * time.Second)  // 收到事件就重置
        // ...
    case <-idleTimer.C:
        status.MarkError(ErrStreamIdle)
        return
    }
}
```

**注意**：总时长不设上限。如果上游生成长文本需要 5 分钟，设上限会中断合法请求。

## 10. 测试要点

流式处理必须覆盖的场景：

| 场景 | 验证点 |
|---|---|
| 正常完成 | 收到所有 chunk + 终止事件，`end_reason = done` |
| 上游中途关闭连接 | 已输出的内容完整，`end_reason = incomplete` |
| 上游返回错误事件 | 客户端收到错误，`end_reason = error` |
| 客户端中途断开 | 上游连接被取消，`end_reason = client_gone` |
| 上游无终止事件直接 EOF | `end_reason = incomplete`（OpenAI） |
| 上游返回巨大 chunk | 不因 buffer 太小而截断 |
| 流空闲超时 | 60s 无事件后中断 |

**测试方式**：用 `httptest.Server` 模拟上游，用 `httptest.ResponseRecorder` 模拟客户端。但 `ResponseRecorder` 不支持 `Flusher`，需要自定义：

```go
type flushRecorder struct {
    *httptest.ResponseRecorder
    flushed chan struct{}
}

func (f *flushRecorder) Flush() {
    f.ResponseRecorder.Flush()
    select {
    case f.flushed <- struct{}{}:
    default:
    }
}
```

## 11. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 忘了 `X-Accel-Buffering: no` | nginx 缓冲，客户端收不到实时流 | 显式设置 |
| 忘了每次 `Flush()` | 客户端卡住 | 每个事件后 flush |
| 客户端断开后继续读上游 | 浪费上游配额 | 监听 `ctx.Done()` 并取消上游请求 |
| 把 `client_gone` 记为错误 | 监控误报 | 单独分类 |
| 把 `client_gone` 的 token 记为 0 | 用量统计偏低 | 记已收到的 token |
| 开始输出后仍尝试重试 | 客户端收到重复内容 | 一旦写出第一个 chunk，`Retryable = false` |
| scanner buffer 太小 | 长行截断 | 设 1MB |
| 没有流空闲超时 | 上游卡死时请求永不结束 | 60s idle timer |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
