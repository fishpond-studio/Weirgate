# 05 · 协议适配与互转

Weirgate 支持两套协议入口（OpenAI / Anthropic），三类上游（OpenAI 兼容 / Claude / Gemini），并在任意入口与任意上游之间做**完整互转**。

核心设计：**canon 中间表示**。所有入口协议先转成 canon，所有上游适配器也从 canon 出发；转换方向从 N×N 降到 2N。

## 1. 模块边界

```
protocol/                       独立 Go module
├── dto/                        三套线上协议的 DTO
│   ├── openai.go
│   ├── claude.go
│   └── gemini.go
├── canon/                      内部规范格式
│   ├── request.go
│   ├── response.go
│   └── stream.go
└── convert/                    各协议 ⇄ canon
    ├── openai_to_canon.go
    ├── canon_to_openai.go
    ├── claude_to_canon.go
    ├── canon_to_claude.go
    ├── gemini_to_canon.go
    └── canon_to_gemini.go

internal/relay/adaptor/         上游适配器（HTTP 细节）
├── adaptor.go                  小接口定义 + 注册表
├── openai/
├── claude/
└── gemini/
```

**依赖限制**：`protocol/go.mod` 运行时只允许 `google/uuid`、`samber/lo`、`tidwall/gjson`、`tidwall/sjson`；测试可额外使用 `stretchr/testify`。不 import 主模块、不碰 DB/HTTP。

## 2. canon 规范格式

canon 只覆盖网关需要理解、转换和统计的字段，不追求表达三套协议的所有扩展。

### 2.1 请求

```go
package canon

type Role string

const (
    RoleUser      Role = "user"
    RoleAssistant Role = "assistant"
    RoleTool      Role = "tool"
)

type ChatRequest struct {
    Model   string
    System  []ContentBlock       // 顶层 system；多段按顺序拼接
    Messages []Message
    Tools    []Tool
    ToolChoice *ToolChoice

    Temperature       *float64
    TopP              *float64
    TopK              *int
    MaxTokens         *int
    Stop              []string
    Seed              *int64
    PresencePenalty   *float64
    FrequencyPenalty  *float64
    User              string
    ResponseFormat    *ResponseFormat

    Stream bool
}

type Message struct {
    Role    Role
    Content []ContentBlock
}

type ContentBlock struct {
    Type       BlockType        // text | image | tool_use | tool_result | thinking
    Text       string
    Image      *ImageSource
    ToolUse    *ToolUse
    ToolResult *ToolResult
    Thinking   *Thinking
}

type ImageSource struct {
    MediaType string   // image/png, image/jpeg, ...
    URL       string   // http(s) URL 或 data URL
    Data      []byte   // 原始字节；与 URL 二选一
}

type ToolUse struct {
    ID    string
    Name  string
    Input json.RawMessage
}

type ToolResult struct {
    ToolUseID string
    Content   []ContentBlock
    IsError   bool
}

type Thinking struct {
    Text      string
    Signature string
}

type Tool struct {
    Name        string
    Description string
    InputSchema json.RawMessage
}

type ToolChoice struct {
    Mode ToolChoiceMode   // auto | none | required | specific
    Name string           // Mode=specific 时有效
}

type ResponseFormat struct {
    Type       string          // text | json_object | json_schema
    JSONSchema json.RawMessage
}

type BlockType string

const (
    BlockText       BlockType = "text"
    BlockImage      BlockType = "image"
    BlockToolUse    BlockType = "tool_use"
    BlockToolResult BlockType = "tool_result"
    BlockThinking   BlockType = "thinking"
)

type ToolChoiceMode string

const (
    ToolChoiceAuto     ToolChoiceMode = "auto"
    ToolChoiceNone     ToolChoiceMode = "none"
    ToolChoiceRequired ToolChoiceMode = "required"
    ToolChoiceSpecific ToolChoiceMode = "specific"
)
```

### 2.2 响应

