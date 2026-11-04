# 05 · 协议适配

Weirgate 支持两套协议入口，每套有两种能力（chat / embedding）。适配器用**小接口组合**，不用巨型接口。

## 1. 接口定义

```go
// internal/relay/adaptor.go

type Adaptor interface {
    Name() string
}

// ChatAdaptor —— 对话能力
type ChatAdaptor interface {
    Adaptor

    // BuildURL 返回上游完整 URL
    BuildURL(baseURL string) string

    // SetHeaders 设置上游需要的请求头（含认证）
    SetHeaders(h http.Header, apiKey string)

    // TransformRequest 把统一格式转为上游请求体
    // 输入是 protocol/dto 里的 ChatRequest
    TransformRequest(req *dto.ChatRequest) (any, error)

    // ParseResponse 解析上游非流式响应
    ParseResponse(resp *http.Response) (*dto.ChatResponse, error)

    // ParseStream 解析上游流式响应
    // 返回 channel，调用方从 channel 读取事件
    ParseStream(r io.Reader) (<-chan StreamEvent, error)
}

// EmbeddingAdaptor —— 向量能力
type EmbeddingAdaptor interface {
    Adaptor

    BuildURL(baseURL string) string
    SetHeaders(h http.Header, apiKey string)
    TransformRequest(req *dto.EmbeddingRequest) (any, error)
    ParseResponse(resp *http.Response) (*dto.EmbeddingResponse, error)
}
```

**为什么不用一个接口包含所有能力**

new-api 的 `Adaptor` 有 14 个方法，一个只做 chat 的渠道也要实现 `ConvertAudioRequest`、`ConvertImageRequest` 等 8 个方法（返回 `nil, nil`）。这导致：

- 新增能力时所有渠道都要改（即使不用）
- 无法通过接口判断渠道支持什么
- 测试困难

小接口的好处：

- Claude 渠道只实现 `ChatAdaptor`，不写空方法
- 新增 `ImageAdaptor` 时不影响已有渠道
- 通过类型断言判断能力：

```go
switch ch.Protocol {
case ProtocolOpenAI:
    if chat, ok := adaptor.(ChatAdaptor); ok {
        // 用 chat
    }
}
```

## 2. 适配器注册

```go
type Registry struct {
    chat      map[string]ChatAdaptor
    embedding map[string]EmbeddingAdaptor
}

func NewRegistry() *Registry {
    r := &Registry{
        chat:      make(map[string]ChatAdaptor),
        embedding: make(map[string]EmbeddingAdaptor),
    }

    // OpenAI 协议
    oa := &openai.Adaptor{}
    r.chat["openai"] = oa
    r.embedding["openai"] = oa

    // Claude 协议
    ca := &claude.Adaptor{}
    r.chat["claude"] = ca
    // Claude 无 embedding 能力，不注册

    return r
}
```

**按协议注册，不按渠道注册**。渠道的 `protocol` 字段决定用哪个适配器。这样 10 个 OpenAI 兼容渠道共用同一个适配器，只是 `base_url` 和 `api_key` 不同。

## 3. OpenAI 适配器

### 3.1 URL 构建

```go
func (a *Adaptor) BuildURL(baseURL string) string {
    return strings.TrimSuffix(baseURL, "/") + "/v1/chat/completions"
}
```

**注意**：`base_url` 不含路径（如 `https://api.openai.com`）。如果上游是 `https://api.openai.com/v1`，渠道配置时应写完整根路径，适配器会自动处理。

实际上，更稳妥的做法是让渠道配置的 `base_url` **包含版本路径**：

```
https://api.openai.com/v1
```

然后适配器拼 `/chat/completions`。这样对路径结构不同的上游更灵活（例如某些兼容网关是 `https://xxx/openai/v1`）。

**最终约定**：`base_url` 是完整的 API 根路径（含 `/v1`），适配器拼能力路径。

### 3.2 请求头

```go
func (a *Adaptor) SetHeaders(h http.Header, apiKey string) {
    h.Set("Authorization", "Bearer "+apiKey)
    h.Set("Content-Type", "application/json")
    h.Set("Accept", "application/json")
}
```

**流式时**：`Accept` 改为 `text/event-stream`。由调用方根据 `stream` 字段决定。

### 3.3 请求转换

OpenAI → OpenAI 是**原样透传**，不需要转换。但有两处必须处理：

```go
func (a *Adaptor) TransformRequest(req *dto.ChatRequest) (any, error) {
    // 1. 补全 tools[].type（客户端可能省略）
    for i := range req.Tools {
        if req.Tools[i].Type == "" {
            req.Tools[i].Type = "function"
        }
    }

    // 2. 校验 n 只支持 1
    if req.N != nil && *req.N > 1 {
        return nil, ErrUnsupportedN
    }

    return req, nil
}
```

