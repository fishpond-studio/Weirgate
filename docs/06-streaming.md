# 06 · 流式处理

流式是网关最容易出 bug 的地方。HTTP 200 不代表成功，客户端断开不等于上游失败；跨协议互转时还要保证事件序列符合入口协议。

## 1. 核心原则

| 原则 | 说明 |
|---|---|
| **HTTP 200 ≠ 成功** | 流式响应中，中途可能插入错误事件 |
| **客户端断开 ≠ 上游失败** | 客户端取消不应记为错误 |
| **必须识别终止事件** | OpenAI 的 `[DONE]`、Claude 的 `message_stop`、Gemini 的 EOF |
| **开始输出后不可重试** | 重试会导致客户端收到重复内容 |
| **按已产生的 token 统计** | 中断时不能按完整响应用量 |
| **跨协议必须重新渲染事件** | 不能把上游 SSE 原样转给不同协议的客户端 |

## 2. 两条流式路径

| 路径 | 条件 | 做法 |
|---|---|---|
| **透传** | 入口协议 == 上游类型，且无需结构归一化 | 逐字节转发上游 SSE，同时旁路解析用于统计和终止判定 |
| **互转** | 跨协议，或同协议但需要归一化 | 上游 SSE → canon 事件 → 入口协议 SSE |

两条路径共用同一套 **结局分类** 和 **用量统计**。

## 3. 结局分类

```go
type StreamEndReason string

const (
    // 正常完成：收到终止事件（或协议以 EOF 为终止）
    EndReasonDone StreamEndReason = "done"

    // 上游错误：上游返回错误事件或连接异常中断
    EndReasonError StreamEndReason = "error"

    // 不完整：上游连接关闭但没收到终止事件（协议要求终止事件时）
    EndReasonIncomplete StreamEndReason = "incomplete"

    // 客户端断开：客户端主动关闭连接
    EndReasonClientGone StreamEndReason = "client_gone"
)
```

| 结局 | 判定条件 | 用量记录 |
|---|---|---|
| `done` | 收到 `[DONE]` / `message_stop`，或协议以 EOF 终止且正常结束 | 完整 token 数 |
| `error` | 上游返回错误事件，或读取时网络错误 | 已收到的 token 数（通常为 0） |
| `incomplete` | 协议要求终止事件，但上游 EOF 时没收到 | 已收到的 token 数 |
| `client_gone` | 写响应时客户端连接已断，或 `ctx.Done()` | 已收到的 token 数 |

**为什么区分 `incomplete` 和 `error`**：

- `error`：上游明确报错，若还没输出可重试
- `incomplete`：上游静默截断，已经输出部分内容，**不可重试**

## 4. StreamStatus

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
    StartedWriting  bool          // 是否已向客户端写出第一个字节
}
```

```go
func (s *StreamStatus) MarkDone() {
    s.mu.Lock()
    defer s.mu.Unlock()
    s.EndReason = EndReasonDone
    s.GotTerminal = true
}