```go
type ChatResponse struct {
    ID         string
    Model      string
    Content    []ContentBlock
    StopReason StopReason       // stop | length | tool_use | content_filter | error
    StopSequence *string
    Usage      Usage
}

type StopReason string

const (
    StopReasonStop          StopReason = "stop"
    StopReasonLength        StopReason = "length"
    StopReasonToolUse       StopReason = "tool_use"
    StopReasonContentFilter StopReason = "content_filter"
    StopReasonError         StopReason = "error"
)

type Usage struct {
    InputTokens              int
    OutputTokens             int
    CacheReadInputTokens     int
    CacheCreationInputTokens int
}

type EmbeddingRequest struct {
    Model          string
    Inputs         []string
    EncodingFormat string   // float | base64
}

type EmbeddingResponse struct {
    Model      string
    Embeddings [][]float32
    Usage      Usage
}
```

### 2.3 流事件

```go
type StreamEventType string

const (
    EventMessageStart      StreamEventType = "message_start"
    EventContentBlockStart StreamEventType = "content_block_start"
    EventTextDelta         StreamEventType = "text_delta"
    EventToolCallDelta     StreamEventType = "tool_call_delta"
    EventThinkingDelta     StreamEventType = "thinking_delta"
    EventContentBlockStop  StreamEventType = "content_block_stop"
    EventMessageDelta      StreamEventType = "message_delta"
    EventMessageStop       StreamEventType = "message_stop"
    EventPing              StreamEventType = "ping"
    EventError             StreamEventType = "error"
)

type StreamEvent struct {
    Type        StreamEventType
    Index       int

    MessageID   string
    Model       string
    Usage       *Usage

    BlockType   BlockType
    Text        string
    Thinking    string
    ToolCall    *ToolCallDelta
    StopReason  StopReason
    StopSequence *string
    Err         error
}

type ToolCallDelta struct {
    ID              string
    Name            string
    ArgumentsFragment string   // JSON 片段，可能是部分字符串
}
```

**设计原则**：

- canon 流事件是**语义事件**，不是某个协议的原始 chunk
- `EventMessageStart` 携带模型和初始 usage；`EventMessageDelta` 携带最终 stop reason 和 usage
- 工具调用的参数以 JSON 片段流式到达，由渲染端按目标协议拼接
- `EventPing` 用于保活，渲染时可按协议丢弃或透传

## 3. 适配器接口

上游适配器只负责 **canon ⇄ 上游线上格式 + HTTP 细节**。入口解析/渲染由 `convert` 完成。

```go
// internal/relay/adaptor/adaptor.go

type Adaptor interface {
    Name() string   // "openai" | "claude" | "gemini"
}

// ChatAdaptor —— 对话能力
type ChatAdaptor interface {
    Adaptor

    // BuildURL 返回上游完整 URL
    BuildURL(baseURL, upstreamModel string, stream bool) string

    // SetHeaders 设置上游请求头（含认证）
    SetHeaders(h http.Header, apiKey string, stream bool)

    // TransformRequest：canon → 上游请求体
    TransformRequest(req *canon.ChatRequest) ([]byte, error)

    // ParseResponse：上游非流式响应 → canon
    ParseResponse(body []byte) (*canon.ChatResponse, error)

    // ParseStream：上游流式响应 → canon 事件 channel
    ParseStream(r io.Reader) (<-chan canon.StreamEvent, error)
}

// EmbeddingAdaptor —— 向量能力
type EmbeddingAdaptor interface {
    Adaptor

    BuildURL(baseURL, upstreamModel string) string
    SetHeaders(h http.Header, apiKey string)
    TransformRequest(req *canon.EmbeddingRequest) ([]byte, error)
    ParseResponse(body []byte) (*canon.EmbeddingResponse, error)
}
```

**为什么不用一个接口包含所有能力**：new-api 的 `Adaptor` 有 14 个方法，只做 chat 的渠道也要实现 `ConvertAudioRequest`、`ConvertImageRequest` 等空方法。小接口的好处：

- Claude 渠道只实现 `ChatAdaptor`，不写空方法
- 新增 `ImageAdaptor` 时不影响已有渠道
- 通过类型断言判断能力

```go
switch ch.Type {
case ProtocolOpenAI:
    if chat, ok := adaptor.(ChatAdaptor); ok {
        // 用 chat
    }
}
```

