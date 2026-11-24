# 12 · 测试策略

## 1. 测试分层

```
┌─────────────────────────────────┐
│  E2E（少量）                     │  真实 PG + Redis + 模拟 IdP/上游
├─────────────────────────────────┤
│  集成测试（适量）                 │  httptest 模拟上游，真实 DB/Redis
├─────────────────────────────────┤
│  单元测试（大量）                 │  纯函数、无外部依赖
└─────────────────────────────────┘
```

| 层 | 数量占比 | 运行时间 | 覆盖内容 |
|---|---|---|---|
| 单元 | 70% | < 1s | 调度算法、协议转换、规则判定、脱敏、参数校验 |
| 集成 | 25% | 1–10s | HTTP 处理、DB 读写、流式转发、OIDC 回调、规则 Redis 状态 |
| E2E | 5% | 10–60s | 完整链路（登录 → 建渠道 → 调模型 → 查用量） |

## 2. 单元测试

### 2.1 调度算法

**必测场景**：

| 场景 | 验证点 |
|---|---|
| 单渠道 | 直接返回该渠道 |
| 多渠道同优先级 | 按 weight 分布（跑 10000 次统计频率） |
| 多渠道不同优先级 | tier=0 用最高档 |
| tier 超过档数 | 返回 `ErrChannelExhausted` |
| 所有 weight=0 | 均等分布 |
| 平均 weight < 10 | 放大后概率不变 |
| 模型不存在 | 返回 `ErrModelNotFound` |
| 规则跳过的渠道 | 不返回；同档继续找 |
| 整档被规则跳过 | 返回 `ErrTierExhausted`，由调用方降档 |
| 规则跳过不增加上游尝试 | `retryCount` 不变 |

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

    assert.InDelta(t, 0.50, float64(counts[1])/iterations, 0.02)
    assert.InDelta(t, 0.25, float64(counts[2])/iterations, 0.02)
    assert.InDelta(t, 0.25, float64(counts[3])/iterations, 0.02)
}
```

**注意**：随机测试用固定种子或统计断言，不能断言"某次一定返回某个值"。

### 2.2 规则引擎

| 规则 | 必测场景 |
|---|---|
| `time_window` | 命中/不命中；跨天窗口；时区边界；`action=reject` |
| `usage_percent` | 三种 basis；快照过期 fail-open；阈值边界 |
| `concurrency` | 达到上限时排队/拒绝；租约释放；Redis 故障降级 |
| `context_limit` | 预估超限硬拒绝；不同 `max_tokens` 组合 |
| `cooldown` | 连续失败触发；失败率触发；`client_gone` 不计失败；半开探测成功/失败 |
| `reject` | 手动开启；`until` 到期 |
| 评估顺序 | 纯内存规则先于 Redis 规则；硬拒绝短路 |
| 租约 | 任意路径都不泄漏并发计数 |

```go
func TestCooldown_ClientGoneNotCounted(t *testing.T) {
    e := newTestEngine(t)
    ch := &Channel{ID: 1}

    for i := 0; i < 5; i++ {
        e.Report(ch.ID, Outcome{EndReason: "client_gone"})
    }

    assert.False(t, e.IsCoolingDown(ch.ID))
}
```

### 2.3 协议转换（黄金用例）

**每个转换方向都要有固定输入 → 固定输出快照**，这是互转的回归安全网。

```
protocol/convert/testdata/
├── openai_to_canon/
│   ├── basic_text.json
│   ├── system_messages.json
│   ├── tools.json
│   ├── multimodal.json
│   └── tool_result.json
├── canon_to_openai/
├── claude_to_canon/
├── canon_to_claude/
├── gemini_to_canon/
└── canon_to_gemini/
```

覆盖场景：

| 场景 | 验证点 |
|---|---|
| 基本文本 | role/content 正确 |
| system 消息 | OpenAI 多条 system → canon 顶层合并；Claude system → OpenAI system |
| tools | OpenAI `function.parameters` ↔ Claude `input_schema` ↔ Gemini `functionDeclarations` |
| tool_choice | `auto` / `required` / 指定函数 三套映射 |
| tool 调用与结果 | `tool_calls` ↔ `tool_use`/`tool_result` ↔ `functionCall`/`functionResponse` |
| 多模态 | `image_url` ↔ `image` ↔ `inlineData` |
| max_tokens | OpenAI 缺省 → Claude 用默认值 |
| stop 序列 | `stop` ↔ `stop_sequences` ↔ `stopSequences` |
| finish reason | 三套 stop reason 的归一化 |
| 无法表达的参数 | 返回错误，不静默丢弃 |

```go
func TestGolden(t *testing.T) {
    cases := []struct {
        name string
        run  func(input []byte) (any, error)
    }{
        {"openai_to_canon/basic_text", ...},
        // ...
    }
    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            input := mustRead(t, "testdata/"+tc.name+"/input.json")
            want := mustRead(t, "testdata/"+tc.name+"/want.json")
            got, err := tc.run(input)
            require.NoError(t, err)
            assert.JSONEq(t, string(want), mustJSON(t, got))
        })
    }
}
```

**更新快照**：提供 `-update` flag，但必须在 PR 里人工 review diff，禁止盲目 `-update`。

### 2.4 流式事件转换

| 场景 | 验证点 |
|---|---|
| OpenAI → canon | text delta、tool_calls 片段、usage、`[DONE]` |
| Claude → canon | 全部事件类型映射、`input_json_delta` |
| Gemini → canon | parts、functionCall、usage、EOF |
| canon → OpenAI | `[DONE]`、tool_calls index、finish_reason |
| canon → Claude | content block 成对、block index 分配、`message_stop` |
| 错误事件 | 各协议错误事件格式 |

### 2.5 脱敏与校验

```go
func TestSanitize(t *testing.T) {
    tests := []struct{ input, want string }{
        {"key is sk-abcdef1234567890abcdef", "key is [REDACTED]"},
        {"Bearer sk-abcdef1234567890abcdef", "Bearer [REDACTED]"},
        {"https://api.example.com?key=secret", "https://api.example.com?[REDACTED]"},
        {"weirgate_session=abc123; other=1", "weirgate_session=[REDACTED]; other=1"},
        {"normal message", "normal message"},
    }
    for _, tt := range tests {
        assert.Equal(t, tt.want, Sanitize(tt.input))
    }
}
```

参数校验测试覆盖：`model` 缺失、`n>1`、`max_tokens` 超界、非法 role、`messages` 过长、`tools` 过长。

### 2.6 鉴权与权限

| 场景 | 验证点 |
|---|---|
| 无效 token | 401 |
| 过期 token | 401 |
| 用户被禁用 | 401 |
| 无会话访问 `/api` | 401 |
| 普通用户改他人渠道 | 403 |
| 普通用户查全量用量 | 强制过滤为本人 |
| 降级最后一个 admin | 400 |
| CSRF 缺失/不匹配 | 403 |

## 3. 集成测试

### 3.1 模拟上游

```go
func newMockUpstream(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *Channel) {
    srv := httptest.NewServer(handler)
    t.Cleanup(srv.Close)

    ch := &Channel{
        ID:       1,
        Name:     "test",
        Type:     ProtocolOpenAI,
        BaseURL:  srv.URL + "/v1",
        APIKey:   "sk-test",
        Models:   []string{"gpt-4o"},
    }
    return srv, ch
}

