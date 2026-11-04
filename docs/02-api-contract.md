# 02 · API 契约

本文档定义 Weirgate 对客户端暴露的全部 HTTP 接口。**接口路径与字段一旦确定不得随意变更**——客户端依赖这些契约。

## 1. 通用约定

### Base URL

```
https://<host>/
```

所有 AI 协议接口在 `/v1` 下；管理接口在 `/api` 下。

### 认证

AI 协议接口使用 Bearer Token：

```http
Authorization: Bearer sk-xxxxxxxxxxxxxxxx
```

管理接口使用独立的 Admin Token（环境变量配置）：

```http
Authorization: Bearer <ADMIN_TOKEN>
```

### 请求头

| Header | 必需 | 说明 |
|---|---|---|
| `Authorization` | ✅ | `Bearer <token>` |
| `Content-Type` | ✅ | `application/json` |
| `X-Request-Id` | ❌ | 客户端可自带；不传则服务端生成 |

### 响应头

| Header | 说明 |
|---|---|
| `X-Request-Id` | 回显或新生成的请求 ID，用于排查 |
| `X-Weirgate-Channel` | 实际服务的渠道 ID（便于排查，**不暴露渠道名**） |
| `X-Weirgate-Attempts` | 尝试次数（1 表示未重试） |

### 统一错误格式

**OpenAI 协议**（`/v1/chat/completions`、`/v1/embeddings`）：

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

### 错误码映射

| 网关错误码 | HTTP Status | OpenAI `type` | Claude `type` |
|---|---|---|---|
| `invalid_request` | 400 | `invalid_request_error` | `invalid_request_error` |
| `unauthorized` | 401 | `authentication_error` | `authentication_error` |
| `model_not_found` | 404 | `invalid_request_error` | `invalid_request_error` |
| `rate_limited` | 429 | `rate_limit_error` | `rate_limit_error` |
| `channel_unavailable` | 503 | `server_error` | `api_error` |
| `upstream_error` | 502 | `server_error` | `api_error` |
| `upstream_timeout` | 504 | `server_error` | `api_error` |

**透传原则**：如果上游返回了结构化错误，且状态码是 4xx，尽量原样透传上游的 `error` 体，只补 `code` 字段。5xx 则用网关自己的格式，避免泄露上游内部信息。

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

> **注意**：`max_tokens` 必须有上界。无界数值会进入上游计价和用量统计，造成溢出或异常计费。这是 new-api 踩过的坑，见其 `relay/helper/valid_request.go` 的 `maxTokensLimit`。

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

### 2.3 GET /v1/models

返回当前 Token 所属分组可用的模型列表。

```json
{
  "object": "list",
  "data": [
    {"id": "gpt-4o", "object": "model", "created": 1762300000, "owned_by": "weirgate"},
    {"id": "claude-sonnet-4-6", "object": "model", "created": 1762300000, "owned_by": "weirgate"}
  ]
}
```

**实现要点**：从 `abilities` 表查 `(group_name, enabled=true)` 的模型，去重后返回。**不暴露渠道信息**。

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
| `messages` 交替 | 必须 user/assistant 交替（连续同角色需合并，见下） |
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

**流式规则**：必须按上述事件顺序输出；`message_stop` 是终止事件。

---

## 4. 管理接口

所有管理接口需要 `Authorization: Bearer <ADMIN_TOKEN>`。

### 4.1 渠道管理

#### GET /api/channels

```
GET /api/channels?group=default&status=1&page=1&page_size=50
```

**响应**

```json
{
  "success": true,
  "data": {
    "items": [
      {
        "id": 1,
        "name": "openai-primary",
        "protocol": "openai",
        "base_url": "https://api.openai.com",
        "models": ["gpt-4o", "gpt-4o-mini"],
        "group_name": "default",
        "priority": 10,
        "weight": 100,
        "status": 1,
        "created_at": "2026-11-01T00:00:00Z",
        "updated_at": "2026-11-01T00:00:00Z"
      }
    ],
    "total": 1,
    "page": 1,
    "page_size": 50
  }
}
```

**注意**：`api_key` 字段**永远不返回**。

#### POST /api/channels

```json
{
  "name": "openai-primary",
  "protocol": "openai",
  "base_url": "https://api.openai.com",
  "api_key": "sk-...",
  "models": ["gpt-4o", "gpt-4o-mini"],
  "group_name": "default",
  "priority": 10,
  "weight": 100,
  "status": 1
}
```

**校验**

| 字段 | 规则 |
|---|---|
| `name` | 必填，唯一，长度 ≤ 128 |
| `protocol` | 必须是 `openai` 或 `claude` |
| `base_url` | 必填，必须是合法 URL，且 scheme 为 `http`/`https` |
| `api_key` | 必填，长度 ≥ 8 |
| `models` | 必填，非空数组，每项长度 ≤ 255 |
| `group_name` | 可选，默认 `default` |
| `priority` | 可选，默认 0 |
| `weight` | 可选，默认 0，范围 `[0, 1000]` |