## 4. 适配器注册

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

    oa := &openai.Adaptor{}
    r.chat["openai"] = oa
    r.embedding["openai"] = oa

    ca := &claude.Adaptor{}
    r.chat["claude"] = ca
    // Claude 无 embedding 能力，不注册

    ga := &gemini.Adaptor{}
    r.chat["gemini"] = ga
    r.embedding["gemini"] = ga

    return r
}
```

**按协议注册，不按渠道注册**。渠道的 `type` 字段决定用哪个适配器；10 个 OpenAI 兼容渠道共用同一个适配器，只是 `base_url` 和 `api_key` 不同。

## 5. 转换矩阵

```
入口 \ 上游        OpenAI 兼容        Claude              Gemini
────────────────────────────────────────────────────────────────
OpenAI            透传/最小改写      canon 转换          canon 转换
Anthropic         canon 转换        透传/最小归一化     canon 转换
```

### 5.1 两条路径

| 路径 | 条件 | 做法 |
|---|---|---|
| **透传快路径** | 入口协议 == 上游类型，且无需结构性归一化 | 对原始 JSON 做最小的 sjson 改写（模型映射、补 `tools[].type`），保留未知字段 |
| **canon 路径** | 跨协议，或同协议但需要结构归一化 | 入口 DTO → canon → 上游 DTO |

**为什么保留透传**：同协议时透传能保留客户端传入、但网关 DTO 未建模的字段（供应商扩展），避免"网关不认识就丢失"。

**什么时候必须走 canon**：

- 入口协议 != 上游协议
- Claude → Claude 且消息需要合并连续同角色
- Gemini 上游（入口永远不是 Gemini）
- 请求/响应需要做 usage 归一化之外的结构调整

透传路径仍然要解析关键字段（model、stream、messages 数量、max_tokens）做校验和用量统计。

## 6. OpenAI 适配器

### 6.1 URL 与请求头

```go
func (a *Adaptor) BuildURL(baseURL, model string, stream bool) string {
    return strings.TrimSuffix(baseURL, "/") + "/chat/completions"
}