func TestRelayChat_NonStream(t *testing.T) {
    _, ch := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request) {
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

三套上游都要有模拟：

- OpenAI：`/v1/chat/completions`、`/v1/embeddings`
- Claude：`/v1/messages`、`x-api-key` + `anthropic-version`
- Gemini：`/v1beta/models/{model}:generateContent`、`x-goog-api-key`

### 3.2 数据库测试

**用真实 PostgreSQL**（不用 SQLite 模拟，分区表等特性 SQLite 不支持）。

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

    schema := "test_" + uuid.New().String()[:8]
    _, err = db.Exec("CREATE SCHEMA " + schema)
    require.NoError(t, err)
    t.Cleanup(func() { db.Exec("DROP SCHEMA " + schema + " CASCADE") })

    _, err = db.Exec("SET search_path TO " + schema)
    require.NoError(t, err)

    require.NoError(t, Migrate(context.Background(), db, "../../migrations"))
    // ... 测试
}
```

**注意**：

- 每个测试用独立 schema，避免互相干扰
- 测试结束 `DROP SCHEMA CASCADE` 清理
- 用 `testing.Short()` 跳过，让 `go test -short` 只跑单元测试
- 分区表、advisory lock、`ON CONFLICT` 都必须用真实 PG 验证

### 3.3 规则引擎的 Redis 状态

用真实 Redis（CI 提供 service），每个测试用独立 key 前缀：

```go
func TestConcurrencyRule(t *testing.T) {
    redis := newTestRedis(t, "conc_"+uuid.New().String()[:8])
    e := rules.NewEngine(redis, ...)

    // 获取 limit 个租约
    for i := 0; i < limit; i++ {
        d := e.Check(ctx, ch, meta)
        require.True(t, d.Allowed)
        leases = append(leases, d.Lease)
    }

    // 第 limit+1 个应被拒绝/排队超时
    d := e.Check(ctx, ch, meta)
    assert.False(t, d.Allowed)

    // 释放后可以再次获取
    leases[0].Release()
    assert.True(t, e.Check(ctx, ch, meta).Allowed)
}
```

Redis 故障降级用关闭连接或指向不可达端口的 client 测试。

### 3.3.1 用量统计（M5）

已落地的测试（`internal/usage`、`internal/store/postgres/usage_integration_test.go`、
`internal/httpapi/usage_e2e_integration_test.go`）：

| 层 | 覆盖 |
|---|---|
| Recorder 单测 | 攒批/定时 flush、队满丢弃计数、重试 3 次后落盘、恢复重放幂等（fake store 按 request_id 去重，含批内重复与撕裂尾行；真实冲突键去重见 SQL 集成）、关闭时冲刷队列、先关句柄再删文件（Windows）、恢复后按记录时间范围回调聚合回填、聚合失败保留文件待下次重试 |
| Provider 单测 | tokens/requests 两种 metric、channel_total/channel_model/custom、周期边界（日/周一起始/月，时区）、刷新失败保留旧快照、零用量渠道有 key、同周期不同 basis 共享窗口时 channel_total 不重复累加 |
| Aggregator 单测 | 两小时回看窗口、AggregateRange 整点对齐且错误上抛（恢复保留文件）、失败水位线把窗口拉回最早失败小时修复长 outage 并在成功后清零、启动缺口探测种入水位线、探测失败退回两小时窗口 |
| SQL 集成（真实 PG） | 100 行批量插入、NULL 字段映射、五种 group_by、错误口径（error/incomplete 计入、client_gone 与 499 排除）、分页、预聚合幂等与迟到修正、hour/day 混合 bucket（UTC 对齐）、用户过滤共享渠道回落明细、NULL 渠道独占判定（coalesce 归组不泄漏他人无渠道流量、自身 NULL 行仍走快路径）、小时缺口探测（缺失/stale 桶返回最早桶、覆盖写修复后无缺口）、分区创建/清理（DEFAULT 不可删）、提交后重试幂等（ON CONFLICT）、多连接并发重放去重（RowsAffected 计数）、DEFAULT 分区过期行删除、迁移 0003 升级前去重（保留最小 id）、批内去重按冲突键（同 request_id 不同 created_at 均插入） |
| 端到端（真实 PG + httptest 上游） | 每请求一条记录、渠道 test 不写用量、Bob 传他人 user_id 仍只见自己、健康快照 degraded 出现在 `GET /api/channels` |
| 停机单测（`cmd/weirgate`） | 活跃 handler 排空后才停 recorder（尾部 Enqueue 不丢）、宽限超时兜底不拖住停机、宽限到期强制断连后二次排空仍 flush 尾部记录、trackActive 中间件阻塞 recorder 取消直至 handler 退出、计数器归零再上升的并发 churn（-race） |

覆盖率要求：`usage` ≥ 70%（当前 83.9%）。

### 3.4 流式转发测试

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
    // ... 断言客户端收到所有 chunk + [DONE]，end_reason == done
}
```

