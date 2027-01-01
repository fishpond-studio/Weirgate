# API 契约

本文档定义 Weirgate 对客户端暴露的全部 HTTP 接口。**接口路径与字段一旦确定不得随意变更**——客户端依赖这些契约。

> 仓库内唯一的规格文档。产品概览、部署与开发流程见 [README.md](README.md)。

## 1. 通用约定

### Base URL

```
https://<host>/
```

- AI 协议接口在 `/v1` 下
- 管理接口在 `/api` 下
- 前端静态资源在 `/`（非 `/api`、非 `/v1` 的路径回落到 `index.html`）

### 认证

**AI 协议接口**（`/v1/*`）使用 Bearer Token；Anthropic 入口（`/v1/messages`）同时兼容官方 SDK 默认发送的 `x-api-key` 头（若同时携带，优先读取 `Authorization`）：

```http
Authorization: Bearer sk-xxxxxxxxxxxxxxxx
x-api-key: sk-xxxxxxxxxxxxxxxx
```

**管理接口**（`/api/*`）使用 OIDC 登录后的会话 Cookie：

```http
Cookie: weirgate_session=<opaque-session-id>
```

会话 Cookie 属性：`HttpOnly; Secure; SameSite=Lax; Path=/`。会话数据存 Redis，默认 7 天滑动过期。

**CSRF**：所有改变状态的 `/api/*` 请求（POST/PUT/DELETE）必须满足以下之一：

- `Origin` 头存在且与网关自己的 Origin 一致
- 或 `X-CSRF-Token` 头与 `weirgate_csrf` Cookie 的值一致（双提交）

不满足返回 403 `csrf_rejected`。

### 请求头

| Header | 必需 | 说明 |
|---|---|---|
| `Authorization` | `/v1/*` 二选一 | `Bearer <token>` |
| `x-api-key` | `/v1/messages` 可选 | Anthropic SDK 兼容鉴权头，传 `<token>` |
| `Cookie` | `/api/*` 必需 | 会话 Cookie |
| `Content-Type` | ✅ | `application/json` |
| `X-Request-Id` | ❌ | 客户端可自带；仅接受 `[A-Za-z0-9._-]{1,128}`，否则服务端生成 |
| `X-CSRF-Token` | 写操作二选一 | 与 CSRF Cookie 一致 |

### 响应头

| Header | 说明 |
|---|---|
| `X-Request-Id` | 回显或新生成的请求 ID，用于排查 |
| `X-Weirgate-Channel` | 实际服务的渠道 ID（**不暴露渠道名、base_url、key**） |
| `X-Weirgate-Attempts` | 上游尝试次数（1 表示未重试） |

### 统一错误格式

**OpenAI 协议**（`/v1/chat/completions`、`/v1/responses`、`/v1/embeddings`）：

```json
{
  "error": {
    "message": "...",
    "type": "invalid_request_error",
    "code": "model_not_found",
    "param": null
  }
}
```

**Claude 协议**（`/v1/messages`）：

```json
{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "message": "..."
  }
}
```

**管理接口**：

```json
{
  "success": false,
  "error": {
    "code": "forbidden",
    "message": "only the channel owner or an admin can modify this channel"
  }
}
```

### 错误码映射

| 网关错误码 | HTTP Status | OpenAI `type` | Claude `type` |
|---|---|---|---|
| `invalid_request` | 400 | `invalid_request_error` | `invalid_request_error` |
| `context_limit_exceeded` | 400 | `invalid_request_error` | `invalid_request_error` |
| `unauthorized` | 401 | `authentication_error` | `authentication_error` |
| `forbidden` | 403 | `permission_error` | `permission_error` |
| `csrf_rejected` | 403 | `permission_error` | `permission_error` |
| `model_not_found` | 404 | `invalid_request_error` | `not_found_error` |
| `rate_limited` | 429 | `rate_limit_error` | `rate_limit_error` |
| `rule_rejected` | 可配置 | `api_error` | `api_error` |
| `conversion_error` | 500 | `server_error` | `api_error` |
| `channel_unavailable` | 503 | `server_error` | `api_error` |
| `upstream_error` | 502 | `server_error` | `api_error` |
| `upstream_timeout` | 504 | `server_error` | `api_error` |

**透传原则**：上游返回结构化错误且状态码是 4xx 时，尽量原样透传上游 `error` 体，只补 `code` 字段。5xx 用网关自己的格式，避免泄露上游内部信息。上游错误可能来自与入口不同的协议，必须先转换成本文定义的格式。

**重定向**：网关**不跟随**上游的 3xx 响应。渠道密钥通过自定义头（`x-api-key` / `x-goog-api-key`）传输，`net/http` 在跨主机重定向时不会剥离这些头，跟随跳转等于把密钥交给跳转目标。因此上游返回 3xx 时，网关按上游错误处理并原样返回状态码与响应体，不做跳转。依赖 30x 做负载均衡的上游因此会表现为「上游返回 3xx」，需在渠道 `base_url` 直接配置到最终地址。

---

## 2. OpenAI 兼容接口

### 2.1 POST /v1/chat/completions

**请求体**

```json
{
  "model": "gpt-4o",
  "messages": [
    {"role": "system", "content": "You are a helpful assistant."},
    {"role": "user", "content": "Hello"}
  ],
  "temperature": 0.7,
  "max_tokens": 1024,
  "stream": false,
  "stop": ["\n\n"],
  "tools": [
    {
      "type": "function",
      "function": {
        "name": "get_weather",
        "description": "Get weather",
        "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}
      }
    }
  ],
  "tool_choice": "auto",
  "response_format": {"type": "text"},
  "user": "end-user-id"
}
```

**字段校验规则**

| 字段 | 规则 |
|---|---|
| `model` | 必填，非空，长度 ≤ 255 |
| `messages` | 必填，非空数组，长度 ≤ 10000 |
| `messages[].role` | 必须是 `system` / `user` / `assistant` / `tool` |
| `max_tokens` | 可选；若提供，必须在 `[1, 65536]` 内，超界返回 400 |
| `max_completion_tokens` | 同上，与 `max_tokens` 取较大值 |
| `temperature` | 可选；`[0, 2]` |
| `top_p` | 可选；`(0, 1]` |
| `n` | 可选；本期只支持 `1`，>1 返回 400 |
| `stream` | 可选；布尔 |
| `tools` | 可选；数组长度 ≤ 128 |
| `tools[].type` | 若省略，服务端补 `"function"`；若显式提供必须是 `function` 或 `custom` |

> **注意**：`max_tokens` 必须有上界。无界数值会进入上游用量统计，造成溢出或异常。这是 new-api 踩过的坑。

**非流式响应**

```json
{
  "id": "chatcmpl-...",
  "object": "chat.completion",
  "created": 1762300000,
  "model": "gpt-4o",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "Hello!"},
      "finish_reason": "stop"
    }
  ],
  "usage": {
    "prompt_tokens": 12,
    "completion_tokens": 5,
    "total_tokens": 17
  }
}
```

**流式响应**（`stream: true`）

```
Content-Type: text/event-stream

data: {"id":"chatcmpl-...","object":"chat.completion.chunk","created":...,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"id":"...","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"He"},"finish_reason":null}]}

data: {"id":"...","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]
```

**流式规则**：

- 必须以 `data: [DONE]` 结束（除非上游异常中断）
- 若上游中断，转发已完成的部分，然后关闭连接（**不补 `[DONE]`**）
- 若客户端断开，立即停止转发并释放上游连接
- 跨协议互转时，由网关按入口协议重新渲染事件序列，并遵守入口协议对应的流式结局约定
- **空闲保活**：下游静默 15 秒未见可转发事件时，网关写入 SSE 注释帧 `: ping`（以冒号开头，按 SSE 规范由客户端解析器自动忽略）。推理模型在首 token 前可能长时间思考，保活帧用于避免 nginx 等中间层按默认 60 秒读超时断开连接。保活帧不是数据事件，不计入用量，也不重置上游空闲计时器——上游卡住时仍会在 `relay.stream_idle_timeout`（默认 60 秒，可配 10–600 秒）到期后中止。若该配置小于 15 秒，上游空闲中止会先于保活发生，这是运维的显式选择

### 2.2 POST /v1/embeddings

**请求体**

```json
{
  "model": "text-embedding-3-small",
  "input": ["hello", "world"],
  "encoding_format": "float"
}
```

| 字段 | 规则 |
|---|---|
| `model` | 必填 |
| `input` | 必填；字符串或字符串数组；数组长度 ≤ 2048；单条长度 ≤ 8192 token |
| `encoding_format` | 可选；`float` 或 `base64` |

**响应**

```json
{
  "object": "list",
  "data": [
    {"object": "embedding", "index": 0, "embedding": [0.1, 0.2, ...]},
    {"object": "embedding", "index": 1, "embedding": [...]}
  ],
  "model": "text-embedding-3-small",
  "usage": {"prompt_tokens": 8, "total_tokens": 8}
}
```

**跨协议限制**：Claude 没有 embeddings 能力。若该模型只由 Claude 渠道提供，调度时跳过这些渠道；全部跳过则返回 `model_not_found`。OpenAI 入口的 embeddings 可以转发到 OpenAI 兼容或 Gemini 上游。

### 2.3 GET /v1/models

返回当前可用的对外模型列表（来自 `abilities`，不区分渠道）。

```json
{
  "object": "list",
  "data": [
    {"id": "gpt-4o", "object": "model", "created": 1762300000, "owned_by": "weirgate"},
    {"id": "claude-sonnet-4-6", "object": "model", "created": 1762300000, "owned_by": "weirgate"}
  ]
}
```

**实现要点**：从 `abilities` 表查 `enabled=true` 的模型，去重后返回。**不暴露渠道信息、不暴露 model_mapping 的上游名**。

### 2.4 POST /v1/responses

OpenAI Responses API 入口。网关在此入口上是**无状态**的：请求先翻译成 canon，再经既有 chat 适配器转发到任意上游（OpenAI 兼容 / Claude / Gemini），响应最后渲染回 Responses 格式。因此该入口**不走同协议透传**；`store` / `include` 只影响 OpenAI 侧的响应留存，网关接受但忽略。

**请求体**

```json
{
  "model": "gpt-4o",
  "input": [{"role": "user", "content": [{"type": "input_text", "text": "ping"}]}],
  "instructions": "be brief",
  "max_output_tokens": 1024,
  "temperature": 1,
  "stream": false,
  "tools": [{"type": "function", "name": "get_weather", "parameters": {"type": "object", "properties": {}}}],
  "tool_choice": "auto",
  "text": {"format": {"type": "text"}}
}
```