**为什么补全 `tools[].type`**

OpenAI 规范允许省略（默认 `function`），但某些严格上游（LiteLLM、vLLM 前置网关）会因空字符串拒绝。new-api 踩过这个坑。

### 3.4 响应解析

**非流式**：直接解码 JSON 到 `dto.ChatResponse`。字段缺失时用零值，不报错（上游实现不一致）。

**流式**：SSE 解析。

```go
func (a *Adaptor) ParseStream(r io.Reader) (<-chan StreamEvent, error) {
    ch := make(chan StreamEvent, 16)
    go func() {
        defer close(ch)
        scanner := bufio.NewScanner(r)
        scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

        for scanner.Scan() {
            line := scanner.Text()

            // SSE 格式：data: <json>
            if !strings.HasPrefix(line, "data: ") {
                continue
            }
            data := strings.TrimPrefix(line, "data: ")

            // 终止标记
            if data == "[DONE]" {
                ch <- StreamEvent{Type: EventDone}
                return
            }

            var chunk dto.ChatStreamChunk
            if err := json.Unmarshal([]byte(data), &chunk); err != nil {
                ch <- StreamEvent{Type: EventParseError, Err: err}
                return
            }
            ch <- StreamEvent{Type: EventChunk, Chunk: &chunk}
        }

        if err := scanner.Err(); err != nil {
            ch <- StreamEvent{Type: EventError, Err: err}
        }
    }()
    return ch, nil
}
```

**关键点**：

- `scanner.Buffer` 要设足够大（某些上游单行超过 64KB）
- `[DONE]` 是终止事件，必须识别
- 解析错误要作为事件传出，不能静默跳过

## 4. Claude 适配器

### 4.1 URL 与请求头

```go
func (a *Adaptor) BuildURL(baseURL string) string {
    return strings.TrimSuffix(baseURL, "/") + "/v1/messages"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string) {
    h.Set("x-api-key", apiKey)
    h.Set("anthropic-version", "2023-06-01")
    h.Set("Content-Type", "application/json")
}
```

**注意**：Claude 用 `x-api-key` 而非 `Authorization: Bearer`，且必须带 `anthropic-version`。

### 4.2 消息角色交替

Claude 要求 `messages` 严格 user/assistant 交替。客户端可能传入连续同角色消息（从 OpenAI 迁移过来的常见情况）。网关**合并**而非报错：

```go
func normalizeClaudeMessages(msgs []dto.ClaudeMessage) []dto.ClaudeMessage {
    if len(msgs) == 0 {
        return msgs
    }

    result := []dto.ClaudeMessage{msgs[0]}
    for _, msg := range msgs[1:] {
        last := &result[len(result)-1]
        if last.Role == msg.Role {
            // 同角色 → 合并 content
            last.Content = mergeContent(last.Content, msg.Content)
            continue
        }
        result = append(result, msg)
    }

    // 首条必须是 user
    if result[0].Role != "user" {
        result = append([]dto.ClaudeMessage{
            {Role: "user", Content: ""},
        }, result...)
    }

    return result
}
```

**合并规则**：

- 字符串 + 字符串 → 用 `\n\n` 连接
- 数组 + 数组 → 直接拼接
- 混合 → 转成数组后拼接

**为什么合并而不报错**

报错会让从 OpenAI 迁移的客户端无法使用（OpenAI 允许连续同角色）。合并是兼容性妥协，但语义上等价（两条 user 消息本来就是连续输入）。

### 4.3 响应解析

**非流式**：解码到 `dto.ClaudeResponse`。

**流式**：Claude 的 SSE 格式与 OpenAI 不同——有 `event:` 和 `data:` 两行。

```
event: content_block_delta
data: {"type":"content_block_delta",...}
```

解析时要同时读两行：

```go
func (a *Adaptor) ParseStream(r io.Reader) (<-chan StreamEvent, error) {
    ch := make(chan StreamEvent, 16)
    go func() {
        defer close(ch)
        scanner := bufio.NewScanner(r)
        scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

        var eventType string
        for scanner.Scan() {
            line := scanner.Text()

            if strings.HasPrefix(line, "event: ") {
                eventType = strings.TrimPrefix(line, "event: ")
                continue
            }

            if !strings.HasPrefix(line, "data: ") {
                continue
            }
            data := strings.TrimPrefix(line, "data: ")

            var evt dto.ClaudeStreamEvent
            if err := json.Unmarshal([]byte(data), &evt); err != nil {
                ch <- StreamEvent{Type: EventParseError, Err: err}
                return
            }
            evt.Type = eventType // 用 event: 行的值覆盖
            ch <- StreamEvent{Type: EventChunk, ClaudeEvent: &evt}

            if eventType == "message_stop" {
                ch <- StreamEvent{Type: EventDone}
                return
            }
        }
    }()
    return ch, nil
}
```

