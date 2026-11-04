# 12 · 测试策略

## 1. 测试分层

```
┌─────────────────────────────────┐
│  E2E（少量）                     │  真实 PG + Redis + 模拟上游
├─────────────────────────────────┤
│  集成测试（适量）                 │  httptest 模拟上游，真实 DB
├─────────────────────────────────┤
│  单元测试（大量）                 │  纯函数、无外部依赖
└─────────────────────────────────┘
```

| 层 | 数量占比 | 运行时间 | 覆盖内容 |
|---|---|---|---|
| 单元 | 70% | < 1s | 调度算法、协议转换、脱敏、参数校验 |
| 集成 | 25% | 1–10s | HTTP 处理、DB 读写、流式转发 |
| E2E | 5% | 10–60s | 完整链路（可选，本地手动跑） |

## 2. 单元测试

### 2.1 调度算法

**必测场景**：

| 场景 | 验证点 |
|---|---|
| 单渠道 | 直接返回该渠道 |
| 多渠道同优先级 | 按 weight 分布（跑 10000 次统计频率） |
| 多渠道不同优先级 | retry=0 用最高档 |
| retry 超过档数 | 返回 `ErrChannelExhausted` |
| 所有 weight=0 | 均等分布 |
| 平均 weight < 10 | 放大后概率不变 |
| 模型不存在 | 返回 `ErrModelNotFound` |
| 熔断中的渠道 | 被跳过 |

**示例**：

```go
func TestSelectByWeight_Distribution(t *testing.T) {
    channels := []*Channel{
        {ID: 1, Weight: 100},
        {ID: 2, Weight: 50},
        {ID: 3, Weight: 50},
    }

    counts := make(map[int64]int)
    const iterations = 100000
    for i := 0; i < iterations; i++ {
        ch := selectByWeight(channels)
        counts[ch.ID]++
    }

    // 期望比例 2:1:1
    assert.InDelta(t, 0.50, float64(counts[1])/iterations, 0.02)
    assert.InDelta(t, 0.25, float64(counts[2])/iterations, 0.02)
    assert.InDelta(t, 0.25, float64(counts[3])/iterations, 0.02)
}
```

**注意**：涉及随机的测试要设固定种子或统计断言，不能断言"某次一定返回某个值"。

```go
func TestSelectByWeight_AllZeroWeights(t *testing.T) {
    channels := []*Channel{
        {ID: 1, Weight: 0},
        {ID: 2, Weight: 0},
        {ID: 3, Weight: 0},
    }

    counts := make(map[int64]int)
    for i := 0; i < 10000; i++ {
        counts[selectByWeight(channels).ID]++
    }

    // 均等分布，每个约 3333
    for id := int64(1); id <= 3; id++ {
        assert.InDelta(t, 3333, counts[id], 300)
    }
}
```

### 2.2 协议转换

| 场景 | 验证点 |
|---|---|
| `tools[].type` 省略 | 补全为 `function` |
| `n > 1` | 返回错误 |
| Claude 连续同角色消息 | 被合并 |
| Claude 首条非 user | 插入空 user |
| `max_tokens` 超界 | 返回错误 |

```go
func TestTransformRequest_DefaultToolType(t *testing.T) {
    req := &dto.ChatRequest{
        Tools: []dto.Tool{
            {Function: dto.Function{Name: "test"}},  // Type 为空
        },
    }

    out, err := (&openai.Adaptor{}).TransformRequest(req)
    require.NoError(t, err)

    assert.Equal(t, "function", out.(*dto.ChatRequest).Tools[0].Type)
}
```

### 2.3 脱敏

```go
func TestSanitize(t *testing.T) {
    tests := []struct {
        input, want string
    }{
        {"key is sk-abcdef1234567890abcdef", "key is [REDACTED]"},
        {"Bearer sk-abcdef1234567890abcdef", "Bearer [REDACTED]"},
        {"https://api.example.com?key=secret", "https://api.example.com?[REDACTED]"},
        {"normal message", "normal message"},
    }

    for _, tt := range tests {
        assert.Equal(t, tt.want, Sanitize(tt.input))
    }
}
```

### 2.4 参数校验

```go
func TestValidateChatRequest(t *testing.T) {
    tests := []struct {
        name    string
        req     *dto.ChatRequest
        wantErr error
    }{
        {"valid", &dto.ChatRequest{Model: "gpt-4o", Messages: []dto.Message{{Role: "user"}}}, nil},
        {"empty model", &dto.ChatRequest{Messages: []dto.Message{{Role: "user"}}}, ErrMissingModel},
        {"n>1", &dto.ChatRequest{Model: "gpt-4o", N: lo.ToPtr(2)}, ErrUnsupportedN},
        {"max_tokens too large", &dto.ChatRequest{Model: "gpt-4o", MaxTokens: lo.ToPtr(999999)}, ErrMaxTokensTooLarge},
        {"invalid role", &dto.ChatRequest{Model: "gpt-4o", Messages: []dto.Message{{Role: "invalid"}}}, ErrInvalidRole},
    }

    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            err := ValidateChatRequest(tt.req)
            if tt.wantErr == nil {
                assert.NoError(t, err)
            } else {
                assert.ErrorIs(t, err, tt.wantErr)
            }
        })
    }
}
```