func (a *Adaptor) BuildEmbeddingURL(baseURL string) string {
    return strings.TrimSuffix(baseURL, "/") + "/embeddings"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
    h.Set("Authorization", "Bearer "+apiKey)
    h.Set("Content-Type", "application/json")
    if stream {
        h.Set("Accept", "text/event-stream")
    } else {
        h.Set("Accept", "application/json")
    }
}
```

**`base_url` 约定**：完整的 API 根路径（含 `/v1`），适配器只拼能力路径。这样对路径结构不同的兼容网关更灵活。

### 6.2 canon → OpenAI 请求

| canon | OpenAI |
|---|---|
| `System` | 最前面插入 `role=system` 消息；多段合并 |
| `Messages` | 逐个映射；`tool` 角色对应 `role=tool` + `tool_call_id` |
| `Text` block | 字符串（单块）或 `content` 数组 |
| `Image` block | `{"type":"image_url","image_url":{"url":...}}` |
| `ToolUse` block | assistant 消息的 `tool_calls[]` |
| `ToolResult` block | `role=tool` 消息的 `content` |
| `Tools` | `{"type":"function","function":{name,description,parameters}}` |
| `ToolChoice` | `"auto"` / `"none"` / `"required"` / `{"type":"function","function":{"name":...}}` |
| `MaxTokens` | `max_tokens` |
| `Stop` | `stop` |
| `Stream` | `stream`；同时设 `stream_options.include_usage=true` |
| `Seed` / penalties | 同名透传 |

**必须处理的两处**：

1. 补全 `tools[].type`（客户端可能省略；部分严格上游会拒绝空字符串）
2. `n > 1` 在入口校验阶段就返回 400，适配器不再处理

### 6.3 OpenAI → canon 响应

- `choices[0].message.content` → `Text` block
- `choices[0].message.tool_calls[]` → `ToolUse` block（`arguments` 字符串放入 `Input`，保留原始 JSON）
- `finish_reason`：`stop`→`stop`，`length`→`length`，`tool_calls`→`tool_use`，`content_filter`→`content_filter`
- `usage.prompt_tokens` / `completion_tokens` → `Usage`

### 6.4 流式解析

OpenAI SSE 行格式 `data: <json>`，终止标记 `data: [DONE]`。解析时：

- `delta.content` → `EventTextDelta`
- `delta.tool_calls[]` → `EventToolCallDelta`（`id`、`function.name`、`function.arguments` 片段）
- `delta.reasoning_content`（部分兼容上游）→ `EventThinkingDelta`
- 最后一个带 `usage` 的 chunk → `EventMessageDelta` 携带 usage
- 流中的 `{"error":{...}}` → `EventError`
- `[DONE]` → `EventMessageStop`

```go
scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)   // 长行兜底
```

## 7. Claude 适配器

### 7.1 URL 与请求头

```go
func (a *Adaptor) BuildURL(baseURL, model string, stream bool) string {
    return strings.TrimSuffix(baseURL, "/") + "/messages"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
    h.Set("x-api-key", apiKey)
    h.Set("anthropic-version", "2023-06-01")
    h.Set("Content-Type", "application/json")
    if stream {
        h.Set("Accept", "text/event-stream")
    }
}
```

**注意**：Claude 用 `x-api-key` 而非 `Authorization: Bearer`，且必须带 `anthropic-version`。

### 7.2 canon → Claude 请求

| canon | Claude |
|---|---|
| `System` | 顶层 `system`；多段合并 |
| `Messages` | `role=user/assistant`；`tool_result` 放在 user 消息的 content 数组里 |
| `Text` block | `{"type":"text","text":...}` |
| `Image` block | `{"type":"image","source":{"type":"base64","media_type":...,"data":...}}` |
| `ToolUse` block | assistant 消息的 `{"type":"tool_use","id":...,"name":...,"input":...}` |
| `ToolResult` block | user 消息的 `{"type":"tool_result","tool_use_id":...,"content":...,"is_error":...}` |
| `Tools` | `{"name","description","input_schema"}` |
| `ToolChoice` | `{"type":"auto"}` / `{"type":"any"}` / `{"type":"tool","name":...}` |
| `MaxTokens` | **必填**；为 nil 时用渠道规则 `max_output_tokens` 或全局默认 4096 |
| `Stop` | `stop_sequences` |
| `TopK` | `top_k` |

### 7.3 消息角色交替

Claude 要求 `messages` 严格 user/assistant 交替。客户端可能传入连续同角色消息（从 OpenAI 迁移过来的常见情况）。canon 化后统一合并：

```go
func normalizeClaudeMessages(msgs []canon.Message) []canon.Message {
    if len(msgs) == 0 {
        return msgs
    }
    result := []canon.Message{msgs[0]}
    for _, msg := range msgs[1:] {
        last := &result[len(result)-1]
        if last.Role == msg.Role {
            last.Content = append(last.Content, msg.Content...)
            continue
        }
        result = append(result, msg)
    }
    // 首条必须是 user：插入一个空 user
    if result[0].Role != canon.RoleUser {
        result = append([]canon.Message{{Role: canon.RoleUser}}, result...)
    }
    return result
}
```

**合并规则**：同角色 content 直接拼接。文本与数组不区分——canon 里统一是 `[]ContentBlock`。

### 7.4 Claude → canon 响应

- `content[].text` → `Text` block
- `content[].tool_use` → `ToolUse` block
- `content[].thinking` → `Thinking` block（仅 Claude 上游会返回）
- `stop_reason`：`end_turn`/`stop_sequence`→`stop`，`max_tokens`→`length`，`tool_use`→`tool_use`，`refusal`→`content_filter`
- `usage.input_tokens` / `output_tokens` → `Usage`

### 7.5 流式解析

Claude SSE 有 `event:` 和 `data:` 两行：

```
event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'm"}}
```

映射：

| Claude 事件 | canon 事件 |
|---|---|
| `message_start` | `EventMessageStart`（带 model、input usage） |
| `content_block_start` (text/tool_use/thinking) | `EventContentBlockStart` |
| `content_block_delta` (`text_delta`) | `EventTextDelta` |
| `content_block_delta` (`input_json_delta`) | `EventToolCallDelta`（`partial_json` 片段） |
| `content_block_delta` (`thinking_delta`) | `EventThinkingDelta` |
| `content_block_stop` | `EventContentBlockStop` |
| `message_delta` | `EventMessageDelta`（stop_reason + output usage） |
| `message_stop` | `EventMessageStop` |
| `ping` | `EventPing` |
| `error` | `EventError` |

**终止事件**：`message_stop`（不是 `[DONE]`）。

## 8. Gemini 适配器

### 8.1 URL 与请求头

```go
func (a *Adaptor) BuildURL(baseURL, model string, stream bool) string {
    root := strings.TrimSuffix(baseURL, "/")
    if stream {
        return root + "/models/" + model + ":streamGenerateContent?alt=sse"
    }
    return root + "/models/" + model + ":generateContent"
}