**创建成功后**：写入 `channels` 表 + 同步写入 `abilities` 表（每个 model 一行）+ 触发缓存重建。

#### PUT /api/channels/:id

同 POST，但所有字段可选。**特殊规则**：若 `api_key` 传空字符串，表示不修改原 key。

#### DELETE /api/channels/:id

软删除（`status = 2`），同时把 `abilities.enabled` 置为 `false`。**不物理删除**，保留历史用量关联。

#### POST /api/channels/:id/test

测试渠道连通性。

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
    "upstream_model": "gpt-4o",
    "error": null
  }
}
```

**实现要点**：走完整的 relay 流程，但**不写 usage_logs**（测试请求不算业务流量）。用一个内部标记区分。

### 4.2 令牌管理

#### GET /api/tokens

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
  "user_id": 1,
  "name": "prod-key",
  "expires_at": "2027-01-01T00:00:00Z"
}
```

**响应**（唯一一次返回明文 key）

```json
{
  "success": true,
  "data": {
    "id": 1,
    "key": "sk-abcdef123456...",
    "name": "prod-key",
    "expires_at": "2027-01-01T00:00:00Z"
  }
}
```

**实现要点**：生成 32 字节随机串 → 拼成 `sk-` 前缀 → 计算 SHA-256 → 存哈希。明文只在响应里出现一次，**不落库、不写日志**。

#### DELETE /api/tokens/:id

物理删除（令牌是可再生资源，不需要保留）。已发出的请求不受影响（鉴权在请求入口已完成）。

### 4.3 用量查询

#### GET /api/usage/summary

```
GET /api/usage/summary?start=2026-11-01T00:00:00Z&end=2026-11-02T00:00:00Z&group_by=model
```

| 参数 | 规则 |
|---|---|
| `start` / `end` | 必填，RFC3339；跨度 ≤ 31 天 |
| `group_by` | 可选：`model` / `channel` / `user` / `protocol`；默认 `model` |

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
      {"key": "gpt-4o", "requests": 8901, "prompt_tokens": 5123456, "completion_tokens": 1234567, "errors": 45, "avg_latency_ms": 712},
      {"key": "claude-sonnet-4-6", "requests": 6333, "prompt_tokens": 3000000, "completion_tokens": 1111111, "errors": 78, "avg_latency_ms": 967}
    ]
  }
}
```

#### GET /api/usage/timeseries

```
GET /api/usage/timeseries?start=...&end=...&interval=hour&model=gpt-4o
```

| 参数 | 规则 |
|---|---|
| `interval` | `hour` / `day`；跨度与 interval 必须匹配（hour 跨度 ≤ 7 天，day 跨度 ≤ 90 天） |

**响应**

```json
{
  "success": true,
  "data": {
    "points": [
      {"bucket": "2026-11-01T00:00:00Z", "requests": 1234, "prompt_tokens": 456789, "completion_tokens": 123456, "errors": 12}
    ]
  }
}
```

#### GET /api/usage/logs

明细分页查询。

```
GET /api/usage/logs?start=...&end=...&model=gpt-4o&user_id=1&channel_id=2&status=error&page=1&page_size=100
```

| 参数 | 规则 |
|---|---|
| `page_size` | 默认 100，最大 1000 |
| `status` | `all` / `success` / `error`；默认 `all` |

**响应**：`usage_logs` 表的原始记录，`upstream_error` 已脱敏。

### 4.4 健康检查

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

**失败时**返回 503，`status` 为 `degraded`，`checks` 里标出失败项。

#### GET /metrics

Prometheus 格式。见 [11-deployment.md](11-deployment.md#metrics)。

---

## 5. 限流响应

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

**限流维度**（见 [10-security.md](10-security.md#限流)）：

- 按 Token：默认 100 次/分钟
- 按模型：默认无限制，可按模型配置
- 按 IP：仅对未认证请求生效

---

## 6. 兼容性说明

### 已支持的上游参数

| 协议 | 参数 | 说明 |
|---|---|---|
| OpenAI | `temperature` / `top_p` / `stop` / `seed` / `presence_penalty` / `frequency_penalty` | 原样透传 |
| OpenAI | `tools` / `tool_choice` | 原样透传 |
| OpenAI | `response_format` | 原样透传 |
| OpenAI | `stream_options.include_usage` | 原样透传 |
| Claude | `temperature` / `top_p` / `top_k` / `stop_sequences` | 原样透传 |
| Claude | `tools` / `tool_choice` | 原样透传 |
| Claude | `thinking` | 原样透传（若上游支持） |

### 明确不支持

| 参数 | 原因 |
|---|---|
| `n > 1` | 本期不支持多候选，返回 400 |
| `logprobs` | 上游支持度不一，透传可能导致上游报错 |
| `stream_options` 之外的流式扩展 | 保持最小兼容 |
| OpenAI 的 `functions`（旧版） | 已废弃，用 `tools` |
| Claude 的 `betas` 参数 | 稳定性不足 |

**原则**：不确定是否支持的参数，**不静默丢弃**，而是明确返回 400 并说明原因。静默丢弃会导致客户端以为生效了。

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