## 3. 集成测试

### 3.1 模拟上游

```go
func newMockUpstream(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *Channel) {
    srv := httptest.NewServer(handler)
    t.Cleanup(srv.Close)

    ch := &Channel{
        ID:       1,
        Name:     "test",
        Protocol: ProtocolOpenAI,
        BaseURL:  srv.URL + "/v1",
        APIKey:   "sk-test",
        Models:   []string{"gpt-4o"},
    }
    return srv, ch
}

func TestRelayChat_NonStream(t *testing.T) {
    _, ch := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
        // 验证请求头
        assert.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))

        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(200)
        w.Write([]byte(`{
            "id": "chatcmpl-1",
            "object": "chat.completion",
            "choices": [{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],
            "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
        }`))
    })

    // ... 调用 relay，断言响应和 usage_logs
}
```

### 3.2 数据库测试

**用真实 PostgreSQL**（不用 SQLite 模拟，因为分区表等特性 SQLite 不支持）。

```go
func TestStore_CreateChannel(t *testing.T) {
    if testing.Short() {
        t.Skip("skipping integration test in short mode")
    }

    dsn := os.Getenv("WEIRGATE_TEST_DB_DSN")
    if dsn == "" {
        t.Skip("WEIRGATE_TEST_DB_DSN not set")
    }

    db, err := sql.Open("pgx", dsn)
    require.NoError(t, err)
    t.Cleanup(func() { db.Close() })

    // 每个测试用独立 schema 隔离
    schema := "test_" + uuid.New().String()[:8]
    _, err = db.Exec("CREATE SCHEMA " + schema)
    require.NoError(t, err)
    t.Cleanup(func() { db.Exec("DROP SCHEMA " + schema + " CASCADE") })

    // 设置 search_path
    _, err = db.Exec("SET search_path TO " + schema)
    require.NoError(t, err)

    // 跑迁移
    require.NoError(t, Migrate(context.Background(), db, "../../migrations"))

    // ... 测试
}
```

**注意**：

- 每个测试用独立 schema，避免互相干扰
- 测试结束 `DROP SCHEMA CASCADE` 清理
- 用 `testing.Short()` 跳过，让 `go test -short` 只跑单元测试

### 3.3 流式转发测试

```go
func TestRelayStream_NormalCompletion(t *testing.T) {
    _, ch := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "text/event-stream")
        w.WriteHeader(200)
        flusher := w.(http.Flusher)

        chunks := []string{
            `data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n",
            `data: {"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n",
            `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}` + "\n\n",
            "data: [DONE]\n\n",
        }
        for _, c := range chunks {
            w.Write([]byte(c))
            flusher.Flush()
        }
    })

    // ... 调用 relay，断言：
    // 1. 客户端收到所有 chunk + [DONE]
    // 2. status.EndReason == "done"
    // 3. usage_logs 有对应记录
}
```

**必测的流式场景**：

| 场景 | 模拟方式 | 期望 |
|---|---|---|
| 正常完成 | 发 chunks + `[DONE]` | `done` |
| 上游中途关闭 | 发几个 chunk 后 return | `incomplete` |
| 上游错误事件 | 发 `{"error":{...}}` | `error` |
| 客户端断开 | 客户端 ctx 取消 | `client_gone` |
| 巨大 chunk | 发 2MB 的单行 | 不截断 |
| 空闲超时 | 发一个 chunk 后 sleep 61s | `error`（超时） |

**客户端断开的模拟**：

```go
ctx, cancel := context.WithCancel(context.Background())
go func() {
    time.Sleep(100 * time.Millisecond)
    cancel()  // 模拟客户端断开
}()

err := relayStream(ctx, recorder, ...)
assert.True(t, status.EndReason == EndReasonClientGone)
```

## 4. 测试数据管理

### 4.1 Fixture

```go
func seedTestData(t *testing.T, db *sql.DB) {
    _, err := db.Exec(`
        INSERT INTO users (id, name, group_name) VALUES (1, 'test-user', 'default');
        INSERT INTO tokens (id, user_id, key_hash, status) VALUES
          (1, 1, '` + HashToken("sk-test-key") + `', 1);
        INSERT INTO channels (id, name, protocol, base_url, api_key_enc, models, group_name, priority, weight, status)
          VALUES (1, 'test-channel', 'openai', 'https://test.example.com', '\x00', ARRAY['gpt-4o'], 'default', 10, 100, 1);
        INSERT INTO abilities (group_name, model, channel_id, enabled, priority, weight)
          VALUES ('default', 'gpt-4o', 1, true, 10, 100);
    `)
    require.NoError(t, err)
}
```

