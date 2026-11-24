# 13 · 开发规范

## 1. 代码风格

### 1.1 基本规则

- 遵循 `gofmt`（CI 强制检查）
- 遵循 `go vet`
- 遵循 [Effective Go](https://go.dev/doc/effective_go)
- 遵循 [Go Code Review Comments](https://github.com/golang/go/wiki/CodeReviewComments)
- Go 版本：**1.26.10+**（`govulncheck` 要求已修复标准库漏洞的补丁版）

### 1.2 命名

| 类型 | 规则 | 示例 |
|---|---|---|
| 包名 | 小写、单词、无下划线 | `channel`, `rules`, `usage`, `relay` |
| 导出类型 | PascalCase | `Channel`, `UsageRecord` |
| 未导出 | camelCase | `selectByWeight`, `channelCache` |
| 接口 | 单方法接口用 `-er` 后缀 | `Notifier`, `Adaptor` |
| 常量 | PascalCase（导出）/ camelCase | `EndReasonDone`, `defaultWindow` |
| 缩写 | 全大写或全小写，不混用 | `ID`, `URL`, `HTTP`（不是 `Id`, `Url`） |

**避免**：

- `GetXxx` 前缀（Go 不用 getter 前缀）→ 直接 `Xxx()`
- 无意义的包名（`util`, `common`, `helpers`）→ 用具体领域名
- 过长的名字（`userAccountConfigurationManager`）→ `userConfig`

### 1.3 错误处理

```go
// 定义在包级
var (
    ErrModelNotFound    = errors.New("model not found")
    ErrChannelExhausted = errors.New("channel exhausted")
    ErrTierExhausted    = errors.New("priority tier exhausted")
)

// 用 %w 保留错误链
return fmt.Errorf("select channel for %s: %w", model, err)

// 判断用 errors.Is
if errors.Is(err, ErrModelNotFound) { ... }
```

**不要**：

```go
return errors.New(err.Error())      // ❌ 丢失错误链
db.Exec(...)                        // ❌ 忽略错误
if err.Error() == "not found" { }   // ❌ 字符串比较
```

**对外错误**：客户端只能看到 `GatewayError.Code/Status/Message`，内部 `Cause` 只进日志。

### 1.4 日志

用 `log/slog`：

```go
slog.Info("request completed",
    "request_id", reqID,
    "model", model,
    "channel_id", ch.ID,
    "attempts", attempts,
    "end_reason", endReason,
    "duration_ms", dur,
)
```

**规则**：

- 用结构化字段，不拼接字符串
- 字段名用 snake_case
- 不在循环里打日志（用汇总）
- 不打完整请求体/响应体、`Authorization`、`Cookie`
- 所有进入日志的外部字符串先脱敏

## 2. 包组织

### 2.1 目录约定

```
cmd/weirgate/          可执行入口
internal/              不对外暴露的代码
  auth/                OIDC、会话、token
  config/              环境变量 + DB 配置快照
  httpapi/             路由、中间件、handler
  relay/               编排、重试、透传
  channel/             渠道模型、缓存、调度
  rules/               规则引擎
  usage/               写入、聚合、查询
  notify/              IM 推送
  store/               postgres / redis 原语
  webdist/             go:embed 前端构建产物（assets/）
protocol/              独立 module（DTO、canon、convert、流事件）
web/                   React 管理面板（独立 npm 项目）
```

**为什么用 `internal/`**：Go 强制外部模块不能 import `internal/`。`protocol/` 是唯一对外暴露的 API。

### 2.2 文件大小

| 建议 | 说明 |
|---|---|
| 单文件 ≤ 500 行 | 超过时考虑拆分 |
| 单函数 ≤ 50 行 | 超过时考虑提取 |
| 嵌套 ≤ 3 层 | 超过时用 early return |

**不要机械拆分**——逻辑内聚比行数重要。

### 2.3 依赖方向

```
cmd → httpapi → relay → channel / rules / usage / notify → store
                   ↓
               protocol（独立 module）

httpapi → auth → store
httpapi → config
```

**规则**：

- `protocol/` 不 import 主模块任何包
- `store/` 不 import `relay/`、`channel/`、`rules/`、`usage/`
- `channel/` 不 import `relay/`
- `rules/` 不 import `relay/`、`usage/`；通过接口读取用量快照
- `relay/` 可以 import `channel/`、`rules/`、`usage/`、`notify/`
- `auth/` 不被 `relay/` import

**检测**：

```bash
go list -deps ./internal/relay | grep weirgate/internal/channel
```

如果 `channel` import 了 `relay`，就是循环。

## 3. 路由与 HTTP

使用 Go 1.22+ `net/http.ServeMux` 的方法与路径模式，不引 Web 框架：

```go
mux := http.NewServeMux()
mux.HandleFunc("POST /v1/chat/completions", h.ChatCompletions)
mux.HandleFunc("POST /v1/messages", h.ClaudeMessages)
mux.HandleFunc("GET /api/channels", h.ListChannels)
mux.HandleFunc("PUT /api/channels/{id}", h.UpdateChannel)
mux.HandleFunc("DELETE /api/rules/{id}", h.DeleteRule)
```

路径参数用 `r.PathValue("id")`。

**为什么不用 Gin/Echo**：3–4 人团队，标准库路由 + 手写中间件更可控；减少抽象层，排查链路更短。

## 4. 并发规范

### 4.1 Goroutine 生命周期

**每个 goroutine 必须有明确的退出条件**：

```go
// ✅ 接受 ctx
go func() {
    for {
        select {
        case <-ctx.Done():
            return
        case job := <-ch:
            process(job)
        }
    }
}()

// ❌ 无法退出
go func() {
    for job := range ch {
        process(job)
    }
}()
```

### 4.2 共享状态

| 场景 | 方式 |
|---|---|
| 只读配置 / 渠道缓存 | `atomic.Pointer[T]` |
| 计数器 | `atomic.Int64` |
| 复杂共享结构 | `sync.Mutex` / `sync.RWMutex` |
| 任务分发 | `channel` |

**优先用 channel 传递所有权**，而不是共享内存 + 锁。

### 4.3 规则引擎的租约

- 任何获取的并发租约必须在 `defer` 或显式路径释放
- 规则跳过、上游失败、客户端断开、panic 恢复都必须释放
- 用 `AttemptState.RuleLeases` 统一管理，收尾时批量释放
- 并发相关代码必须跑 `go test -race`

### 4.4 禁止的模式

| 模式 | 问题 |
|---|---|
| `time.Sleep` 等待并发完成 | 不稳定，不知道要睡多久 |
| `go func() { ... }()` 无退出机制 | goroutine 泄漏 |
| 在循环里 `go` 无限制 | goroutine 爆炸 |
| 持锁时调用外部服务 | 长时间持锁 |
| 在事务内发 HTTP | 长时间持有 DB 连接与锁 |

**替代方案**：

| 需求 | 正确做法 |
|---|---|
| 等待多个 goroutine | `sync.WaitGroup` 或 `errgroup` |
| 限制并发 | `semaphore` 或 buffered channel |
| 超时 | `context.WithTimeout` |

## 5. 测试规范

### 5.1 测试命名

```go
func TestSelectChannel_NoCandidate(t *testing.T)
func TestRuleCooldown_ClientGoneNotCounted(t *testing.T)
func TestConvertOpenAIToCanon_ToolChoice(t *testing.T)
```

规则：`Test<被测函数>_<场景>`，场景描述期望行为。

### 5.2 表驱动测试

```go
func TestXxx(t *testing.T) {
    tests := []struct {
        name    string
        input   Input
        want    Output
        wantErr error
    }{
        // ...
    }

    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            t.Parallel()
            // ...
        })
    }
}
```

Go 1.22+ 循环变量每次迭代独立，不需要 `tt := tt`。

### 5.3 断言

用 `testify`：

```go
require.NoError(t, err)       // 失败时立即终止
assert.Equal(t, want, got)    // 失败时继续
assert.ErrorIs(t, err, ErrX)
```

- `require` 用于前置条件
- `assert` 用于值断言

### 5.4 测试的独立性

**每个测试必须能单独运行**：

```bash
go test -run TestXxx ./internal/channel
```

依赖其他测试的结果说明有共享状态。

## 6. 提交规范

### 6.1 Commit Message

```
<type>(<scope>): <subject>

<body>

<footer>
```

| type | 用途 |
|---|---|
| `feat` | 新功能 |
| `fix` | 修 bug |
| `refactor` | 重构（不改行为） |
| `perf` | 性能优化 |
| `test` | 测试 |
| `docs` | 文档 |
| `chore` | 构建/工具 |
| `ci` | CI 配置 |

**示例**：

```
feat(protocol): add gemini to canon conversion

Implements Gemini request/response/stream conversion to the canonical
format so OpenAI and Claude entries can route to Gemini upstreams.

Closes #12
```

**规则**：

- subject 用祈使句，首字母小写，不加句号
- subject ≤ 72 字符
- body 说明"为什么"而不是"做了什么"
- 一个提交只做一件事

### 6.2 分支策略

```
main                 生产分支，只接受 PR
  ├─ feat/xxx        功能分支
  ├─ fix/xxx         bug 修复
  └─ docs/xxx        文档
```

**PR 要求**：

- 至少 1 人 review
- CI 必须全绿
- 有测试覆盖
- 涉及协议转换的改动必须附黄金用例 diff
- 变更说明清楚

## 7. 代码审查要点

### 7.1 必查项

| 类别 | 检查点 |
|---|---|
| **正确性** | 边界条件、错误路径、并发安全 |
| **协议转换** | 六个方向是否对称；无法表达的字段是否报错而非丢弃 |
| **流式** | 四种结局；首字节后不重试；Gemini EOF 语义 |
| **规则引擎** | 租约是否释放；`client_gone` 是否计失败；快照过期 fail-open |
| **权限** | 是否在 handler 层校验 owner/admin；是否越权查用量 |
| **安全性** | 密钥泄露、SQL 注入、无限制输入、CSRF |
| **性能** | 热路径是否有锁、是否 N+1 查询、是否每请求查 Redis |
| **可维护性** | 命名、重复代码、依赖方向 |
| **测试** | 是否有对应测试、测试是否有效 |

### 7.2 常见问题

| 问题 | 示例 | 建议 |
|---|---|---|
| 忽略错误 | `json.Unmarshal(b, &v)` | 检查 err |
| 无界循环 | `for { ... }` 无退出 | 加 ctx 或条件 |
| 锁内调用外部 | `mu.Lock(); http.Get()` | 先查数据，释放锁，再请求 |
| 循环变量捕获 | Go 1.21 及以下 | 升级到 1.25 |
| 大对象拷贝 | `for _, v := range bigSlice` 里改 v | 用索引 |
| 拼 SQL | `"WHERE id = " + id` | 参数化 |
| 动态 GROUP BY | `fmt.Sprintf("GROUP BY %s", userInput)` | 白名单映射 |
| 前端隐藏按钮当权限 | 只在前端判断 role | handler 层强制校验 |
| 规则租约泄漏 | 跳过渠道时不释放 | `AttemptState` 统一释放 |
| 跨协议静默丢字段 | 转换时忽略不认识的字段 | 返回 400 |

### 7.3 评审话术

**好的评审**：

- "这个错误没有处理，如果 Redis 挂了会怎样？"
- "这个循环在每次迭代里查一次 DB，会 N+1，建议批量查"
- "这个测试只覆盖了 happy path，能否加一个 Gemini EOF 的场景？"
- "这里普通用户能查到别人的用量吗？handler 有没有强制 user_id？"

**避免**：

- "这样写不好"（没说明为什么）
- "改成 xxx"（没解释理由）
- 风格偏好之争（除非有团队约定）

## 8. 依赖管理

### 8.1 引入新依赖的标准

引入前问三个问题：

1. **能否用标准库实现？** 标准库优先
2. **依赖是否活跃维护？** 看最近提交、issue 响应
3. **依赖树有多大？** `go mod graph` 检查间接依赖

**当前允许的依赖**：

| 依赖 | 用途 |
|---|---|
| `github.com/jackc/pgx/v5` | PostgreSQL 驱动 |
| `github.com/redis/go-redis/v9` | Redis 客户端 |
| `github.com/coreos/go-oidc/v3` | OIDC discovery、JWKS 拉取、ID Token 验签 |
| `github.com/golang-jwt/jwt/v5` | 仅测试：生成签名/伪造 token |
| `github.com/prometheus/client_golang` | `/metrics` 指标 |
| `github.com/google/uuid` | UUID 生成 |
| `github.com/samber/lo` | 泛型工具（slice/map 操作） |
| `github.com/tidwall/gjson` | JSON 路径查询（protocol） |
| `github.com/tidwall/sjson` | JSON 修改（protocol 透传改写） |
| `github.com/stretchr/testify` | 测试断言 |

**需要评审的新依赖**：

- Web 框架（本期用 `net/http` + `ServeMux`，不引 gin/echo）
- ORM（本期用 `database/sql` + 手写 SQL，不引 GORM）
- 配置库（本期用手写解析，不引 viper）
- 前端 UI 库：已定（2026-11-25），见 §8.4

**为什么不用 ORM/Web 框架**：

- 手写 SQL 和路由更可控
- 减少抽象层，排查链路更短
- new-api 用 GORM + Gin 是因为需要支持三数据库 + 大量业务，本期不需要

### 8.2 protocol module 的依赖边界

`protocol/go.mod` 只允许：

- `google/uuid`
- `samber/lo`
- `tidwall/gjson`
- `tidwall/sjson`
- `stretchr/testify`（仅测试）

**不允许**：pgx、go-redis、net/http 相关框架、主模块。

### 8.3 依赖更新

```bash
go list -m -u all
go get github.com/jackc/pgx/v5@latest
go mod tidy
go build ./... && go test ./...
```

频率：每月一次。安全漏洞随时更新。

### 8.4 前端依赖与约定（2026-11-25 定）

**技术栈**（替代原 Vue3 + Pinia + Router 方案）：

| 依赖 | 用途 |
|---|---|
| React 19 + Vite + TypeScript | 框架与构建，TS 开 strict |
| Tailwind CSS + shadcn/ui（Radix） | 样式与组件；shadcn 组件源码拷贝进 `web/src/components/ui/`，归仓库所有 |
| React Router | 路由 |
| TanStack Query | 服务端状态（请求缓存、重试、轮询） |
| ECharts（按需注册） | 仪表盘图表，只注册用到的组件 |
| zod | 表单校验，与后端契约镜像（六类规则 config 见 04 §6.2） |

**约定**：

- 组件文件 PascalCase，工具/ hooks camelCase；目录 kebab-case
- API 调用统一走 `web/src/lib/api/`：同源 fetch、CSRF 双提交（读 `weirgate_csrf` Cookie 写 `X-CSRF-Token` 头）、401 统一跳登录
- 服务端数据放 TanStack Query，不自建全局 store 缓存接口数据
- 权限以 API 返回的 `role` / `can_edit` 为准；前端隐藏按钮只是体验，不是安全边界（handler 层强制校验）
- 新增 npm 依赖同样走 §8.1 三问评审；构建产物不入库（`.gitignore`）

## 9. 文档规范

### 9.1 代码注释

**导出符号必须有注释**：

```go
// SelectChannel returns the best channel for the given model and priority tier.
// Channels blocked by rules are skipped without consuming an upstream attempt.
// Returns ErrModelNotFound if no channel serves the model, ErrTierExhausted if
// the current tier has no usable channel, and ErrChannelExhausted if all tiers
// are exhausted.
func SelectChannel(ctx context.Context, model string, tier int, engine *rules.Engine, meta rules.RequestMeta) (*Channel, rules.Lease, *GatewayError)
```

**注释写"为什么"，不写"是什么"**：

```go
// ❌ 重复代码
// increment counter
counter++

// ✅ 说明原因
// The counter must be incremented before the write so a concurrent
// reader never observes the old value with the new flag.
counter++
```

### 9.2 文档更新

**规则**：任何影响外部行为的变更，**先改文档再改代码**。

| 变更 | 需要更新的文档 |
|---|---|
| API 字段/路径 | `02-api-contract.md` |
| 表结构 | `03-data-model.md` |
| 配置项 | `09-configuration.md` |
| 调度/规则 | `04-channel-scheduling.md` |
| 协议转换 | `05-protocol-adaptors.md` + `06-streaming.md` |
| 安全/权限 | `10-security.md` |
| 架构调整 | `01-architecture.md` |

## 10. 工具链

### 10.1 必需工具

```bash
gofmt -w .
go vet ./...
go test -race ./...
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
golangci-lint run --config=.golangci.yml ./...
cd protocol && golangci-lint run --config=../.golangci.yml ./...
go install golang.org/x/vuln/cmd/govulncheck@latest
govulncheck ./...
```

### 10.2 编辑器配置

**VS Code**（`.vscode/settings.json`）：

```json
{
  "go.useLanguageServer": true,
  "go.lintTool": "golangci-lint",
  "go.formatTool": "gofmt",
  "[go]": {
    "editor.formatOnSave": true,
    "editor.codeActionsOnSave": {
      "source.organizeImports": "explicit"
    }
  }
}
```

**GoLand**：默认已配置。

## 11. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 包名 `util` / `common` | 无法判断职责，成为垃圾场 | 用领域名 |
| 错误不包装 | 丢失上下文，排查困难 | `fmt.Errorf(... %w)` |
| 循环里打日志 | 日志爆炸 | 汇总后打一条 |
| goroutine 无退出 | 泄漏，内存增长 | 必须接受 ctx |
| 持锁调外部服务 | 锁等待，延迟尖峰 | 先释放锁 |
| 测试依赖执行顺序 | 偶发失败 | 每个测试独立 |
| 引入重依赖 | 维护成本高 | 标准库优先 |
| 先写代码后补文档 | 文档与实现不符 | 先改文档 |
| protocol module import 主模块 | 循环依赖/构建失败 | CI 跑 `go list -deps` 检查 |
| 规则租约不释放 | Redis 计数只增不减 | 统一 lease 生命周期 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：5 人、6 周、无前端/互转） |
| 2026-11-05 | 收敛：加入 auth/rules/web 结构、OIDC 依赖、ServeMux 路由、规则租约与协议转换评审要点 |
| 2026-11-25 | M6 选型：前端定为 React 19 + Vite + TS + Tailwind + shadcn/ui + Router + TanStack Query + ECharts（按需）+ zod（§8.4）；目录约定补 webdist/ |