`input` 既可以是字符串，也可以是 item 数组。支持的 item 类型：`message`（`role` 取 `user` / `assistant` / `system` / `developer`）、`function_call`、`function_call_output`、`reasoning`（回放残留，直接忽略）。`content` part 支持 `input_text` / `output_text` / `text` / `input_image`（`image_url` 可为普通 URL 或 data URI）。

**字段映射**

| Responses 字段 | canon | 说明 |
|---|---|---|
| `instructions` | `system` | 置于 system 块最前 |
| `input[].content[]` | `messages[].content[]` | `input_text`→text、`input_image`→image |
| `function_call` | assistant 消息里的 `tool_use` 块 | `call_id` 作为工具调用 ID，缺省回落到 `id` |
| `function_call_output` | `tool_result` 块 | 必须带 `call_id`，否则 400 |
| `max_output_tokens` | `max_tokens` | 1–65536 |
| `tools[].{name,description,parameters}` | `tools[].{name,description,input_schema}` | Responses 的工具是扁平结构，无 `function` 嵌套层 |
| `tool_choice` | `tool_choice` | `auto` / `none` / `required` / `{"type":"function","name":...}` |
| `text.format` | `response_format` | `json_schema` 会重新包成 chat completions 的 `{name,description,schema,strict}` 形状；`type=json_schema` 时必须同时带 `name` 与 `schema`，否则 400 |
| `temperature` / `top_p` / `stream` | 同名 | |
| `reasoning.effort` | `reasoning_effort` | 原样转发给 OpenAI 兼容上游；Claude / Gemini 上游用各自的思考预算机制，忽略该字段而不报错，以免打断跨协议路由 |

**返回 400 的不支持项**：`previous_response_id` 与 `item_reference`（依赖 OpenAI 的响应留存）、`background`、`conversation`、`prompt`、`max_tool_calls`、`top_logprobs`、`input_file` content part、`tool_choice` 的 `allowed_tools` / `custom` 形式、`tools[].type` 为 `custom`（文本语法无法用 canon 表达）或任何托管工具（`web_search`、`file_search`、`code_interpreter`、`computer_use`、`mcp` 等，这些在 OpenAI 自己的基础设施内执行，无法中转）。

**接受但忽略**（canon 无对应字段，且不改变生成语义）：`store`、`include`、`stream_options`（Responses 侧只有 `include_obfuscation`，控制 OpenAI 的抗时序填充事件，网关不产生填充）、`reasoning.summary`、`metadata`、`service_tier`、`prompt_cache_key`、`safety_identifier`、`truncation`、`parallel_tool_calls`、`text.verbosity`。其中 `metadata`、`tools`、`tool_choice`、`max_output_tokens`、`temperature`、`top_p`、`reasoning`、`text`、`truncation` 会在响应里原样回显。

**非流式响应**

```json
{
  "id": "resp_...",
  "object": "response",
  "created_at": 1762300000,
  "status": "completed",
  "model": "gpt-4o",
  "output": [
    {"type": "message", "id": "msg_...", "status": "completed", "role": "assistant",
     "content": [{"type": "output_text", "text": "pong", "annotations": []}]}
  ],
  "usage": {
    "input_tokens": 5, "input_tokens_details": {"cached_tokens": 0},
    "output_tokens": 1, "output_tokens_details": {"reasoning_tokens": 0},
    "total_tokens": 6
  },
  "error": null,
  "incomplete_details": null
}
```

`output` 由 canon 内容块还原：thinking 块 → `reasoning` item（带 `summary`），连续 text 块 → 一个 `message` item，tool_use 块 → `function_call` item。`id` 始终为 `resp_*`：上游 chat completions 的 `chatcmpl-*` id 会被替换为新 id，仅当上游本身返回 `resp_*` 时保留。`status` 与 `incomplete_details` 由停止原因映射：正常结束 / 工具调用 → `completed`；长度截断 → `incomplete` + `{"reason":"max_output_tokens"}`；内容过滤 → `incomplete` + `{"reason":"content_filter"}`；上游失败 → `failed` + `error`。`usage.input_tokens_details.cached_tokens` 取 canon 的缓存读；canon 不单独统计推理 token，`output_tokens_details.reasoning_tokens` 恒为 0。

**流式响应**

SSE 每帧同时带 `event:` 名与 data 内的 `type` 字段，`sequence_number` 从 0 单调递增。canon 事件映射：

| canon 事件 | Responses SSE |
|---|---|
| `message_start` | `response.created`、`response.in_progress` |
| 首个文本增量 | `response.output_item.added`（message）+ `response.content_part.added` |
| `text_delta` | `response.output_text.delta` |
| `thinking_delta` | `response.output_item.added`（reasoning）+ `response.reasoning_summary_part.added` + `response.reasoning_summary_text.delta` |
| 工具调用块开始 | `response.output_item.added`（function_call） |
| `tool_call_delta` | `response.function_call_arguments.delta` |
| `content_block_stop` | 对应的 `...done` 帧（`output_text.done` + `content_part.done` / `function_call_arguments.done` / `reasoning_summary_text.done` + `reasoning_summary_part.done`）加 `response.output_item.done` |
| `message_delta` | 不产帧，仅累积 usage 与停止原因 |
| `message_stop` | 按停止原因渲染：正常结束 / 工具调用 → `response.completed`；长度截断或内容过滤 → `response.incomplete`（`incomplete_details.reason` 分别为 `max_output_tokens` / `content_filter`）；上游报错 → `response.failed`，并终止流 |

流式结束帧的 `usage` 与非流式一致，同样包含 `input_tokens_details.cached_tokens`（取 canon 缓存读）；未收到任何 usage 事件时省略该字段。

流中出错沿用 relay 既有语义：中断流、由 `usage_logs.end_reason` 记录，不补发 `response.failed`。

**用量记录**：`entry_protocol` 记为 `openai_responses`，`kind` 为 `chat`，token 数取自上游响应。

---

## 3. Anthropic Claude 接口

### 3.1 POST /v1/messages

**请求体**

```json
{
  "model": "claude-sonnet-4-6",
  "max_tokens": 1024,
  "system": "You are a helpful assistant.",
  "messages": [
    {"role": "user", "content": "Hello"},
    {"role": "assistant", "content": "Hi!"},
    {"role": "user", "content": "How are you?"}
  ],
  "temperature": 0.7,
  "stream": false,
  "stop_sequences": ["\n\nHuman:"],
  "tools": [
    {
      "name": "get_weather",
      "description": "Get weather",
      "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}
    }
  ],
  "tool_choice": {"type": "auto"}
}
```

**字段校验规则**

| 字段 | 规则 |
|---|---|
| `model` | 必填 |
| `max_tokens` | **必填**（Claude 协议要求）；`[1, 65536]` |
| `messages` | 必填；长度 ≤ 10000；`role` 只能是 `user` / `assistant` |
| `messages` 首条 | 必须是 `user` |
| `messages` 交替 | 必须 user/assistant 交替（连续同角色由网关合并，见下） |
| `system` | 可选；字符串或 content block 数组 |
| `tools` | 可选；长度 ≤ 128 |

**消息角色交替**：Claude 要求严格交替。若客户端传入连续同角色消息，网关**合并为一条**（content 数组拼接），不报错。这是为了兼容从 OpenAI 协议迁移过来的客户端。

**非流式响应**

```json
{
  "id": "msg_...",
  "type": "message",
  "role": "assistant",
  "model": "claude-sonnet-4-6",
  "content": [{"type": "text", "text": "I'm fine, thanks!"}],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "usage": {"input_tokens": 12, "output_tokens": 8}
}
```

**流式响应**

```
event: message_start
data: {"type":"message_start","message":{"id":"msg_...","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I'm"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}

event: message_stop
data: {"type":"message_stop"}
```

**流式规则**：必须按上述事件顺序输出；`message_stop` 是终止事件。跨协议互转时由网关重新生成事件序列。

---

## 4. 认证接口

### 4.1 GET /api/auth/login

浏览器跳转入口。生成 `state`、`nonce`、PKCE `code_verifier`，302 到 IdP 授权端点。

```
GET /api/auth/login?redirect=/channels
```

`redirect` 只允许站内相对路径（防止开放重定向）。

### 4.2 GET /api/auth/callback

IdP 回调。校验 `state`、用 `code` 换 token、验证 ID Token（签名、`iss`、`aud`、`exp`、`nonce`），创建/更新 `users`，写 Redis 会话，设置会话 Cookie 和 `weirgate_csrf` Cookie（非 HttpOnly，供前端读取做双提交），302 到 `redirect`。

失败返回 401 并渲染一个最小错误页，不泄露 IdP 返回的敏感信息。

### 4.3 POST /api/auth/logout

删除 Redis 会话并清除 Cookie。需要 CSRF 校验。

### 4.4 GET /api/auth/me

```json
{
  "success": true,
  "data": {
    "id": 1,
    "name": "Alice",
    "email": "alice@example.com",
    "role": "admin",
    "created_at": "2026-11-01T00:00:00Z"
  }
}
```

`role` 取值 `user` / `admin`。

---

## 5. 管理接口

所有 `/api/*` 接口需要有效会话。标注 **admin** 的接口还要求 `role=admin`，否则返回 403。

### 5.1 渠道管理（admin）

渠道配置属于管理面：**本节全部接口（含 `GET /api/models`）要求 `role=admin`**，普通用户返回 403。普通用户通过 `GET /api/model-stats`（§5.6）查看抽象后的模型状态指标。

#### GET /api/channels

```
GET /api/channels?type=openai&model=gpt-4o&status=1&mine=1&page=1&page_size=50
```