**注意**：`api_key_enc` 用 `\x00` 占位（真实的加密值不重要，因为测试用模拟上游）。

### 4.2 清理

用 `t.Cleanup` 保证清理即使测试失败也执行：

```go
func TestMain(m *testing.M) {
    // setup
    code := m.Run()
    // teardown
    os.Exit(code)
}
```

**不要依赖测试执行顺序**——每个测试必须独立。

## 5. 测试覆盖率目标

| 包 | 目标 | 说明 |
|---|---|---|
| `protocol/convert` | ≥ 90% | 转换逻辑容易出错 |
| `channel/select` | ≥ 90% | 调度算法是核心 |
| `relay` | ≥ 70% | 编排逻辑，部分依赖外部 |
| `usage` | ≥ 70% | 异步逻辑难测 |
| `httpapi` | ≥ 60% | 大部分是胶水代码 |
| `store` | ≥ 60% | 主要是 SQL，集成测试覆盖 |
| **整体** | **≥ 70%** | — |

**不要追求 100%**——覆盖率是手段不是目的。重点覆盖：

- 边界条件（空输入、超界值）
- 错误路径（上游失败、DB 失败）
- 并发场景（重试、流式）

## 6. CI 配置

```yaml
# .github/workflows/ci.yml
name: CI

on:
  push:
    branches: [main]
  pull_request:

jobs:
  test:
    runs-on: ubuntu-latest

    services:
      postgres:
        image: postgres:16-alpine
        env:
          POSTGRES_DB: weirgate_test
          POSTGRES_USER: weirgate
          POSTGRES_PASSWORD: test
        ports: ['5432:5432']
        options: >-
          --health-cmd "pg_isready -U weirgate"
          --health-interval 10s
          --health-timeout 5s
          --health-retries 5

      redis:
        image: redis:7-alpine
        ports: ['6379:6379']
        options: >-
          --health-cmd "redis-cli ping"
          --health-interval 10s

    steps:
      - uses: actions/checkout@v4

      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache: true

      - name: Vet
        run: go vet ./...

      - name: Vet protocol module
        working-directory: protocol
        run: go vet ./...

      - name: Build
        run: go build ./...

      - name: Build protocol module
        working-directory: protocol
        run: go build ./...

      - name: Test (unit)
        run: go test -short -race ./...

      - name: Test (integration)
        env:
          WEIRGATE_TEST_DB_DSN: postgres://weirgate:test@localhost:5432/weirgate_test?sslmode=disable
          WEIRGATE_TEST_REDIS_ADDR: localhost:6379
        run: go test -race ./...

      - name: Vulnerability check
        run: |
          go install golang.org/x/vuln/cmd/govulncheck@latest
          govulncheck ./...

      - name: Coverage
        run: |
          go test -coverprofile=coverage.out ./...
          go tool cover -func=coverage.out
```

**关键点**：

- `-race` 必开——并发 bug 只有 race detector 能发现
- `-short` 跳过集成测试，快速反馈
- 集成测试用真实 PG/Redis（GitHub Actions 的 services）

## 7. 性能测试

### 7.1 基准测试

```go
func BenchmarkSelectChannel(b *testing.B) {
    // 构造 100 个渠道
    cache := buildTestCache(100)
    current.Store(cache)

    b.ResetTimer()
    b.RunParallel(func(pb *testing.PB) {
        for pb.Next() {
            _, err := SelectChannel("default", "gpt-4o", 0)
            if err != nil {
                b.Fatal(err)
            }
        }
    })
}
```

**关注点**：

- `SelectChannel` 应在纳秒级（无锁读 + O(n) 遍历）
- `TransformRequest` 应在微秒级

### 7.2 压测

用 `hey` 或 `vegeta`：

```bash
hey -n 10000 -c 100 \
  -H "Authorization: Bearer sk-test" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}' \
  http://localhost:8080/v1/chat/completions
```

**注意**：需要模拟上游，否则测的是上游的延迟而不是网关的。

## 8. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 用 SQLite 测分区表 | 分区特性不支持，测试失真 | 用真实 PostgreSQL |
| 随机测试断言具体值 | 偶发失败 | 统计断言或固定种子 |
| 测试间共享 DB 状态 | 顺序依赖，偶发失败 | 独立 schema |
| 不跑 `-race` | 并发 bug 漏掉 | CI 必开 |
| 用 `time.Sleep` 等待异步 | 不稳定 | 用 channel 或 `require.Eventually` |
| 只测 happy path | 错误路径无覆盖 | 显式构造错误场景 |
| 覆盖率当 KPI | 写无意义的测试 | 关注边界和错误路径 |

**异步测试的正确方式**：

```go
// 错误：依赖时间
time.Sleep(100 * time.Millisecond)
assert.Len(t, records, 1)

// 正确：轮询直到条件满足
require.Eventually(t, func() bool {
    return len(records) == 1
}, 2*time.Second, 10*time.Millisecond)
```

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