**必测的流式场景**：

| 场景 | 模拟方式 | 期望 |
|---|---|---|
| 正常完成 | 发 chunks + `[DONE]` | `done` |
| 上游中途关闭 | 发几个 chunk 后 return | `incomplete`（OpenAI/Claude） |
| Gemini 正常 EOF | 发 chunks 后 return | `done` |
| 上游错误事件 | 发 `{"error":{...}}` | `error` |
| 客户端断开 | 客户端 ctx 取消 | `client_gone` |
| 巨大 chunk | 发 2MB 单行 | 不截断 |
| 空闲超时 | 发一个 chunk 后 sleep 61s | `error`（超时） |
| 跨协议 OpenAI→Claude | 上游 OpenAI SSE | 客户端收到合法 Claude 事件序列 |
| 跨协议 Gemini→OpenAI | 上游 Gemini SSE | 客户端收到 `[DONE]` |

**客户端断开的模拟**：

```go
ctx, cancel := context.WithCancel(context.Background())
go func() {
    time.Sleep(100 * time.Millisecond)
    cancel()
}()

err := relayStream(ctx, recorder, ...)
assert.True(t, status.EndReason == EndReasonClientGone)
```

### 3.5 OIDC 模拟

用 `httptest.Server` 提供 discovery、JWKS、token 端点，生成 RSA 密钥签名 ID Token：