**响应**

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 1,
        "owner_id": 1,
        "owner_name": "Alice",
        "name": "openai-primary",
        "type": "openai",
        "models": ["gpt-4o", "gpt-4o-mini"],
        "priority": 10,
        "weight": 100,
        "status": 1,
        "health": "ok",
        "key_policy": {
          "strategy": "round_robin",
          "auto_disable": {
            "enabled": false,
            "threshold": 3,
            "status_codes": [401, 403],
            "keywords": []
          },
          "cooldown_minutes": 0
        },
        "keys_enabled": 1,
        "keys": [
          {
            "id": 12,
            "label": "主账号",
            "hint": "abcd",
            "weight": 0,
            "status": 1,
            "disabled_at": null,
            "disabled_until": null,
            "created_at": "2026-11-01T00:00:00Z",
            "updated_at": "2026-11-01T00:00:00Z"
          },
          {
            "id": 13,
            "label": "备用账号",
            "hint": "wxyz",
            "weight": 100,
            "status": 2,
            "disabled_at": "2026-11-30T02:11:00Z",
            "disabled_until": "2026-11-30T03:11:00Z",
            "created_at": "2026-11-01T00:00:00Z",
            "updated_at": "2026-11-30T02:11:00Z"
          }
        ],
        "quota_config": {
          "enabled": false,
          "url": "",
          "method": "",
          "auth_source": "",
          "auth_header": "",
          "auth_prefix": "",
          "headers": null,
          "body": "",
          "items": null
        },
        "quota_key_configured": false,
        "quota": {
          "state": "ok",
          "source": "newapi_balance",
          "checked_at": "2026-11-27T08:00:00Z",
          "stale": false,
          "items": [
            {
              "key": "key_balance",
              "label": "密钥额度",
              "remaining": 5,
              "unit": "usd"
            }
          ]
        },
        "created_at": "2026-11-01T00:00:00Z",
        "updated_at": "2026-11-01T00:00:00Z",
        "can_edit": true
      }
    ],
    "total": 1,
    "page": 1,
    "page_size": 50
  }
}
```

**字段可见性**：

| 字段 | admin |
|---|---|
| `name` / `type` / `models` / `priority` / `weight` / `status` / `health` / `base_url` / `model_mapping` / `quota_config` / `quota_key_configured` / `quota` | ✅ |
| `key_policy` / `keys_enabled` | ✅（所有可见该渠道的用户均返回） |
| `disabled_reason` | ✅（仅渠道停用时返回，取值 `manual` / `auto` / `keys_exhausted`；启用时**字段缺失**） |
| `keys` | ✅（权限门 `canEditChannel` 与 `base_url` / `model_mapping` 一致；本节接口要求 admin，故实际仅 admin 可见。无权限时**字段缺失**，不是空数组） |
| `keys[].key` / `api_key` / `quota_key` | ❌（永远不返回；`keys[].hint` 仅为末 4 位，`quota_key_configured` 仅表示是否已保存独立额度凭据） |

`can_edit` 表示当前用户是否有权修改（admin 恒为 `true`）。

**密钥池视图字段**：`keys_enabled` 为启用中的密钥数量（整数）。`keys` 每项字段如下，时间为 RFC3339 UTC 或 `null`：

| 字段 | 说明 |
|---|---|
| `id` | 密钥 ID，`PUT` 全量同步与 enable/disable 端点均以此定位 |
| `label` | 管理员填写的展示名，可为空 |
| `hint` | 明文密钥的**末 4 位**（不足 4 位则全给），仅用于让管理员区分同一账号的多个密钥 |
| `weight` | 权重，范围 `[0, 1000]` |
| `status` | 1=启用，2=已禁用（含自动摘除与人工停用） |
| `disabled_at` | 被摘除/停用的时刻；从未禁用为 `null` |
| `disabled_until` | 冷却到期时刻；`cooldown_minutes = 0`（只能人工恢复）时为 `null` |

**「耗尽」按 `status` 判定，不按可解密性**：连带停用渠道的收尾检查统计的是 `status=1` 的密钥。若某把密钥启用但其密文无法解密（例如 `ENCRYPTION_KEY` 被换过或数据损坏），缓存重建会把它排除在路由之外，但**不会**把它自动摘除、也不会因此停用渠道。这是刻意的：一把解不开的密钥属于运维故障而非凭据失效，若据此自动摘除，一个错误的 `ENCRYPTION_KEY` 会级联停用所有渠道且难以回滚。可观察信号是「`status=1` 但 `hint` 为空字符串」——`hint` 解密失败时留空，据此可定位坏密钥并人工替换。

密钥池的落库结构、调度策略与密钥级自动摘除规则见 `POST /api/channels` 下的说明。渠道视图（`GET /api/channels`、`GET /api/channels/:id`，以及创建/更新/删除与密钥启停端点的响应 `data`）字段一致。

#### GET /api/channels/:id

admin。返回单个渠道，响应 `data` 的字段与 `GET /api/channels` 的列表项完全一致（含 `key_policy` / `keys_enabled` / `keys`）。渠道不存在返回 HTTP 404 `not_found`。

#### POST /api/channels

admin 添加渠道，渠道进入共享池。

```json
{
  "name": "openai-primary",
  "type": "openai",
  "base_url": "https://api.openai.com/v1",
  "keys": [
    {"label": "主账号", "key": "sk-...", "weight": 0},
    {"label": "备用账号", "key": "sk-...", "weight": 100}
  ],
  "key_policy": {
    "strategy": "round_robin",
    "auto_disable": {"enabled": false, "threshold": 3, "status_codes": [401, 403], "keywords": []},
    "cooldown_minutes": 0
  },
  "models": ["gpt-4o", "gpt-4o-mini"],
  "model_mapping": {"gpt-4o": "gpt-4o-2024-08-06"},
  "priority": 10,
  "weight": 100,
  "status": 1
}
```

**校验**

| 字段 | 规则 |
|---|---|
| `name` | 必填，全局唯一，长度 ≤ 128 |
| `type` | `openai` / `claude` / `gemini` |
| `base_url` | 必填，合法 `http`/`https` URL，且是完整 API 根路径（含版本段） |
| `keys` | 必填；密钥池数组，1–64 项，每项 `{label?, key, weight?}`，见下。原单数 `api_key` 字段**已移除** |
| `models` | 必填，非空数组，每项长度 ≤ 255 |
| `model_mapping` | 可选；对象；将对外模型名映射为上游模型名，对外模型保存后自动纳入路由 |
| `priority` | 可选，默认 0 |
| `weight` | 可选，默认 0，范围 `[0, 1000]` |
| `status` | 可选，默认 1 |
| `auto_disable` | 可选；对象 `{enabled, threshold, latency_seconds, status_codes, keywords}`，见下（**渠道级**自动禁用） |
| `key_policy` | 可选；对象 `{strategy, auto_disable, cooldown_minutes}`，见下。省略时后端取默认值：`round_robin`、密钥级自动摘除关闭、`threshold` 3、`status_codes` `[401,403]`、`cooldown_minutes` 0 |
| `proxy_url` | 可选；出站代理 URL，scheme 限 `http/https/socks5/socks5h`，≤2048 字符；凭据加密落库，**永不返回**（视图仅 `proxy_configured: bool`）。更新时缺省/null 保持、`""` 清除 |
| `quota_config` | 可选；自定义上游额度查询配置，见下。`enabled=false` 时关闭自定义查询并恢复内置识别 |
| `quota_key` | 可选；`quota_config.auth_source=custom_key` 时必填，8–4096 字符且不含换行；AES-256-GCM 加密落库，**永不返回**。更新时留空保持旧凭据；切换为其它鉴权或关闭自定义查询时自动清除 |

校验失败统一返回 HTTP 400 `invalid_request`。

**渠道级自动禁用（`auto_disable`）**：`enabled` 开关；`threshold` 连续命中次数 `[1, 1000]`（默认 5）；`latency_seconds` 耗时阈值 `[0, 3600]`（0 表示不检查）；`status_codes` HTTP 状态码列表（≤50 项，100–599）；`keywords` 上游错误关键字列表（≤50 项，1–128 字符，不区分大小写）。任一条件命中即计一次失败，**连续** `threshold` 次后渠道自动停用（`status=2`），写 `channel.auto_disable` 审计（actor 为系统/NULL）；成功或未命中则清零计数。客户端取消（`end_reason=client_gone`，含传输层 499）**不计为命中，也不清零已有计数**，与 cooldown/用量错误口径一致——即使 `status_codes` 列入 499 或取消请求超过耗时阈值。计数在 relay 进程内存中，重启清零；**恢复为手动**（重新启用渠道）。

**密钥池（`keys`）**：渠道的上游凭据由「单个 API Key」升级为「密钥池」，落库于 `channel_keys` 表（`id` / `channel_id` / `position` / `label` / `key_enc` / `weight` / `status` / `disabled_at` / `disabled_until` / `created_at` / `updated_at`）。`position` 决定池内顺序，同时也是轮询次序；`status` 1=启用、2=已禁用；`weight` 范围 `[0, 1000]`。一个渠道至少 1 个密钥、至多 64 个。密钥以 AES-256-GCM 加密落库，**任何接口都不返回明文**（视图只给 `hint`，即末 4 位）。`channels.api_key_enc` 列已由迁移 0006 删除，存量渠道的单密钥被迁移为该渠道密钥池的第一行。

| 字段 | 规则 |
|---|---|
| `key` | 必填，8–4096 字符且不含换行；同一次提交内明文 `key` 不得重复 |
| `label` | 可选，≤128 字符且不含换行，仅用于区分同一账号的多个密钥 |
| `weight` | 可选，省略视为 0，范围 `[0, 1000]`；仅加权策略参与计算 |

**调度策略（`key_policy.strategy`）**

| 值 | 名称 | 说明 |
|---|---|---|
| `round_robin` | 轮询 | 默认。按池内顺序依次循环，分布最均匀 |
| `weighted_round_robin` | 加权轮询 | 按 `weight` 比例精确分配（游标在权重轴上推进，不是概率近似）；全部权重为 0 时退化为普通轮询 |
| `random` | 随机 | 每次独立等概率抽取；无共享游标，多副本部署天然均衡 |
| `weighted_random` | 加权随机 | 按 `weight` 概率抽取；全部权重为 0 时等概率 |
| `least_used` | 最少并发 | 选在途请求数最少的密钥；**并列最小负载的密钥之间轮转**（权重非零时按权重比例轮转），不是固定取池内第一把——否则空闲池会把串行流量全部压给第一把密钥。在途计数是**进程内**的，多副本部署时每个副本各自均衡 |

调度只在该渠道**启用中的密钥**之间进行；被自动摘除或人工停用的密钥不参与。轮询游标与在途计数都是进程内状态，重启后从零开始。`key_policy` 其余字段范围：`auto_disable.threshold` `[1, 1000]`；`auto_disable.status_codes` ≤50 项、每项 100–599；`auto_disable.keywords` ≤50 项、每项 1–128 非空白字符；`cooldown_minutes` `[0, 10080]`（7 天）。

**密钥级自动摘除（`key_policy.auto_disable`）**：与上面的渠道级 `auto_disable` 是**两个独立的层**，互不影响：

| 层 | 配置字段 | 判定条件 | 触发动作 | 恢复 |
|---|---|---|---|---|
| 渠道级 | `auto_disable_*` | 耗时阈值、状态码、错误关键字 | 停用整个渠道（`status=2`、abilities 置 false） | 人工 |
| 密钥级 | `key_auto_disable_*` | 仅状态码、错误关键字（**无耗时条件**：慢密钥仍然可用，摘掉它只会把延迟转移到下一个密钥） | 只摘除该密钥，同渠道其余密钥继续服务 | 冷却到期自动，或人工 |

两层的失败计数都按「连续」计：一次成功、一次不匹配条件的失败、一次触发、以及进程重启，都会清零。客户端主动断开（`end_reason=client_gone`，含传输层 499）**既不计入也不清零**任何一层的连续失败计数。密钥级默认状态码为 `[401, 403]`（凭据失效的典型信号），渠道级默认为空数组（不配置就不触发）。

摘除后 `disabled_at` 记时间；`cooldown_minutes > 0` 时写 `disabled_until = 摘除时刻 + 冷却时长`，到期后由缓存重建循环（默认 30 秒一次）自动放回池中，因此**实际恢复时刻可能比 `disabled_until` 晚最多一个重建周期**；若该渠道是因全灭而停用，同一次回收会一并恢复渠道（见下方「全灭与恢复」）。回收是尽力而为的维护动作，其失败只记日志，不会阻塞路由缓存刷新。`cooldown_minutes = 0` 时 `disabled_until` 为 `null`，表示只能人工恢复。

**特殊规则（全灭与恢复）**：当一个渠道的最后一个可用密钥被摘除时（自动摘除或人工停用皆然），整个渠道会被连带停用（`status` 置 2、abilities 置 false），并额外写一条渠道审计。

渠道停用时会记录 `disabled_reason`，取值三种，**只有 `keys_exhausted` 允许自动恢复**：

| `disabled_reason` | 含义 | 冷却到期是否自动启用渠道 |
| --- | --- | --- |
| `keys_exhausted` | 仅因密钥池全灭而停用 | **是**——密钥归队的同一次回收里，渠道与 abilities 一并恢复，写 `channel.auto_enable` 审计 |
| `manual` | 管理员手动停用（`PUT` 置 `status=2` 或 `DELETE`） | 否 |
| `auto` | 渠道级自动禁用命中 | 否（沿用手动恢复语义） |

因此「整池失效 + 配置了冷却」的渠道可以自愈，而管理员手动关掉的渠道永远不会自己开回来。原因显式落库而非按状态推断：管理员可能在一个密钥恰好全部禁用的渠道上手动停用，推断会误开。迁移 0007 把存量停用渠道回填为 `manual`（来源不明时不授予自动恢复）。

**原因不被覆盖**：`keys_exhausted` 只在渠道**由启用态转为停用态**的那一刻写入。若渠道此前已因 `manual` 或 `auto` 停用，之后再停用（或自动摘除）最后一把可用密钥**不会**改写原因——否则冷却到期就会撤销管理员的手动停用。创建时即 `status=2` 的渠道记为 `manual`。

同理，`PUT` 的 `status` **只在值真正发生变化时**才算重新表态：重发渠道当前已有的 `status=2`（面板表单每次保存都会带上该字段）**不会**把 `keys_exhausted` 改写成 `manual`，因此编辑一个已停用渠道的标签等无关字段不会静默取消它的冷却自愈。只有「启用 → 停用」的跃迁才记为 `manual`。

人工重新启用某个密钥**不会**自动把渠道启用回来（该次回收没有密钥归队，不触发恢复），渠道恢复必须是显式操作。

**创建成功后**：同一事务写 `channels` + `channel_keys` + `abilities` + `audit_logs`；提交后触发缓存重建。

#### PUT /api/channels/:id

admin。字段同 POST，但所有字段可选。原单数 `api_key` 字段**已移除**。

**特殊规则（`keys` 全量同步）**：`keys` 的语义是**全量同步**，不是增量修改。

- 整个 `keys` 字段缺失 → 不改动密钥池，其它字段照常更新。
- 提供 `keys`（必须至少 1 项）→ 提交后的密钥池与数组完全一致，**数组顺序即池内顺序**（`position`），可用于调整轮询次序。
- 每项带 `id` 表示更新该已存密钥：`key` 传空字符串或省略表示**保留库里原密钥**，传非空表示替换；不带 `id` 表示新增，此时 `key` 必填。
- 提交后未出现的原有 `id` 会被**删除**。
- `id` 必须属于该渠道，重复 `id` 报错。
- 密钥的启用/停用状态**不能**通过本接口修改（避免保存表单时把已摘除的失效密钥误放回池中），必须使用下面的 enable / disable 端点。
- 若同步后密钥池为空，返回 HTTP 400 `invalid_request`。
- **同步后收尾检查**：全量同步是「最后一把可用密钥消失」的第三条路径（另两条是自动摘除与人工停用）。若同步后渠道仍处启用态但已无启用密钥（例如删掉启用中的行、只留下已停用的行再保存），同一事务内会连带停用渠道并记 `keys_exhausted`，abilities 一并置 false，避免出现「面板显示启用、请求全部失败」的渠道。

`key_policy` 可单独更新，省略即不改。修改 `models` / `priority` / `weight` 时，同一事务内重建该渠道的 `abilities`。

#### POST /api/channels/:id/keys/:keyId/enable

admin，无请求体。人工启用一个被自动摘除或人工停用的密钥（`status` 置 1，清除 `disabled_at` / `disabled_until`）。

#### POST /api/channels/:id/keys/:keyId/disable

admin，无请求体。人工停用一个密钥（`status` 置 2），停用后该密钥不参与调度。

两个端点的响应 shape 与既有渠道端点一致：`{"success":true,"data":<渠道视图>}`。成功后触发路由缓存重建，并分别写 `channel_key.enable` / `channel_key.disable` 审计。**错误**：渠道不存在 → 404 `not_found`；`keyId` 不属于该渠道 → 404 `not_found`（消息 `channel key not found`）；非 owner/admin → 403 `forbidden`。人工启用密钥**不会**连带把已停用的渠道启用回来。

#### DELETE /api/channels/:id

admin。软删除（`status = 2`），同时把 `abilities.enabled` 置为 `false`。**不物理删除**，保留历史用量关联。

#### POST /api/channels/:id/test

admin。测试已保存渠道的连通性。

```json
{
  "model": "gpt-4o",
  "prompt": "Say hello"
}
```

**响应**

```json
{
  "success": true,
  "data": {
    "ok": true,
    "latency_ms": 412,
    "model": "gpt-4o",
    "upstream_model": "gpt-4o-2024-08-06",
    "error": null
  }
}
```

**实现要点**：走完整的 relay 流程（含协议转换），但**不写 usage_logs**、不参与规则统计。用一个内部标记区分。

#### POST /api/channels/fetch-models

admin。代理上游模型目录，供渠道表单勾选模型。请求体 `{type, base_url, api_key, proxy_url?, channel_id?, key_id?}`（`api_key` 可为空，兼容无鉴权上游；传 `channel_id` 时空 `proxy_url`/`api_key` 回退到已存渠道的解密值，编辑态无需回显密钥）；网关按协议拼接 `GET {base_url}/models` 并设置对应鉴权头，10 秒超时，响应体上限 1 MiB。**不跟随重定向**（含代理 client）：net/http 会把鉴权头复制到重定向请求，跟随 302 等于把上游密钥交给跳转目标，故重定向一律按上游错误处理。

**带外探测的凭据口径**：`POST /api/channels/fetch-models`、`POST /api/channels/test`、`POST /api/channels/quota/test` 这三个针对「未落库草稿配置」的接口**继续使用单数 `api_key`**，不接受 `keys` 数组。可选字段 `key_id`（整数）仅在传了 `channel_id` 回退到已存渠道时有意义，用于指定探测该渠道密钥池中的哪一个密钥；不传则用该渠道的第一个启用密钥（全部禁用时退化为池中第一个）。显式传了 `api_key` 时以显式值优先（沿用既有「显式凭据覆盖已存值」规则）。`key_id` 不属于该渠道 → HTTP 400 `invalid_request`，消息 `key_id does not belong to this channel`。

**响应**：`{"success":true,"data":{"items":["gpt-4o",...]}}`（去重、字典序；Gemini 的 `models/` 前缀已剥离）。上游不可达或非 200 返回 502 `upstream_error`。

#### GET /api/channels/:id/quota

admin。返回该渠道最近一次额度快照，**不触发上游请求**。未查询过时返回 `state=unknown`。快照只在进程内缓存，重启后需重新刷新；查询失败不会影响渠道列表、健康状态或 AI 转发。

#### POST /api/channels/:id/quota

admin。强制刷新单个渠道的额度快照，响应为 `{"success":true,"data":<quota>}`。额度属于辅助信息，即使上游不支持或查询失败也返回 HTTP 200，通过 `state` / `error` 表达；仅渠道不存在返回 404，服务未配置返回 503。

#### POST /api/channels/quota/refresh

admin。批量刷新当前页渠道，请求体 `{"ids":[1,2,3]}`；`ids` 必填、去重后 1–50 个。响应为 `{"success":true,"data":{"items":{"1":<quota>,"2":<quota>}}}`。服务端并发最多 4 个，同一渠道并发刷新合并为一次；单个失败不影响其他渠道，批量总超时 15 秒。

#### POST /api/channels/quota/test

admin。脚本配置保存前的草稿测试，请求体 `{channel_id?, base_url, api_key?, proxy_url?, quota_key?, quota_config, key_id?}`；仅支持 `quota_config.mode=script`。编辑已保存渠道时可传 `channel_id`，显式提供的凭据覆盖已存值，留空则回退到已存值（回退时 `api_key` 取自密钥池，`key_id` 口径见 `POST /api/channels/fetch-models`）。响应 shape 与单渠道刷新一致；无效草稿返回 HTTP 400，脚本运行结果（含失败）返回 HTTP 200。**不写数据库、不更新缓存、不使已有快照失效**，并复用批量刷新的并发限制与 CSRF 校验。

**额度快照契约**

| 字段 | 说明 |
|---|---|
| `state` | `ok` / `unsupported` / `error` / `unknown` |
| `source` | `openrouter_credits` / `deepseek_balance` / `moonshot_balance` / `newapi_balance` / `sub2api_balance` / `response_headers` / `custom`；未知或无来源时省略 |
| `checked_at` | 最近一次实际查询时间；未查询时省略 |
| `last_success_at` | 最近一次成功查询时间；查询失败并保留上次成功数据时存在 |
| `stale` | 最近一次成功快照超过 5 分钟；失败时若保留旧数据也可能为 `true` |
| `items` | 额度项；`ok` 时非空，未知/不支持时为空；查询失败时可保留上次成功项 |
| `error` | `{code,message,retry_after_seconds?}`；仅 `state=error` 时存在，不包含上游响应体、URL 或密钥 |

额度项字段：`key`（稳定标识）、`label`（展示名）、`scope`（可选，币种等范围）、`limit` / `used` / `remaining`（可选数值）、`unit`（`usd` / `cny` / 上游币种 / `requests` / `tokens`）、`window`（可选时间窗口）、`reset_at`（可选 RFC3339）、`unlimited`（可选布尔）、`plan_name` / `extra`（脚本可返回的套餐名与补充说明）。数值字段不知道时省略，**不得用 0 代替未知**。

**自定义额度查询（`quota_config`）**

支持 `declarative`（表单 + JSON Pointer）与 `script`（JavaScript）两种模式，公共字段如下；未设置 `mode` 的旧配置按 `declarative` 处理。

```json
{
  "mode": "declarative",
  "enabled": true,
  "timeout_seconds": 10,
  "refresh_interval_minutes": 5
}
```

| 字段 | 规则 |
|---|---|
| `mode` | `declarative`（默认）/ `script` |
| `timeout_seconds` | HTTP 请求超时，1–30 秒，默认 10 |
| `refresh_interval_minutes` | 面板打开时按到期时间自动刷新的间隔，0–1440 分钟；0 表示仅手动，默认 0 |

`declarative` 配置示例：

```json
{
  "quota_config": {
    "enabled": true,
    "mode": "declarative",
    "timeout_seconds": 10,
    "refresh_interval_minutes": 5,
    "url": "https://quota.example.com/api/balance?tenant=acme",
    "method": "POST",
    "auth_source": "custom_key",
    "auth_header": "X-API-Key",
    "auth_prefix": "Token ",
    "headers": {"X-Tenant": "acme"},
    "body": "{\"period\":\"month\"}",
    "items": [
      {
        "key": "account_balance",
        "label": "账户余额",
        "scope": "账户",
        "unit": "cny",
        "window": "month",
        "remaining_path": "/data/balance",
        "unlimited_path": "/data/unlimited",
        "reset_path": "/data/reset_at",
        "divisor": 100
      }
    ]
  },
  "quota_key": "custom-quota-credential"
}
```

| 字段 | 规则 |
|---|---|
| `enabled` | 开启后优先于内置 provider，对 OpenAI 官方、Claude 等协议也生效；默认关闭 |
| `url` | 必填，1–2048 字符；仅 `http`/`https`，允许 query，禁止 userinfo 与 fragment；不得在 URL 中放密钥 |
| `method` | `GET` / `POST`，默认 `GET` |
| `auth_source` | `none`（默认）/ `channel_key`（复用渠道 API Key）/ `custom_key`（独立加密 Key） |
| `auth_header` | 鉴权头名称，默认 `Authorization`；仅 `channel_key` / `custom_key` 使用，必须是合法 HTTP Header 名 |
| `auth_prefix` | 鉴权值前缀，默认空；如 `Bearer ` / `Token `，≤128 字符且不含换行 |
| `headers` | 可选静态请求头，最多 20 项；名称合法、值 ≤1024 字符且无换行；禁止 `Authorization`、`Proxy-Authorization`、`Cookie`、`Host`、`Content-Length`、`Transfer-Encoding`、`Connection` |
| `body` | 可选 JSON 字符串，≤16 KiB；仅 `POST` 可用；非空时设置 `Content-Type: application/json` |
| `items` | 必填，1–20 项；`key` 在渠道内唯一，`label` 1–80 字符，`unit` 1–32 字符，`window` 可为空或 `minute` / `day` / `month` |
| `limit_path` / `used_path` / `remaining_path` | 可选 JSON Pointer；至少配置一个额度值路径或 `unlimited_path` |
| `unlimited_path` | 可选 JSON Pointer，目标必须是布尔值；`true` 表示不限量 |
| `reset_path` | 可选 JSON Pointer，目标为 RFC3339 字符串或 Unix 秒（字符串/数字），转换为 UTC RFC3339 |
| `divisor` | 数值换算除数，默认 1；必须有限、`>0` 且 `≤1e12`，例如上游返回分时填 `100` |

`script` 模式保存 `script`（1–32768 字符），不使用 `url` / `method` / `headers` / `body` / `items` 字段：

```js
({
  request: {
    url: "{{baseUrl}}/quota",
    method: "POST",
    headers: { Authorization: "Bearer {{apiKey}}" },
    body: { period: "month" }
  },
  extractor: function (response) {
    const data = response.body.data ?? response.body
    return {
      isValid: true,
      planName: data.plan_name,
      remaining: data.remaining,
      unit: "USD",
      window: "month",
      reset_at: data.reset_at,
      extra: data.extra
    }
  }
})
```

脚本在 Goja 隔离环境运行，不提供 `fetch`、`require`、文件、进程或网络 API；HTTP 仅由 Go 执行。支持变量 `{{baseUrl}}`、`{{apiKey}}`（要求 `auth_source=channel_key`）、`{{quotaKey}}`（要求 `auth_source=custom_key`），凭据按 JavaScript 字符串转义后替换，应放在字符串字面量中使用。`request` 支持 GET/POST、最多 20 个头和 ≤16 KiB 的 JSON Body；禁止 `Cookie`、`Host`、`Content-Length`、`Transfer-Encoding`、`Connection`、`Proxy-Authorization`。`extractor(response)` 可读取 `status`、`ok`、`headers`、`text`、`body`，返回单个额度对象或 1–20 个额度对象组成的数组；每项包含 `isValid` 及额度字段，`window` 支持 `minute` / `hour` / `day` / `week` / `month` / `year`。任一返回项 `isValid=false` 时整个快照为不支持；空数组、超过 20 项或非法字段返回 `invalid_response`。脚本执行累计上限 5 秒，超时返回 `script_timeout`；函数调用栈上限 256 层，Goja→Go 边界的 getter/导出异常（包括不可捕获的中断与栈溢出）统一转为受控失败，错误信息保持脱敏。Goja 不提供堆内存硬上限，脚本配置权限须限制给可信 Admin，并由部署侧内存限制兜底。

内置官方编程套餐模板覆盖 Kimi For Coding、智谱 GLM（国内/国际）、MiniMax、OpenCode Go、Ollama Cloud、小米 MiMo Token Plan。模板复用渠道 API Key，不使用 OAuth 或浏览器 Cookie；智谱使用原始 Key 请求头，其余使用 Bearer。模板默认请求对应官方额度域名，可同时返回多个时间窗口；不包含 OpenAI/Claude 官方套餐预设。官方端点与响应字段参考 [cc-switch](https://github.com/farion1231/cc-switch)（MIT）。

JSON Pointer 遵循 RFC 6901 的 `/` 分段、`~0`（`~`）与 `~1`（`/`）转义，支持对象与数组下标。数值可来自 JSON 数字或可解析的字符串；保留零值，未知字段不得用 0 代替。配置的任一取值路径缺失、类型错误或 JSON 无效时，整个快照返回 `error=invalid_response`，不回显上游内容。

自定义查询复用渠道出站代理和同一套安全边界：HTTP 超时由 `timeout_seconds` 配置（默认 10 秒）、总体超时 15 秒、响应体 ≤1 MiB、拒绝重定向、错误脱敏。URL 由 Admin 显式配置，允许访问内网/私有上游，因此部署侧需限制管理权限与网关出站网络；不把“允许内网”当作对不可信用户的 SSRF 防护。审计仅记录 `quota_query.enabled`，不记录 URL、请求头、请求体或任何凭据。

**自动识别顺序与边界**

1. `quota_config.enabled=true` 时优先执行自定义查询，`source=custom`；关闭后恢复以下内置识别。
2. 未开启自定义查询时，OpenAI 官方与 Claude 渠道不查询额度，直接返回 `unsupported`；不影响这两种协议的正常转发。
3. 已知供应商按主机匹配：OpenRouter 查询 `/api/v1/credits`，DeepSeek 查询 `/user/balance`，Moonshot 查询 `/v1/users/me/balance`。
4. 其他 OpenAI 兼容渠道依次探测 `/api/usage/token`（new-api）、`/v1/usage`（sub2api）及上述供应商接口；new-api 的 `total_available` 按 `500000` 折算为美元，`unlimited_quota=true` 时展示不限量密钥额度，并保留可用的账户额度。
5. 回退方式：同源 `GET /models`，解析 `x-ratelimit-limit-*`、`x-ratelimit-remaining-*` 与 `x-ratelimit-reset-*` 响应头；Gemini 仅在上游实际返回可识别额度头时可用，否则为 `unsupported`。
6. 所有查询复用渠道已保存的 API Key 与出站代理；10 秒连接/请求超时、总查询上限 15 秒、响应体上限 1 MiB；**不跟随重定向**，避免把鉴权头转发给其他主机。
7. 成功快照缓存 5 分钟，错误缓存 1 分钟，不支持缓存 1 小时；手动刷新绕过缓存。失败时保留上次成功数据并标记 `last_success_at` / `stale`。额度不参与调度、不自动禁用渠道，也不写 `usage_logs`。

#### POST /api/channels/test

admin。**瞬态测活**：用未落库的渠道配置 `{type, base_url, api_key, model, prompt?, proxy_url?, channel_id?, key_id?}` 走一次真实 relay 探测（`channel_id` 与 `key_id` 回退规则同 `POST /api/channels/fetch-models`），响应 shape 与 `POST /api/channels/:id/test` 相同。校验与创建一致（`api_key` ≥ 8，`model` 1–255）。不写 usage_logs、不落库。

#### GET /api/models

admin。返回当前 `abilities` 中启用的对外模型列表，供面板的渠道/规则表单选择。

```json
{
  "success": true,
  "data": {
    "items": ["gpt-4o", "claude-sonnet-4-6", "gemini-2.5-pro"]
  }
}
```

与 `/v1/models` 的区别：走会话鉴权，不暴露渠道信息。

### 5.2 渠道规则

规则属于渠道配置，**读写均要求 admin**（与 §5.1 一致）。所有变更写 `audit_logs`。

#### GET /api/channels/:id/rules

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 3,
        "channel_id": 1,
        "rule_type": "concurrency",
        "config": {"limit": 8, "action": "queue", "queue_timeout_seconds": 5},
        "enabled": true,
        "created_by": 1,
        "created_at": "2026-11-01T00:00:00Z",
        "updated_at": "2026-11-01T00:00:00Z"
      }
    ]
  }
}
```