func (a *Adaptor) BuildEmbeddingURL(baseURL, model string) string {
    return strings.TrimSuffix(baseURL, "/") + "/models/" + model + ":batchEmbedContents"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
    h.Set("x-goog-api-key", apiKey)
    h.Set("Content-Type", "application/json")
    if stream {
        h.Set("Accept", "text/event-stream")
    }
}
```

`base_url` 示例：`https://generativelanguage.googleapis.com/v1beta`。

### 8.2 canon → Gemini 请求

```json
{
  "systemInstruction": {"parts": [{"text": "..."}]},
  "contents": [
    {"role": "user", "parts": [{"text": "Hello"}]},
    {"role": "model", "parts": [{"text": "Hi"}]}
  ],
  "generationConfig": {
    "temperature": 0.7,
    "topP": 0.9,
    "topK": 40,
    "maxOutputTokens": 1024,
    "stopSequences": ["..."]
  },
  "tools": [{
    "functionDeclarations": [{"name": "...", "description": "...", "parameters": {...}}]
  }],
  "toolConfig": {
    "functionCallingConfig": {"mode": "AUTO"}
  }
}
```

| canon | Gemini |
|---|---|
| `RoleUser` | `role: "user"` |
| `RoleAssistant` | `role: "model"` |
| `Text` block | `{"text": ...}` |
| `Image`（base64） | `{"inlineData":{"mimeType":...,"data":...}}` |
| `Image`（URL） | `{"fileData":{"mimeType":...,"fileUri":...}}` |
| `ToolUse` | `{"functionCall":{"name":...,"args":...}}` |
| `ToolResult` | `{"functionResponse":{"name":...,"response":...}}` |
| `Tools` | `tools[].functionDeclarations[]` |
| `ToolChoice` | `toolConfig.functionCallingConfig.mode`：`AUTO` / `NONE` / `ANY` |
| `MaxTokens` | `maxOutputTokens` |
| `Stop` | `stopSequences` |

**不支持**：`Seed`、`PresencePenalty`、`FrequencyPenalty`、`ResponseFormat`。入口带了这些字段且目标是 Gemini 时返回 400 `invalid_request`，不静默丢弃。

**消息角色交替与首条约束**：Gemini 要求 `contents` 以 `role="user"` 开头且 `user` / `model` 交替。`CanonToGeminiRequest` 除合并连续同角色消息外，若首条消息为 `model`（例如来自 assistant prefill），会自动前置一条空文本的 `user` 消息，避免被 Gemini 上游 400 拒绝。

### 8.3 Gemini → canon 响应

```json
{
  "candidates": [{
    "content": {"role": "model", "parts": [{"text": "Hello"}]},
    "finishReason": "STOP"
  }],
  "usageMetadata": {
    "promptTokenCount": 12,
    "candidatesTokenCount": 5,
    "totalTokenCount": 17
  }
}
```

- `parts[].text` → `Text`
- `parts[].functionCall` → `ToolUse`（生成一个稳定的 `ID`，同一响应内保持一致）
- `parts[].inlineData` → `Image`
- `finishReason`：`STOP`→`stop`，`MAX_TOKENS`→`length`，`SAFETY`/`RECITATION`→`content_filter`，`OTHER`→`error`
- `usageMetadata` → `Usage`

### 8.4 流式解析

Gemini 的 SSE 只有 `data: {...}` 行，**没有 `[DONE]`**，流结束以 EOF 为准。因此 `StreamStatus.ExpectsTerminal = false`。

每个 chunk 是一个完整的 `GenerateContentResponse`，可能只含增量 parts。解析时：

- 文本片段 → `EventTextDelta`
- `functionCall` 可能分片到达；按 `name` + 出现顺序拼接 `args`
- 最后一个 chunk 带 `finishReason` + `usageMetadata` → `EventMessageDelta`
- EOF → `EventMessageStop`（由适配器在 scanner 结束后补发）

**注意**：Gemini 的 parts 没有稳定的 index。适配器按「第几个 functionCall」分配 index，保证渲染端能正确拼接。

## 9. 同协议透传快路径