```go
func newMockIdP(t *testing.T) *mockIdP {
    key, _ := rsa.GenerateKey(rand.Reader, 2048)

    mux := http.NewServeMux()
    mux.HandleFunc("/.well-known/openid-configuration", ...)
    mux.HandleFunc("/jwks", ...)
    mux.HandleFunc("/token", ...)   // 返回签好的 ID Token

    srv := httptest.NewServer(mux)
    t.Cleanup(srv.Close)
    return &mockIdP{srv: srv, key: key}
}
```

覆盖：

| 场景 | 验证点 |
|---|---|
| 正常登录 | state/nonce 校验通过，创建用户，设置 Cookie |
| state 不匹配 | 401 |
| nonce 不匹配 | 401 |
| ID Token 签名错误 | 401 |
| ID Token 过期 | 401 |
| bootstrap 邮箱匹配 | 首次登录成为 admin |
| 邮箱未验证 | 不提权 |
| redirect 指向站外 | 拒绝 |

## 4. 测试数据管理

### 4.1 Fixture

```go
func seedTestData(t *testing.T, db *sql.DB) {
    _, err := db.Exec(`
        INSERT INTO users (id, oidc_issuer, oidc_subject, email, name, role)
          VALUES (1, 'https://idp.test', 'sub-1', 'test@example.com', 'test-user', 1);
        INSERT INTO tokens (id, user_id, key_hash, status)
          VALUES (1, 1, '` + HashToken("sk-test-key") + `', 1);
        INSERT INTO channels (id, owner_id, name, type, base_url, api_key_enc, models, priority, weight, status)
          VALUES (1, 1, 'test-channel', 'openai', 'https://test.example.com/v1', '\x00', ARRAY['gpt-4o'], 10, 100, 1);
        INSERT INTO abilities (model, channel_id, enabled, priority, weight)
          VALUES ('gpt-4o', 1, true, 10, 100);
    `)
    require.NoError(t, err)
}
```

**注意**：`api_key_enc` 用 `\x00` 占位（测试用模拟上游，真实加密值不影响）。

### 4.2 清理

用 `t.Cleanup` 保证清理即使测试失败也执行。**不要依赖测试执行顺序**——每个测试必须独立。

## 5. 测试覆盖率目标

| 包 | 目标 | 说明 |
|---|---|---|
| `protocol/convert` | ≥ 90% | 转换逻辑是互转的正确性核心 |
| `protocol/canon` | ≥ 80% | 事件/字段定义与辅助方法 |
| `channel/select` | ≥ 90% | 调度算法是核心 |
| `rules` | ≥ 85% | 六类规则的边界与租约 |
| `relay` | ≥ 70% | 编排逻辑，部分依赖外部 |
| `auth` | ≥ 70% | OIDC 校验分支多 |
| `usage` | ≥ 70% | 异步逻辑难测 |
| `httpapi` | ≥ 60% | 大部分是胶水代码 |
| `store` | ≥ 60% | 主要是 SQL，集成测试覆盖 |
| **整体** | **≥ 70%** | — |