#### POST /api/channels/:id/rules

```json
{
  "rule_type": "cooldown",
  "config": {
    "consecutive_failures": 5,
    "failure_rate": 0.5,
    "min_requests": 10,
    "window_seconds": 60,
    "cooldown_seconds": 300
  },
  "enabled": true
}
```

**校验**：`rule_type` 必须是六种之一；`config` 按类型校验，非法配置返回 400，不落库：

| `rule_type` | `config` 字段 |
|---|---|
| `time_window` | `windows`（每项含 `days`、`start`、`end`），可选 `timezone`、`action`（`skip` / `reject`） |
| `usage_percent` | `basis`（`channel_total` / `channel_model` / `custom`）、`period`（`day` / `week` / `month`）、`metric`（`tokens` / `requests`）、`threshold_percent`（1–100）；`basis=custom` 时必填正整数 `baseline`；可选 `timezone` |
| `concurrency` | `limit`、`action`（`queue` / `reject`）、`queue_timeout_seconds` |
| `context_limit` | `max_context_tokens`、`max_output_tokens` |
| `cooldown` | `consecutive_failures`、`failure_rate`、`min_requests`、`window_seconds`、`cooldown_seconds`、`max_cooldown_seconds` |
| `reject` | `status_code`、`message`、`until` |