func (s *StreamStatus) MarkError(err error) {
    s.mu.Lock()
    defer s.mu.Unlock()
    if s.EndReason == "" {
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
    if s.EndReason != "" {
        return
    }
    if s.ExpectsTerminal && !s.GotTerminal {
        s.EndReason = EndReasonIncomplete
    } else {
        s.EndReason = EndReasonDone
    }
}
```

**为什么要锁**：流式转发在多个 goroutine 中进行——主 goroutine 读写、另一个监听客户端断开；两者都可能标记结局。

## 5. 转发流程（互转路径）

渲染器接口：

```go
type StreamRenderer interface {
    // Render 把 canon 事件渲染成入口协议的 SSE 字节。
    // terminal=true 表示该事件之后流应结束。
    Render(evt canon.StreamEvent) (payload []byte, terminal bool, err error)
}
```

```go
func relayStream(
    ctx context.Context,
    w http.ResponseWriter,
    flusher http.Flusher,
    events <-chan canon.StreamEvent,
    renderer StreamRenderer,
    status *StreamStatus,
    recorder *UsageRecorder,
) {
    // 1. 设置 SSE 响应头
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Accel-Buffering", "no")
    w.WriteHeader(http.StatusOK)
    flusher.Flush()
    status.StartedWriting = true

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
                // 上游结束，由 Finalize 判断 done / incomplete
                status.Finalize()
                return
            }

            // 4. canon 事件 → 入口协议 SSE 字节
            payload, terminal, err := renderer.Render(evt)
            if err != nil {
                status.MarkError(err)
                return
            }
            if len(payload) > 0 {
                if status.FirstTokenAt.IsZero() {
                    status.FirstTokenAt = time.Now()
                }
                if _, err := w.Write(payload); err != nil {
                    status.MarkClientGone()
                    return
                }
                flusher.Flush()
                status.ChunksReceived++
            }
            if terminal {
                status.MarkDone()
                return
            }
        }
    }
}
```

**关键点**

1. **`X-Accel-Buffering: no`**：避免 nginx 缓冲 SSE
2. **每次写完 `Flush()`**：不 flush 客户端收不到
3. **写失败 = 客户端断开**：`w.Write` 返回 `broken pipe`
4. **终端事件由 renderer 负责**：OpenAI 的 `[DONE]`、Claude 的 `message_stop` 都由 renderer 生成
5. **一旦写出第一个字节，`StartedWriting=true`**：重试决策必须检查它

## 6. 跨协议事件渲染

### 6.1 canon → OpenAI SSE

| canon 事件 | OpenAI 输出 |
|---|---|
| `EventMessageStart` | `{"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` |
| `EventTextDelta` | `{"choices":[{"index":0,"delta":{"content":"..."},"finish_reason":null}]}` |
| `EventToolCallDelta` | `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":N,"id":"...","type":"function","function":{"name":"...","arguments":"..."}}]},"finish_reason":null}]}` |
| `EventThinkingDelta` | 默认丢弃（OpenAI 非流式没有标准位置）；可选映射到 `reasoning_content`（兼容部分上游） |
| `EventMessageDelta` | `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{...}}` |
| `EventMessageStop` | `data: [DONE]` |
| `EventError` | 关闭连接，不补 `[DONE]`（见 6.4） |

### 6.2 canon → Claude SSE

Claude 的事件序列必须以 `message_start` 开始、`message_stop` 结束，且 content block 必须成对 start/stop。

| canon 事件 | Claude 输出 |
|---|---|
| `EventMessageStart` | `message_start`（含 message id/model/usage） |
| `EventContentBlockStart` | `content_block_start`（text / tool_use / thinking） |
| `EventTextDelta` | `content_block_delta` + `text_delta` |
| `EventToolCallDelta` | `content_block_delta` + `input_json_delta`（把 args 片段放进 `partial_json`） |
| `EventThinkingDelta` | `content_block_delta` + `thinking_delta` |
| `EventContentBlockStop` | `content_block_stop` |
| `EventMessageDelta` | `message_delta`（stop_reason + output usage） |
| `EventMessageStop` | `message_stop` |
| `EventError` | `event: error` + error body |

**block index 分配**：renderer 维护 `nextIndex`，遇到 `EventContentBlockStart` 分配新 index；文本和工具调用各占一个 block。上游没有 index 的协议（Gemini parts）由适配器按出现顺序分配。

### 6.3 canon → 入口协议的停止原因

| canon | OpenAI `finish_reason` | Claude `stop_reason` |
|---|---|---|
| `stop` | `stop` | `end_turn` |
| `length` | `length` | `max_tokens` |
| `tool_use` | `tool_calls` | `tool_use` |
| `content_filter` | `content_filter` | `refusal` |

### 6.4 流中错误的渲染

- **Claude 入口**：发送 `event: error` + `{"type":"error","error":{...}}`，然后关闭
- **OpenAI 入口**：不发送 `[DONE]`，直接关闭连接。部分客户端会解析 `data: {"error":{...}}`，但标准 OpenAI 流没有错误事件；网关选择"关闭 + 记录 `end_reason=error`"，避免客户端把 error 当正文
- 已经发出 HTTP 200，**不能改状态码**
- 错误消息必须脱敏（见 [10-security.md](10-security.md)）

## 7. 客户端断开的检测

### 方式一：靠 Write 失败

```go
if _, err := w.Write(payload); err != nil {
    status.MarkClientGone()
    return
}
```

简单，但有延迟：只有下次写时才检测到。

### 方式二：监听 `ctx.Done()`

```go
go func() {
    <-clientCtx.Done()
    status.MarkClientGone()
    cancel()  // 取消上游请求
}()
```

**推荐两者都用**：`ctx.Done()` 快速检测，`Write` 失败兜底。

**必须取消上游请求**：客户端断开后继续读上游会浪费上游配额，也会让上游连接长期占用。

## 8. 上游中断的处理

上游在流式过程中关闭连接（`events` channel 被关闭）时：

```go
case evt, ok := <-events:
    if !ok {
        status.Finalize()  // 自动判断 done 还是 incomplete
        return
    }
```

`Finalize()` 逻辑：

- 收到过终止事件 → `done`
- 没收到但协议要求终止事件 → `incomplete`
- 没收到且协议不要求（Gemini）→ `done`

**协议是否要求终止事件**：

| 上游 | `ExpectsTerminal` |
|---|---|
| OpenAI | true（`[DONE]`） |
| Claude | true（`message_stop`） |
| Gemini | false（EOF 即结束） |

## 9. 用量统计

流式请求的 token 数从哪里来：

| 来源 | 可靠性 | 说明 |
|---|---|---|
| canon `EventMessageDelta.Usage` | 高 | 由适配器从上游 usage 字段提取 |
| OpenAI 最后一个 chunk 的 `usage` | 高 | 网关强制 `stream_options.include_usage=true` |
| Claude `message_delta` 的 `usage` | 高 | Claude 流式自带 |
| Gemini `usageMetadata` | 高 | 最后一个 chunk |
| 本地估算 | 中 | 上游不返回 usage 时的兜底 |

```go
func (r *UsageRecorder) RecordStreamUsage(status *StreamStatus, finalUsage *canon.Usage) {
    rec := UsageRecord{
        IsStream:  true,
        EndReason: string(status.EndReason),
        LatencyMs: int(time.Since(start).Milliseconds()),
    }

    if !status.FirstTokenAt.IsZero() {
        rec.FirstTokenMs = int(status.FirstTokenAt.Sub(start).Milliseconds())
    }

    if finalUsage != nil {
        rec.PromptTokens = finalUsage.InputTokens
        rec.CompletionTokens = finalUsage.OutputTokens
    } else {
        // 兜底：按已收到的 chunk 估算
        rec.CompletionTokens = estimateTokens(status.ChunksReceived)
    }

    r.Enqueue(rec)
}
```

**关键**：`client_gone` 时也要记录已收到的 token，不能记 0。

## 10. 协议差异总表

| 项 | OpenAI | Claude | Gemini |
|---|---|---|---|
| 内容类型 | `text/event-stream` | `text/event-stream` | `text/event-stream` |
| 数据行 | `data: {...}` | `event: <type>` + `data: {...}` | `data: {...}` |
| 终止事件 | `data: [DONE]` | `event: message_stop` | EOF（无终止标记） |
| usage 位置 | 最后一个 chunk（需 `include_usage`） | `message_delta` | 最后一个 chunk 的 `usageMetadata` |
| 错误事件 | 可能插入 `{"error":{...}}` | `event: error` | 流内 `{"error":{...}}` |
| 工具调用 | `delta.tool_calls[]` | `input_json_delta.partial_json` | `functionCall` parts |
| 角色 | `assistant` | `assistant` | `model` |

## 11. 超时与心跳

| 超时 | 建议值 | 说明 |
|---|---|---|
| 建立连接 | 10s | 连不上上游就换渠道 |
| 首字节 | 30s | 上游响应慢，可重试（此时还没向客户端输出） |
| 非流式读取 | 5m | 非流式（chat / embeddings）响应体读取空闲超时（`relay.non_stream_timeout`），有读取进展时重置，避免长输出被 60s 流空闲超时截断，也防止上游先回 200 头再挂住 body |
| 流空闲 | 60s | 两个 chunk 之间超过 60s 视为卡死 |
| 总时长 | 无上限 | 长文本生成可能几分钟 |

**流空闲超时**：

```go
idleTimer := time.NewTimer(60 * time.Second)
defer idleTimer.Stop()

for {
    select {
    case evt, ok := <-events:
        if !ok { /* ... */ }
        idleTimer.Reset(60 * time.Second)
        // ...
    case <-idleTimer.C:
        status.MarkError(ErrStreamIdle)
        return
    }
}
```

**SSE 心跳**：在等待上游首字节期间，可每 15s 写一行 SSE 注释 `: ping\n\n`，防止反向代理/客户端超时。心跳不计入 `ChunksReceived`，也不触发 `FirstTokenAt`。

## 12. 重试边界

```
上游连接失败 / 首字节前失败 / 上游返回 5xx
    → 可以换渠道重试（StartedWriting == false）

已经向客户端写出第一个字节
    → 不可重试（StartedWriting == true）
    → 只能转发剩余内容，或关闭连接
```

**实现**：relay 在第一次写客户端之前完成渠道选择与重试；一旦 `relayStream` 设置 `StartedWriting=true`，任何 `Retryable` 都必须视为 false。

## 13. 测试要点

流式处理必须覆盖的场景：

| 场景 | 验证点 |
|---|---|
| 正常完成 | 收到所有 chunk + 终止事件，`end_reason = done` |
| 上游中途关闭连接 | 已输出的内容完整，`end_reason = incomplete`（OpenAI/Claude） |
| Gemini 正常 EOF | `end_reason = done` |
| 上游返回错误事件 | 客户端收到协议对应的错误，`end_reason = error` |
| 客户端中途断开 | 上游连接被取消，`end_reason = client_gone` |
| 上游无终止事件直接 EOF | `incomplete`（OpenAI/Claude） |
| 上游返回巨大 chunk | 不因 buffer 太小而截断 |
| 流空闲超时 | 60s 无事件后中断 |
| 跨协议：OpenAI → Claude | 客户端收到完整 Claude 事件序列，tool_use block 成对 |
| 跨协议：Claude → OpenAI | 客户端收到 `[DONE]`，tool_calls 正确拼接 |
| 跨协议：Gemini → OpenAI | 文本/工具调用/usage 正确，EOF 不误判 |
| 首字节前失败 | 可以重试到下一个渠道 |
| 首字节后失败 | 不重试，不补终止事件 |

**测试方式**：用 `httptest.Server` 模拟上游，用自定义 `flushRecorder` 模拟客户端（`httptest.ResponseRecorder` 不支持 `Flusher`）：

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

## 14. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 忘了 `X-Accel-Buffering: no` | nginx 缓冲，客户端收不到实时流 | 显式设置 |
| 忘了每次 `Flush()` | 客户端卡住 | 每个事件后 flush |
| 客户端断开后继续读上游 | 浪费上游配额 | 监听 `ctx.Done()` 并取消上游请求 |
| 把 `client_gone` 记为错误 | 监控误报 | 单独分类 |
| 把 `client_gone` 的 token 记为 0 | 用量统计偏低 | 记已收到的 token |
| 开始输出后仍尝试重试 | 客户端收到重复内容 | `StartedWriting` 检查 |
| Gemini EOF 被当成 `incomplete` | 每次流式都误报 | `ExpectsTerminal=false` |
| 跨协议把上游 SSE 原样转发 | 客户端协议不匹配 | canon 事件重新渲染 |
| Claude 的 content block 没成对 start/stop | 客户端解析失败 | renderer 维护 block 生命周期 |
| 工具调用参数片段没按 index 拼接 | JSON 非法 | 按 index + 顺序累积 |
| scanner buffer 太小 | 长行截断 | 设 1MB |
| 没有流空闲超时 | 上游卡死时请求永不结束 | 60s idle timer |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：同协议流式） |
| 2026-11-05 | 收敛：canon 事件管线、三协议渲染、Gemini EOF 语义、跨协议测试矩阵、重试边界 |
| 2026-11-06 | 补充非流式响应体读取超时（`relay.non_stream_timeout`，带读取进展重置） |