**不要追求 100%**——覆盖率是手段不是目的。重点覆盖：边界条件、错误路径、并发场景。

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

      - uses: actions/setup-node@v4
        with:
          node-version: 20
          cache: npm
          cache-dependency-path: web/package-lock.json

      - name: Frontend build
        working-directory: web
        run: npm ci && npm run build

      - name: Embed frontend
        run: |
          rm -rf internal/webdist/assets/*
          touch internal/webdist/assets/.gitkeep
          cp -r web/dist/* internal/webdist/assets/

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

      - name: Test protocol module
        working-directory: protocol
        run: go test -race ./...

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
- 集成测试用真实 PG/Redis（GitHub Actions services）
- 前端构建进 CI，确保嵌入产物可编译
- 另设 `windows-latest` job 跑 build + `go test -short`（两个模块），捕获 Windows 文件句柄/路径语义回归；`-race` 需要 CGO 与 C 编译器，留在 ubuntu job

## 7. 性能测试

### 7.1 基准测试

```go
func BenchmarkSelectChannel(b *testing.B) {
    cache := buildTestCache(100)
    current.Store(cache)

    b.ResetTimer()
    b.RunParallel(func(pb *testing.PB) {
        for pb.Next() {
            _, _, err := SelectChannel(context.Background(), "gpt-4o", 0, testEngine, testMeta)
            if err != nil {
                b.Fatal(err)
            }
        }
    })
}
```

关注点：

- `SelectChannel` 应为纳秒级（无锁读 + O(n)）
- `TransformRequest` / canon 转换为微秒级
- 规则引擎纯内存规则不应有锁竞争

### 7.2 压测

```bash
hey -n 10000 -c 100 \
  -H "Authorization: Bearer sk-test" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}' \
  http://localhost:8080/v1/chat/completions
```

**注意**：需要模拟上游，否则测的是上游延迟而不是网关。

## 8. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 用 SQLite 测分区表 | 分区特性不支持，测试失真 | 用真实 PostgreSQL |
| 随机测试断言具体值 | 偶发失败 | 统计断言或固定种子 |
| 测试间共享 DB 状态 | 顺序依赖，偶发失败 | 独立 schema |
| 不跑 `-race` | 并发 bug 漏掉 | CI 必开 |
| 用 `time.Sleep` 等待异步 | 不稳定 | 用 channel 或 `require.Eventually` |
| 只测 happy path | 错误路径无覆盖 | 显式构造错误场景 |
| 黄金用例盲目 `-update` | 把 bug 固化成快照 | 人工 review diff |
| 只测 OpenAI 互转 | Claude/Gemini 方向漏测 | 六个方向全覆盖 |
| OIDC 用真实 IdP 做单测 | 慢、不稳定 | httptest 模拟 discovery/JWKS |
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
| 2026-11-05 | 初稿（工程版：双协议同协议测试） |
| 2026-11-05 | 收敛：黄金用例六方向、规则引擎 Redis 测试、OIDC 模拟、流式互转矩阵、CI 加前端构建 |
| 2026-11-18 | M5：登记用量统计的测试矩阵（Recorder/Provider 单测、SQL 集成、端到端）与覆盖率实测 |
| 2026-11-22 | PR #7 评审修正：登记新增回归测试（跨 basis 不重复累加、恢复聚合回填、Windows 先关后删）；覆盖率更新为 83.8%；CI 增加 windows-latest 单测 job |
| 2026-11-23 | PR #7 二轮评审修正：登记写入幂等/并发重放/DEFAULT 行过期集成测试与停机排空单测；覆盖率更新为 83.4% |
| 2026-11-24 | PR #7 三轮评审修正：登记迁移 0003 升级前去重、批内去重按冲突键的集成测试，以及强制断连二次排空、activeTracker 并发 churn 停机单测 |
| 2026-11-24 | PR #7 四轮评审修正：登记 NULL 渠道独占判定、小时缺口探测（缺失/stale）集成测试与 Aggregator 失败水位线/启动补跑单测；覆盖率更新为 83.9% |
| 2026-11-25 | M6 准备：CI 示例的前端嵌入路径修正为 `internal/webdist/assets/`（与代码一致） |