### 9.1 适用条件

- 入口协议 == 上游渠道 `type`
- 入口不是 Claude，或 Claude 消息无需合并
- 请求不需要结构性归一化

### 9.2 做法

1. 解析入口请求做校验（model、stream、messages、max_tokens 等）
2. 用 `sjson.SetBytes` 改写 `model` 为映射后的上游名
3. OpenAI → OpenAI：补全 `tools[].type`
4. 原始 body 直接转发，保留网关未建模的字段
5. 响应/流式仍做最小解析，用于 usage 统计和终止事件判定

```go
func rewriteModel(raw []byte, upstreamModel string) ([]byte, error) {
    return sjson.SetBytes(raw, "model", upstreamModel)
}
```

**透传路径也必须走流式结局分类**（`done`/`error`/`incomplete`/`client_gone`），不能因为"只是转发"就跳过统计。

### 9.3 回退

如果透传路径解析出需要归一化的结构（例如 Claude 连续同角色消息），回退到 canon 路径。回退只发生在请求转发前，不影响重试语义。

## 10. 上游错误解析

上游返回非 2xx 时，适配器要尝试解析错误体，并归一化成 `GatewayError`：

```go
type UpstreamError struct {
    StatusCode int
    Code       string          // 上游错误码（如有）
    Message    string
    Raw        json.RawMessage // 脱敏前的原始体（只进内存）
}
```

三套格式：

| 上游 | 错误体 |
|---|---|
| OpenAI | `{"error":{"message":"...","type":"...","code":"..."}}` |
| Claude | `{"type":"error","error":{"type":"...","message":"..."}}` |
| Gemini | `{"error":{"code":400,"message":"...","status":"INVALID_ARGUMENT"}}` |

**规则**：

- 限制读取 4KB，防止巨大错误体
- 4xx（除 429）不可重试；429、5xx、网络错误可重试
- 5xx 的错误消息不透传给客户端（见 [10-security.md](10-security.md)）
- 解析失败时降级为通用 `upstream_error`，不能 panic
- 错误进入 `usage_logs.upstream_error` 前必须脱敏并截断到 512 字符

## 11. 新增一个上游类型

1. **判断能否复用现有适配器**：只是 URL 路径不同 → 不需要新适配器，改 `base_url` 即可
2. **实现 `ChatAdaptor` / `EmbeddingAdaptor`**，放在 `internal/relay/adaptor/<name>/`
3. **在 `protocol/convert` 增加 `xxx_to_canon.go` 和 `canon_to_xxx.go`**
4. **注册**：`r.chat["xxx"] = &xxx.Adaptor{}`
5. **数据库**：`channels.type` 的 CHECK 约束新增值
6. **测试**：黄金用例（固定 canon → 固定上游 JSON）+ `httptest` 模拟上游

**关键原则**：优先复用现有适配器。80% 的"新渠道"只是 `base_url` 不同，不需要写代码。

## 12. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| `base_url` 末尾的 `/` 没处理 | 拼出 `//chat/completions` | 统一 `TrimSuffix` |
| 流式 scanner buffer 太小 | 长行被截断 | 设 1MB |
| 没识别 `[DONE]` / `message_stop` | 流永不结束 | 显式判断终止事件 |
| 把 Gemini 的 EOF 当成异常 | 每次流式都记 `incomplete` | `ExpectsTerminal=false` |
| Claude 消息不交替直接透传 | 上游 400 | canon 化时合并同角色 |
| `tools[].type` 省略时透传空字符串 | 严格上游 400 | 补全为 `function` |
| 跨协议时静默丢弃字段 | 客户端以为生效 | 返回 400 并说明 |
| 透传路径跳过结局分类 | 用量与错误统计失真 | 透传也要解析终止事件 |
| 上游错误体无限制读取 | 内存占用 | `io.LimitReader` 4KB |
| 工具调用参数片段乱序 | 上游/客户端解析失败 | 按 index + 出现顺序拼接 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：同协议适配，不做互转） |
| 2026-11-05 | 收敛：canon 中间表示、OpenAI/Claude/Gemini 三上游、完整互转矩阵、透传快路径、错误归一化 |
| 2026-11-06 | 补充 `CanonToGeminiRequest` 对首条 `model` 消息（assistant prefill）前置空 `user` 的归一化规则 |