#### PUT /api/rules/:id

更新 `config` / `enabled`。规则类型不可改（改类型等价于删除新建）。

#### DELETE /api/rules/:id

物理删除。删除后触发缓存重建。

### 5.3 令牌管理

#### GET /api/tokens

返回当前用户的令牌。admin 可加 `user_id` 查询他人。

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 1,
        "user_id": 1,
        "name": "prod-key",
        "status": 1,
        "expires_at": "2027-01-01T00:00:00Z",
        "created_at": "2026-11-01T00:00:00Z"
      }
    ],
    "total": 1
  }
}
```

**注意**：`key_hash` 不返回，原文更不返回。

#### POST /api/tokens

```json
{
  "name": "prod-key",
  "expires_at": "2027-01-01T00:00:00Z",
  "daily_token_limit": 1000000
}
```

admin 可以额外传 `user_id` 为他人创建。

`daily_token_limit` 可选,单位是 prompt+completion token 数,按 **UTC 日** 计,0 或省略表示不限。超限的 token 在其后当天的 `/v1/*` 请求返回 429 `rate_limited`。计数存 Redis,不是账本——usage_logs 仍是计费与审计的准绳。准入仅读取当前累计值、请求完成后才异步累加且不做预扣,因此高并发在途请求(尤其是长流式请求)可能超出当日上限,属于 best-effort 预算控制。

**响应**（唯一一次返回明文 key）

```json
{
  "success": true,
  "data": {
    "id": 1,
    "key": "sk-abcdef123456...",
    "name": "prod-key",
    "expires_at": "2027-01-01T00:00:00Z",
    "daily_token_limit": 1000000
  }
}
```

**实现要点**：生成 32 字节随机串 → 拼成 `sk-` 前缀 → 计算 SHA-256 → 存哈希。明文只在响应中出现一次，**不落库、不写日志**。

#### PATCH /api/tokens/:id

本人或 admin。只改每日 token 上限,不改 key。

```json
{"daily_token_limit": 2000000}
```

`daily_token_limit` 必填,`>= 0`,0 表示不限。响应为更新后的 token 视图。

#### DELETE /api/tokens/:id

本人或 admin。物理删除。已发出的请求不受影响（鉴权在请求入口已完成）。

### 5.4 用户管理（admin）

#### GET /api/users

```
GET /api/users?role=admin&status=1&page=1&page_size=50
```

#### PUT /api/users/:id/role

```json
{"role": "admin"}
```

**限制**：不能把最后一个 admin 降级；不能修改自己的角色（避免误操作锁死）。

角色变更立即生效：会话中间件每请求查库取 live `role`/`status`，不信任登录时冻结在会话里的角色快照（会话滑动续期，否则被降级者会无限期保留旧权限）。

#### PUT /api/users/:id/status

```json
{"status": 2}
```

禁用用户后，其所有 token 立即失效（鉴权时检查 `users.status`），其已有会话也在下一次请求时被拒绝（会话中间件每请求查库校验 `status`）。不能禁用最后一个 admin。

### 5.5 系统配置（admin）

#### GET /api/settings

返回所有配置项（key/value/updated_at/updated_by）。

#### PUT /api/settings

```json
{"key": "relay.max_retries", "value": 2}
```

**校验**：key 必须在白名单内；value 按配置项类型校验；写入前校验，非法拒绝。写入后写 `audit_logs` 并立即重载配置快照（不等 30s）。

**模型白名单**：`relay.model_allowlist`（字符串数组）非空时，网关只服务其中的模型名，其余模型的 `/v1/*` 请求在渠道选择前返回 `model_not_found`（与「模型不存在」不可区分，不泄露上游存在性）。空数组表示允许全部，这是默认值。匹配对的是解析后的**公开模型名**，因此渠道 `model_mapping` 暴露的别名照常可用。

#### GET /api/notify-settings

admin。返回 `notify_settings` 全部记录。

> **当前状态：仅存储，不发送。** 本版本只提供通知配置的读写。`internal/notify` 尚未实现任何 Notifier（Telegram / 飞书 / 企微 / Slack 均无发送逻辑），规则引擎也没有通知事件出口，因此写入的配置不会产生任何推送，`enabled` 字段当前不驱动任何行为。发送能力将在后续版本接入。

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 1,
        "scene": "error_rate",
        "channel": "feishu",
        "enabled": true,
        "config": {"threshold": 0.1},
        "updated_at": "2026-11-01T00:00:00Z",
        "updated_by": 1
      }
    ]
  }
}
```

`config` 只含非敏感配置；Bot Token / webhook secret 仍走环境变量。由于发送能力尚未接入，本版本不会读取这些凭据，也不会校验 `config` 内部的字段语义（只校验它是 JSON object 且不超过 4 KiB）。

#### PUT /api/notify-settings

admin。按 `(scene, channel)` upsert。

```json
{
  "scene": "error_rate",
  "channel": "feishu",
  "enabled": true,
  "config": {"threshold": 0.1}
}
```

`scene` 必须是 `usage_hourly` / `usage_daily` / `error_rate` / `channel_circuit` / `rule_trigger`；`channel` 必须是 `telegram` / `feishu` / `wecom` / `slack`。写入与 `audit_logs` 同事务。

| 字段 | 规则 |
|---|---|
| `enabled` | 必填，布尔 |
| `config` | 必填，JSON object，请求体中 ≤ 4KB（按原始 JSON 字节计，非落库后的 JSONB 体积）；内部字段不校验（各场景字段语义随发送实现落地），但必须是 object，不能是 `null` / 数组 / 标量 |
| `id` | 只读。GET 返回；PUT 请求体中忽略 |
| `updated_by` | 只读。最后修改者的用户 ID；行从未被写过时为 `null`（`users` 行被删后亦回落 `null`） |

**响应**：返回 upsert 后的完整记录，形状与 GET 的 `items` 元素一致。

```json
{
  "success": true,
  "data": {
    "id": 1,
    "scene": "error_rate",
    "channel": "feishu",
    "enabled": true,
    "config": {"threshold": 0.1},
    "updated_at": "2026-11-01T00:00:00Z",
    "updated_by": 1
  }
}
```

### 5.6 用量查询

**权限**：普通用户只能查询自己的用量；admin 可以查全量或按 `user_id` 过滤。handler 层强制注入 `user_id`，不依赖客户端传参。

#### GET /api/usage/summary

```
GET /api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&group_by=model
```

| 参数 | 规则 |
|---|---|
| `start` / `end` | 必填，RFC3339；跨度 ≤ 31 天 |
| `group_by` | 可选：`model` / `channel` / `user` / `entry_protocol` / `kind`；默认 `model` |
| `user_id` | 可选，仅 admin 有效 |

**响应**

```json
{
  "success": true,
  "data": {
    "range": {"start": "...", "end": "..."},
    "total": {
      "requests": 15234,
      "prompt_tokens": 8123456,
      "completion_tokens": 2345678,
      "errors": 123,
      "avg_latency_ms": 823
    },
    "items": [
      {"key": "gpt-4o", "requests": 8901, "prompt_tokens": 5123456, "completion_tokens": 1234567, "errors": 45, "avg_latency_ms": 712}
    ]
  }
}
```

**错误口径**：`errors` 统计 `status_code >= 400` 或 `end_reason` 为 `error` / `incomplete` 的请求；`client_gone` 不计为错误（含非流式断开产生的 499）。

**分组截断**：`items` 最多返回 100 组，按请求数降序、key 升序取前 100；`total` 是全量聚合，不受截断影响。分组数超过 100 时，`items` 之和不等于 `total`。

#### GET /api/usage/timeseries

```
GET /api/usage/timeseries?start=...&end=...&interval=hour&model=gpt-4o&channel_id=2
```

| 参数 | 规则 |
|---|---|
| `interval` | `hour` / `day`；hour 跨度 ≤ 7 天，day 跨度 ≤ 90 天 |
| `start` / `end` | 必填，RFC3339 |
| `model` / `channel_id` | 可选过滤 |
| `user_id` | 可选，仅 admin 有效 |

**数据源**：`hour` 查询已完成的整点读 `usage_hourly`；当前小时回落明细表。`day` 由 `usage_hourly` 聚合。

**响应**

```json
{
  "success": true,
  "data": {
    "interval": "hour",
    "range": {"start": "...", "end": "..."},
    "items": [
      {"bucket": "2026-11-01T10:00:00Z", "requests": 120, "prompt_tokens": 45000, "completion_tokens": 12000, "errors": 2, "avg_latency_ms": 780}
    ]
  }
}
```

`items` 按 `bucket` 升序；无数据的 bucket 不输出（前端补零）。

#### GET /api/usage/logs

```
GET /api/usage/logs?start=...&end=...&request_id=...&model=gpt-4o&channel_id=2&status=error&page=1&page_size=100
```

| 参数 | 规则 |
|---|---|
| `page_size` | 默认 100，最大 1000 |
| `status` | `all` / `success` / `error`；默认 `all` |
| `request_id` | 可选，精确匹配 |
| `user_id` | 可选，仅 admin 有效 |

`status=error` 匹配 `status_code >= 400` 或 `end_reason IN ('error','incomplete')`；`client_gone` 不算错误（含非流式断开产生的 499）。

**响应**：`usage_logs` 原始记录，`upstream_error` 已脱敏。普通用户看不到他人记录。

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 101,
        "request_id": "8f14e45f-ceea-4f7a-9c2e-6a1b2c3d4e5f",
        "user_id": 1,
        "token_id": 3,
        "channel_id": 2,
        "entry_protocol": "openai",
        "kind": "chat",
        "model": "gpt-4o",
        "upstream_model": "gpt-4o-2024-11-20",
        "is_stream": true,
        "prompt_tokens": 12,
        "completion_tokens": 8,
        "status_code": 200,
        "error_code": null,
        "end_reason": "done",
        "latency_ms": 1200,
        "first_token_ms": 300,
        "retry_count": 0,
        "upstream_error": null,
        "created_at": "2026-11-01T10:00:00Z"
      }
    ],
    "total": 1,
    "page": 1,
    "page_size": 100
  }
}
```

`items` 按 `created_at DESC, id DESC` 排序。`start` / `end` 必填，跨度 ≤ 31 天。

#### GET /api/usage/totals

登录用户可用。**恒以会话用户为 scope**（忽略 `user_id` 参数），返回本人近 24h 与历史全量聚合，供仪表盘个人统计卡片。无跨度上限（全量扫描本人记录）。

```json
{
  "success": true,
  "data": {
    "last_24h": { "requests": 2, "prompt_tokens": 12, "completion_tokens": 12, "errors": 0, "avg_latency_ms": 51 },
    "all_time": { "requests": 9, "prompt_tokens": 100, "completion_tokens": 50, "errors": 1, "avg_latency_ms": 40 }
  }
}
```

#### GET /api/model-stats

登录用户可用（双角色）。近 **12 小时**按模型聚合的状态指标，并合并渠道目录中无流量的模型（指标为 `null` / 0）。

```json
{
  "success": true,
  "data": {
    "window_hours": 12,
    "items": [
      {
        "model": "gpt-4o",
        "requests": 10,
        "errors": 1,
        "success_rate": 0.9,
        "avg_latency_ms": 200,
        "throughput_tps": 250
      }
    ]
  }
}
```

- `success_rate` = (requests − errors) / requests；errors 语义与用量查询一致（`client_gone` 不计错误）。
- `throughput_tps` = Σcompletion_tokens ÷ Σlatency_seconds（输出吞吐，含首字节等待）。
- 无流量模型：`requests=0`，三个指标均为 `null`。面板状态阈值：≥99% 正常，≥95% 降级，<95% 异常。

#### GET /api/usage/analysis（admin）

```
GET /api/usage/analysis?start=2026-11-01T00:00:00Z&end=2026-11-08T00:00:00Z
```

数据看板：选定时间段（≤90 天）的总览与按模型拆分。`total` / `items[]` 字段：`requests`、`prompt_tokens`、`completion_tokens`、`cache_read_tokens`、`cache_write_tokens`、`errors`、`avg_latency_ms`、`success_rate`、`throughput_tps`、`rpm`（requests ÷ 区间分钟数）、`tpm`（总 Token ÷ 区间分钟数）。无数据时速率指标为 `null`/0。分流饼图由前端基于 `items` 按 Token 或按请求计算占比。

#### GET /api/usage/ranking

```
GET /api/usage/ranking?start=...&end=...&kind=model|user
```

登录用户可用。Token 消耗排行榜（按 prompt+completion 降序，LIMIT 50），时间段 ≤366 天。`kind=user` 时返回用户 ID 与名称，且受 `ranking.user_ranking_enabled` 控制：设为 0 时普通用户返回 403 `ranking_disabled`，**管理员始终可见**。`kind` 默认 `model`。响应 `items[]`：`rank`、`key`、`name`、`requests`、`prompt_tokens`、`completion_tokens`、`total_tokens`、`errors`。

**缓存 Token 口径**：`cache_read_tokens` / `cache_write_tokens` 贯穿明细、汇总与分析。OpenAI `prompt_tokens_details.cached_tokens` 与 Gemini `cachedContentTokenCount` 计为缓存读（隐式缓存无写入）；Anthropic `cache_read_input_tokens` / `cache_creation_input_tokens` 分别计为读/写。同协议透传路径与转换路径口径一致。

### 5.7 审计日志（admin）

```
GET /api/audit-logs?actor_user_id=1&object_type=channel&object_id=1&start=...&end=...&page=1&page_size=100
```

返回管理操作记录（谁、何时、对什么、改前改后）。`before` / `after` 中的 `api_key` 等敏感字段已脱敏。

`object_type` 取值含 `channel`、`channel_key`（后者的 `object_id` 为密钥 ID）与 `notify_setting`。通知配置（`object_type=notify_setting`）的动作为 `notify_setting.update`，其 `object_id` 是 `scene:channel` 复合串（如 `error_rate:feishu`）而非数字 ID —— 该表按 `(scene, channel)` upsert，复合串比 row id 更稳定；`before` / `after` 只含 `scene`、`channel`、`enabled`、`config`、`updated_by` —— 其中 `before.updated_by` 是「上一次是谁改的」，这个信息在别处读不到。**注意这里区分两个语义**：`notify_settings.updated_by` 是带 `ON DELETE SET NULL` 外键的当前值，用户被删后该行回落 `null`；而 `audit_logs.before` / `after` 是写入时固化的 JSONB 快照，没有外键约束，**用户删除后历史快照中的 `updated_by` 数字原样保留**，不会级联改写或匿名化。审计消费方若需把快照里的 ID 解析成当前用户名，须自行容忍「用户已不存在」的情况。不含 `id`（对象身份见 `object_id`）与 `updated_at`（审计行自身的 `created_at` 已记录同一时刻）。**`before` 有两种例外形态**：首次创建时为 `null`（无前像）；两个管理员并发首次写同一 `(scene, channel)` 时，败者的 `before` 记为 `{"concurrent_create": true}` —— 该事务的前像已被对方的写入覆盖且不可恢复，故以此标记如实记录竞态，而非伪造字段值。审计消费方按固定字段清单解析 `before` 时需容忍这两种形态。密钥级动作清单：`channel_key.auto_disable`（连续失败自动摘除，actor 为系统/NULL）、`channel_key.enable`、`channel_key.disable`（人工启停）；渠道级另有 `channel.auto_enable`（冷却到期使全灭渠道自愈，actor 为系统/NULL）；其 `before` / `after` 只有 `label`、`weight`、`status`、`disabled_at`、`disabled_until`，**绝不含密钥明文或密文**。渠道（`object_type=channel`）的审计视图另外新增 `key_policy`（策略名）、`key_auto_disable`（布尔）、`keys_total`、`keys_enabled`、`disabled_reason` 五个字段。

### 5.8 健康检查与指标

#### GET /health

无需认证。

```json
{
  "status": "ok",
  "version": "1.0.0",
  "uptime_seconds": 3600,
  "checks": {
    "postgres": "ok",
    "redis": "ok",
    "channel_cache_age_seconds": 12
  }
}
```

**失败时**返回 503，`status` 为 `degraded`，`checks` 里标出失败项。Redis 故障返回 `degraded` 但仍 200（AI 流量可降级运行）。

#### GET /metrics

Prometheus 格式。**应用层不做认证**，部署时必须只监听内网或由反向代理限制访问。

M1 已实现的指标：`weirgate_http_requests_total`、`weirgate_http_request_duration_seconds`、`weirgate_auth_token_total`、`weirgate_auth_session_total`、`weirgate_auth_oidc_login_total`、`weirgate_rate_limited_total`。渠道、规则、用量、通知相关指标随对应模块在 M2–M7 接入。

M5 起用量指标已接入：`weirgate_usage_records_total`、`weirgate_usage_dropped_total`、`weirgate_usage_batch_flush_total{status}`、`weirgate_usage_batch_size`、`weirgate_usage_fallback_file_total`、`weirgate_usage_aggregate_total{status}`、`weirgate_usage_snapshot_age_seconds`。

M7 部署补充：`weirgate_data_dir_writable`（Gauge，1/0；启动时对落盘兜底数据目录做写探测后置位，0 表示兜底失效，属 Critical 告警）。

---

## 6. 限流响应

超过限流时返回 429，带 `Retry-After` 头：

```http
HTTP/1.1 429 Too Many Requests
Retry-After: 30
X-RateLimit-Limit: 100
X-RateLimit-Remaining: 0
X-RateLimit-Reset: 1762300030

{
  "error": {
    "message": "Rate limit exceeded. Retry after 30 seconds.",
    "type": "rate_limit_error",
    "code": "rate_limited"
  }
}
```

**限流维度**：

- 按 Token：默认 100 次/分钟
- 按模型：默认无限制，可按模型配置
- 按 IP：仅对未认证请求和 `/api/auth/login` 生效
- 管理接口按会话：默认 300 次/分钟

---

## 7. 兼容性与互转说明

### 7.1 已支持的上游参数

| 协议 | 参数 | 说明 |
|---|---|---|
| OpenAI | `temperature` / `top_p` / `stop` / `seed` / `presence_penalty` / `frequency_penalty` | 透传或映射到 canon |
| OpenAI | `tools` / `tool_choice` | 转成 canon 工具定义 |
| OpenAI | `response_format` | 仅在 OpenAI 上游保留；其他上游无法表达时返回 400 |
| OpenAI | `stream_options.include_usage` | 由网关处理，不依赖上游 |
| Claude | `temperature` / `top_p` / `top_k` / `stop_sequences` | 透传或映射 |
| Claude | `tools` / `tool_choice` | 转成 canon 工具定义 |
| Claude | `thinking` | 仅 Claude 上游保留；其他上游无法表达时返回 400 |

### 7.2 跨协议互转的关键规则

| 场景 | 处理 |
|---|---|
| OpenAI `system` 消息 → Claude | 提取为 Claude 顶层 `system`；多条 system 合并 |
| Claude `system` → OpenAI | 转为 `role=system` 消息，放在最前 |
| OpenAI `max_tokens` 省略 → Claude | Claude 必填；用渠道规则的 `max_output_tokens` 或全局默认 4096 |
| Claude `max_tokens` → OpenAI/Gemini | 转为 `max_tokens` / `maxOutputTokens` |
| OpenAI `tools` → Claude `tools` | `function.parameters` → `input_schema` |
| OpenAI `tool_choice` → Claude | `auto`→`{"type":"auto"}`；`required`→`{"type":"any"}`；指定函数→`{"type":"tool","name":...}` |
| Claude `stop_sequences` → OpenAI `stop` | 直接映射 |
| 图片 content part | OpenAI `image_url` ↔ Claude `image` ↔ Gemini `inlineData`/`fileData` |
| Gemini `functionCall` → OpenAI `tool_calls` | 生成 `tool_call_id` 并保持同一响应内一致 |
| 上游 finish_reason 映射 | `stop`/`end_turn`/`STOP` → `stop`；`length`/`max_tokens`/`MAX_TOKENS` → `length`；内容过滤 → `content_filter` |

**原则**：

- 能无损映射的字段直接映射
- 入口协议有、上游协议无法表达的字段，**不静默丢弃**，返回 400 `invalid_request` 并说明原因
- 上游返回但入口协议无法表达的字段，可以丢弃（例如上游的思考过程在 OpenAI 非流式响应里没有位置），但要在 `usage_logs.upstream_model` 之外不做额外承诺
- 所有转换方向必须有固定输入和输出的黄金用例测试，覆盖 OpenAI、Claude、Gemini 之间的六个转换方向

### 7.3 明确不支持

| 参数/能力 | 原因 |
|---|---|
| `n > 1` | 本期不支持多候选，返回 400 |
| `logprobs` | 上游支持度不一，透传可能导致上游报错 |
| OpenAI `functions`（旧版） | 已废弃，用 `tools` |
| Claude `betas` 参数 | 稳定性不足 |
| Realtime / WebSocket / 任务型 API | 本期范围外 |
| Gemini 作为入口协议 | 只作为上游；入口收敛为 OpenAI/Claude |

**原则**：不确定是否支持的参数，**不静默丢弃**，而是明确返回 400 并说明原因。静默丢弃会导致客户端以为生效了。

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：ADMIN_TOKEN、无 OIDC、无互转） |
| 2026-11-05 | 收敛：OIDC 会话 + 角色、渠道 owner 权限、规则 CRUD、模型映射、用量权限过滤、审计日志、跨协议互转规则 |
| 2026-11-05 | M3：`/v1/messages` 补充兼容 Anthropic SDK 的 `x-api-key` 鉴权头 |
| 2026-11-18 | M5：补充 `/api/usage/timeseries` 与 `/api/usage/logs` 的响应契约与排序规则；渠道列表 `health` 字段随健康快照落地；登记 M5 用量指标 |
| 2026-11-22 | PR #7 评审修正：明确 `/api/usage/summary` 分组 `LIMIT 100` 截断口径（`total` 不受影响） |
| 2026-11-25 | M6：渠道管理（含规则、`/api/models`）收紧为 admin 专属；新增 `POST /api/channels/fetch-models`、`POST /api/channels/test`（瞬态测活）、`GET /api/usage/totals`、`GET /api/model-stats`（12h 模型状态） |
| 2026-11-25 | M6 PR-3：渠道 `auto_disable` 策略（连续失败 N 次自动停用、手动恢复）；用量全链路缓存 Token 计量；新增 `GET /api/usage/analysis`（admin 数据看板）与 `GET /api/usage/ranking`（双角色排行榜，用户榜可关）；渠道可选出站代理（http/https/socks5/socks5h，加密落库永不返回，探测端点支持 channel_id 回退） |
| 2026-11-27 | 渠道列表新增 `quota` 快照；新增 `GET /api/channels/:id/quota`、`POST /api/channels/:id/quota` 与 `POST /api/channels/quota/refresh`，支持 OpenRouter、DeepSeek、Moonshot、new-api、sub2api 和响应头回退 |
| 2026-11-27 | 新增 `quota_config` / `quota_key` 自定义额度查询契约：GET/POST、静态头、JSON 请求体、三种鉴权、独立加密 Key、JSON Pointer 多额度项、除数与重置时间 |
| 2026-11-27 | 扩展 `quota_config.mode=script`、超时/刷新间隔与 `POST /api/channels/quota/test` 草稿测试；快照额度项新增 `plan_name` / `extra` |
| 2026-11-27 | M7 部署（PR #13）：登记 `weirgate_data_dir_writable` gauge（落盘兜底数据目录可用性，启动写探测置位） |
| 2026-11-28 | 额度脚本明确 256 层调用栈上限与 getter/导出异常收敛语义 |
| 2026-11-30 | 新增 `POST /v1/responses`（OpenAI Responses API）入口契约：字段映射、不支持项与忽略项、非流式响应、SSE 事件映射、`entry_protocol=openai_responses` |
| 2026-11-30 | canon 新增 `reasoning_effort`：`/v1/chat/completions` 与 `/v1/responses`（`reasoning.effort`）均转发给 OpenAI 兼容上游，Claude / Gemini 上游忽略而不报错 |
| 2026-11-30 | PR #23 评审修正：Responses id 始终为 `resp_*`（不转发 `chatcmpl-*`）；流式 `message_stop` 按停止原因渲染 `completed` / `incomplete` / `failed`；流式 usage 补报缓存读；`json_schema` 强制要求 `name` 与 `schema`；流式生命周期回显 `instructions` |
| 2026-12-02 | 独立复核修复：`keys` 全量同步补「无可用密钥则连带停用渠道」的收尾检查；`PUT` 的 `status` 仅在值真正变化时才重设 `disabled_reason`（重发未变值不再取消冷却自愈）；`Pick` 防御分支释放已持有的规则租约；冷却回收改为先锁渠道行再改密钥，与另两条路径锁顺序一致 |
| 2026-12-02 | 渠道停用原因与冷却自愈：迁移 0007 新增 `channels.disabled_reason`（`manual` / `auto` / `keys_exhausted`，存量停用回填 `manual`）并删除与唯一约束重复的 `idx_channel_keys_channel`；冷却到期回收密钥时，因全灭而停用的渠道连同 abilities 一并恢复并写 `channel.auto_enable` 审计，手动停用与渠道级自动禁用不受影响；`least_used` 并列最小负载改为轮转；视图新增 `disabled_reason` |
| 2026-12-02 | 渠道密钥池：新增 `channel_keys` 表与迁移 0006（删除 `channels.api_key_enc`，存量单密钥迁为池内第一行）；`POST` / `PUT /api/channels` 请求体的 `api_key` 改为 `keys`（`PUT` 为全量同步，数组顺序即池内顺序）；渠道视图新增 `key_policy` / `keys_enabled`（所有人可见）与 `keys`（仅 owner 或 admin，`hint` 为末 4 位）；新增五种调度策略与密钥级自动摘除（无耗时条件、可选冷却、末位密钥被摘除时连带停用渠道）；新增 `POST /api/channels/:id/keys/:keyId/enable|disable`；三个带外探测接口新增可选 `key_id`；审计新增 `channel_key` 对象类型与三个动作 |
| 2026-12-02 | 落地 `GET/PUT /api/notify-settings`：补充 PUT 响应体、`id` 只读语义与 `config` 必须为 object 的校验口径 |
| 2026-12-03 | notify-settings 评审跟进：视图与文档补 `updated_by`（只读，从未写过为 `null`）；`config` 加 4KB 上限；审计取值清单登记 `notify_setting` 类型、`notify_setting.update` 动作与 `scene:channel` 复合 `object_id`；补记 `before` 的两种例外形态（首次创建为 `null`、并发创建竞态为 `{"concurrent_create":true}`） |
| 2026-12-03 | notify-settings 第二轮评审跟进：审计 `before` / `after` 增列 `updated_by`（原先该赋值不进审计视图，为死代码），并写明不含 `id` / `updated_at` 的理由；`config` 上限澄清为「请求体原始字节」而非落库体积 |
| 2026-12-03 | 更正：区分 `notify_settings.updated_by`（外键 `ON DELETE SET NULL`，用户删除后回落 `null`）与 `audit_logs.before/after` 的 JSONB 快照（无外键，历史 ID 原样保留、不级联匿名化） |
| 2026-12-05 | 流式响应新增空闲保活：下游静默 15 秒写入 SSE 注释帧 `: ping`，防中间层默认 60 秒读超时断开；保活不计用量、不重置上游空闲计时器 |
| 2026-12-05 | 明确转发链路不跟随上游 3xx：自定义密钥头（`x-api-key` / `x-goog-api-key`）在跨主机重定向时不会被 `net/http` 剥离，跟随跳转等于泄露渠道密钥；3xx 原样返回，依赖 30x 做负载均衡的上游需在 `base_url` 配到最终地址 |
| 2026-12-05 | 标注 `GET/PUT /api/notify-settings` 当前仅存储不发送：Notifier 与规则引擎事件出口尚未接入，`enabled` 不驱动任何行为 |
| 2026-12-05 | 客户端 IP 口径：`X-Forwarded-For` 仅采信最右一跳（直连代理追加），左侧条目视为调用方可控；非法值（空段、尾逗号、主机名、IPv6 zone）回落到 `RemoteAddr`，避免 `audit_logs.ip` 的 `INET` 转换失败导致管理操作 500。仅支持一层可信代理 |
| 2026-12-05 | 新增 `PATCH /api/tokens/:id` 与 `POST /api/tokens` 的 `daily_token_limit`：按 UTC 日的每 token 用量上限，超限返回 429；计数存 Redis，`usage_logs` 仍是账本 |
| 2026-12-05 | 新增 `relay.model_allowlist` 配置：非空时只服务列出的公开模型名，其余在渠道选择前返回 `model_not_found`；`GET /v1/models` 同样按白名单过滤，列表不会暴露被拒模型 |
| 2026-12-05 | 新增 `WEIRGATE_ENCRYPTION_KEY_PREVIOUS` 与 `weirgate -reencrypt-secrets`：支持不停机加密密钥轮换，旧密文经 ring 兜底解密后改写为新密钥 |
| 2026-12-05 | 用量明细页新增按当前过滤条件导出 CSV（全部分页，UTF-8 BOM，公式注入转义） |