**终止事件**：`message_stop`（不是 `[DONE]`）。

## 5. 协议转换（可选能力）

本期**不做自动协议转换**。客户端用哪个协议进来，就用哪个协议出去。原因：

- 转换会丢失信息（两个协议的字段不完全对应）
- 增加出错面
- 大部分场景下客户端和渠道协议一致

**唯一例外**：如果渠道配置了 `model_mapping`，且明确要求跨协议转换，可以启用。但本期不实现。

> 如果将来要做，放在 `protocol/convert/` 里，只做 OpenAI ⇄ Claude 两个方向的转换，不做通用矩阵。

## 6. 上游错误解析

上游返回非 2xx 时，适配器要尝试解析错误体：

```go
func parseUpstreamError(protocol string, resp *http.Response) *GatewayError {
    body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

    switch protocol {
    case "openai":
        var e struct {
            Error struct {
                Message string `json:"message"`
                Type    string `json:"type"`
                Code    string `json:"code"`
            } `json:"error"`
        }
        if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
            return &GatewayError{
                Status:    resp.StatusCode,
                Message:   e.Error.Message,
                Upstream:  e.Error,
                Retryable: resp.StatusCode >= 500,
            }
        }

    case "claude":
        var e struct {
            Type  string `json:"type"`
            Error struct {
                Type    string `json:"type"`
                Message string `json:"message"`
            } `json:"error"`
        }
        if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
            return &GatewayError{
                Status:    resp.StatusCode,
                Message:   e.Error.Message,
                Upstream:  e.Error,
                Retryable: resp.StatusCode >= 500 || resp.StatusCode == 429,
            }
        }
    }

    // 无法解析 → 用通用错误
    return &GatewayError{
        Status:    http.StatusBadGateway,
        Message:   "upstream returned an unexpected response",
        Retryable: true,
    }
}
```

**注意**：

- 限制读取 4KB，防止上游返回巨大错误体
- `Retryable` 的判断：5xx 和 429 可重试，4xx（除 429）不可重试
- 解析失败时不能 panic，要降级到通用错误

## 7. 新增一个渠道类型

假设要加一个"某个厂商的 OpenAI 兼容但路径不同"的渠道：

**步骤**

1. **判断能否复用现有适配器**
   - 如果只是 URL 路径不同 → **不需要新适配器**，在渠道配置里写正确的 `base_url` 即可
   - 如果认证方式不同（如 `x-api-key` 而非 `Bearer`）→ 需要新适配器

2. **新建适配器**（`internal/relay/adaptor/<name>/adaptor.go`）

```go
package myvendor

type Adaptor struct{}

func (a *Adaptor) Name() string { return "myvendor" }

func (a *Adaptor) BuildURL(baseURL string) string {
    return strings.TrimSuffix(baseURL, "/") + "/chat"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string) {
    h.Set("X-API-Key", apiKey)  // 不同的认证方式
    h.Set("Content-Type", "application/json")
}

func (a *Adaptor) TransformRequest(req *dto.ChatRequest) (any, error) {
    // 如果上游字段名不同，在这里转换
    return req, nil
}

// ParseResponse / ParseStream 复用 openai 的实现
```

3. **注册**

```go
r.chat["myvendor"] = &myvendor.Adaptor{}
```

4. **数据库**：`channels.protocol` 的 CHECK 约束需要新增值

```sql
ALTER TABLE channels DROP CONSTRAINT channels_protocol_check;
ALTER TABLE channels ADD CONSTRAINT channels_protocol_check
  CHECK (protocol IN ('openai', 'claude', 'myvendor'));
```

5. **测试**：至少一个单元测试（用 `httptest` 模拟上游）+ 一次真实联调

**关键原则**：**优先复用现有适配器**。80% 的"新渠道"只是 `base_url` 不同，不需要写代码。

## 8. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| `base_url` 末尾的 `/` 没处理 | 拼出 `//v1/chat` | 统一 `TrimSuffix` |
| 流式 scanner buffer 太小 | 长行被截断，解析失败 | 设 1MB |
| 没识别 `[DONE]` / `message_stop` | 流永不结束，客户端卡住 | 显式判断终止事件 |
| 上游错误体超过限制 | 内存占用 | `io.LimitReader` 4KB |
| Claude 消息不交替直接透传 | 上游 400 | 合并同角色消息 |
| `tools[].type` 省略时透传空字符串 | 严格上游 400 | 补全为 `function` |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
