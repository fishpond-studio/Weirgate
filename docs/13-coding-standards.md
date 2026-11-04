# 13 · 开发规范

## 1. 代码风格

### 1.1 基本规则

- 遵循 `gofmt`（CI 强制检查）
- 遵循 `go vet`
- 遵循 [Effective Go](https://go.dev/doc/effective_go)
- 遵循 [Go Code Review Comments](https://github.com/golang/go/wiki/CodeReviewComments)

### 1.2 命名

| 类型 | 规则 | 示例 |
|---|---|---|
| 包名 | 小写、单词、无下划线 | `channel`, `usage`, `relay` |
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

**错误值**：

```go
// 定义在包级
var (
    ErrModelNotFound    = errors.New("model not found")
    ErrChannelExhausted = errors.New("channel exhausted")
)
```

**错误包装**：

```go
// 用 %w 保留错误链
return fmt.Errorf("select channel for %s: %w", model, err)

// 判断用 errors.Is
if errors.Is(err, ErrModelNotFound) { ... }
```

**不要**：

```go
// ❌ 丢失错误链
return errors.New(err.Error())

// ❌ 忽略错误
db.Exec(...)

// ❌ 用字符串比较错误
if err.Error() == "not found" { ... }
```

### 1.4 日志

用 `log/slog`（Go 1.21+ 标准库）：

```go
slog.Info("request completed",
    "request_id", reqID,
    "model", model,
    "duration_ms", dur,
)
```

**规则**：

- 用结构化字段，不拼接字符串
- 字段名用 snake_case
- 不在循环里打日志（用汇总）
- 不打完整请求体/响应体

## 2. 包组织

### 2.1 目录约定

```
internal/            不对外暴露的代码
  relay/             按领域分包
    relay.go         主要类型和入口
    attempt.go       相关功能
    retry.go
cmd/                 可执行入口
protocol/            独立 module（对外可用）
```

**为什么用 `internal/`**

Go 的 `internal/` 目录强制外部模块不能 import。这样主模块的内部实现不会被误用，`protocol/` 是唯一对外暴露的 API。

### 2.2 文件大小

| 建议 | 说明 |
|---|---|
| 单文件 ≤ 500 行 | 超过时考虑拆分 |
| 单函数 ≤ 50 行 | 超过时考虑提取 |
| 嵌套 ≤ 3 层 | 超过时用 early return |

**不要机械拆分**——如果一个文件的逻辑是内聚的（如同一领域的所有方法），500 行也可以接受。**关键是逻辑内聚，不是行数。**

### 2.3 循环依赖

**规则**：

```
relay → channel, usage, notify
channel → store
usage → store
notify → （无依赖）
store → （无依赖，只依赖 pgx/redis 库）
protocol → （无依赖，只依赖第三方工具库）
```

**检测**：

```bash
go list -deps ./internal/relay | grep weirgate/internal/channel
```

如果 `channel` 里 import 了 `relay`，就是循环。用 `go vet` 或构建时会报错。

## 3. 并发规范

### 3.1 Goroutine 生命周期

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

**第二例的问题**：如果 `ch` 永不关闭，goroutine 泄漏。必须能通过 `ctx` 取消。

### 3.2 共享状态

| 场景 | 方式 |
|---|---|
| 只读配置 | `atomic.Pointer[T]` |
| 计数器 | `atomic.Int64` |
| 复杂共享结构 | `sync.Mutex` 或 `sync.RWMutex` |
| 任务分发 | `channel` |

**优先用 channel 传递所有权**，而不是共享内存 + 锁。

```go
// ✅ 通过 channel 传递
type job struct { data []byte }
jobs := make(chan job)
go func() {
    for j := range jobs {
        // 独占访问 j.data
    }
}()
```

### 3.3 禁止的模式

| 模式 | 问题 |
|---|---|
| `time.Sleep` 等待并发完成 | 不稳定，不知道要睡多久 |
| `go func() { ... }()` 无退出机制 | goroutine 泄漏 |
| 在循环里 `go` 无限制 | goroutine 爆炸 |
| 持锁时调用外部服务 | 长时间持锁 |

**替代方案**：

| 需求 | 正确做法 |
|---|---|
| 等待多个 goroutine | `sync.WaitGroup` 或 `errgroup` |
| 限制并发 | `semaphore` 或 buffered channel |
| 超时 | `context.WithTimeout` |

```go
// 限制并发用 errgroup + semaphore
g, ctx := errgroup.WithContext(ctx)
g.SetLimit(10)
for _, item := range items {
    item := item
    g.Go(func() error {
        return process(ctx, item)
    })
}
return g.Wait()
```

## 4. 测试规范

### 4.1 测试命名

```go
func TestSelectChannel_NoCandidate(t *testing.T)      // 函数_场景
func TestValidateChatRequest_MaxTokensExceeded(t *testing.T)
```

**规则**：`Test<被测函数>_<场景>`，场景描述期望行为。

### 4.2 表驱动测试

```go
func TestXxx(t *testing.T) {
    tests := []struct{
        name    string
        input   Input
        want    Output
        wantErr error
    }{
        // ...
    }

    for _, tt := range tests {
        tt := tt  // Go 1.22 前需要；1.22+ 不需要
        t.Run(tt.name, func(t *testing.T) {
            t.Parallel()
            // ...
        })
    }
}
```

**Go 1.22+**：`tt := tt` 不再需要（循环变量每次迭代独立）。但保留也无害。

### 4.3 断言

用 `testify`：

```go
require.NoError(t, err)       // 失败时立即终止
assert.Equal(t, want, got)    // 失败时继续
assert.ErrorIs(t, err, ErrX)
```

**规则**：

- `require` 用于前置条件（失败后继续测试无意义）
- `assert` 用于值断言（失败后可以继续检查其他值）

### 4.4 测试的独立性

**每个测试必须能单独运行**：

```bash
go test -run TestXxx ./internal/channel
```

如果依赖其他测试的结果，说明有共享状态。

## 5. 提交规范

### 5.1 Commit Message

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
feat(channel): add weighted random selection

Implements priority-based degradation with weighted random selection
within the same priority tier. Includes smoothing for zero-weight
channels to avoid starvation.

Closes #12
```

**规则**：

- subject 用祈使句，首字母小写，不加句号
- subject ≤ 72 字符
- body 说明"为什么"而不是"做了什么"（代码本身说明做了什么）
- 一个提交只做一件事

### 5.2 分支策略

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
- 变更说明清楚

## 6. 代码审查要点

### 6.1 必查项

| 类别 | 检查点 |
|---|---|
| **正确性** | 边界条件、错误路径、并发安全 |
| **安全性** | 是否有密钥泄露、SQL 注入、无限制输入 |
| **性能** | 热路径是否有锁、是否有 N+1 查询 |
| **可维护性** | 命名是否清晰、是否有重复代码 |
| **测试** | 是否有对应测试、测试是否有效 |

### 6.2 常见问题

| 问题 | 示例 | 建议 |
|---|---|---|
| 忽略错误 | `json.Unmarshal(b, &v)` | 检查 err |
| 无界循环 | `for { ... }` 无退出 | 加 ctx 或条件 |
| 锁内调用外部 | `mu.Lock(); http.Get()` | 先查数据，释放锁，再请求 |
| 循环变量捕获 | Go 1.21 及以下 | 加 `x := x` |
| 大对象拷贝 | `for _, v := range bigSlice` 里改 v | 用索引 `for i := range` |
| 拼 SQL | `"WHERE id = " + id` | 参数化 |

### 6.3 评审话术

**好的评审**：

- "这里的错误没有处理，如果 Redis 挂了会怎样？"
- "这个循环在每次迭代里查一次 DB，会 N+1，建议批量查"
- "这个测试只覆盖了 happy path，能否加一个上游 500 的场景？"

**避免**：

- "这样写不好"（没说明为什么）
- "改成 xxx"（没解释理由）
- 风格偏好之争（除非有团队约定）

## 7. 依赖管理

### 7.1 引入新依赖的标准

引入前问三个问题：

1. **能否用标准库实现？** 标准库优先
2. **依赖是否活跃维护？** 看最近提交、issue 响应
3. **依赖树有多大？** `go mod graph` 检查间接依赖

**当前允许的依赖**：

| 依赖 | 用途 |
|---|---|
| `github.com/jackc/pgx/v5` | PostgreSQL 驱动 |
| `github.com/redis/go-redis/v9` | Redis 客户端 |
| `github.com/google/uuid` | UUID 生成 |
| `github.com/samber/lo` | 泛型工具（slice/map 操作） |
| `github.com/tidwall/gjson` | JSON 路径查询 |
| `github.com/tidwall/sjson` | JSON 修改 |
| `github.com/stretchr/testify` | 测试断言 |

**需要评审的新依赖**：

- Web 框架（本期用 `net/http` + 轻量路由，不引 gin/echo）
- ORM（本期用 `database/sql` + 手写 SQL，不引 GORM）
- 配置库（本期用手写解析，不引 viper）

**为什么不用 ORM/Web 框架**

- 5 人团队，手写 SQL 和路由更可控
- 减少抽象层，排查问题时链路更短
- new-api 用 GORM + Gin 是因为需要支持三数据库 + 大量业务，本期不需要

### 7.2 依赖更新

```bash
# 检查可更新
go list -m -u all

# 更新单个
go get github.com/jackc/pgx/v5@latest
go mod tidy

# 验证
go build ./... && go test ./...
```

**频率**：每月一次。安全漏洞（`govulncheck` 报警）随时更新。

## 8. 文档规范

### 8.1 代码注释

**导出符号必须有注释**：

```go
// SelectChannel returns the best channel for the given group and model.
// The retry parameter determines which priority tier to use; retry=0 uses
// the highest priority. Returns ErrModelNotFound if no channel serves the
// model, and ErrChannelExhausted if all priority tiers are exhausted.
func SelectChannel(group, model string, retry int) (*Channel, error) {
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

### 8.2 文档更新

**规则**：任何影响外部行为的变更，**先改文档再改代码**。

| 变更 | 需要更新的文档 |
|---|---|
| API 字段/路径 | `02-api-contract.md` |
| 表结构 | `03-data-model.md` |
| 配置项 | `09-configuration.md` |
| 架构调整 | `01-architecture.md` |

## 9. 工具链

### 9.1 必需工具

```bash
# 格式化
gofmt -w .

# 静态检查
go vet ./...

# 更严格的检查（可选）
go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest
golangci-lint run

# 漏洞扫描
go install golang.org/x/vuln/cmd/govulncheck@latest
govulncheck ./...
```

### 9.2 编辑器配置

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

**GoLand**：默认已配置，无需额外设置。

### 9.3 Makefile

```makefile
.PHONY: build test test-short lint vet fmt clean

build:
	CGO_ENABLED=0 go build -trimpath -o bin/weirgate ./cmd/weirgate

test:
	go test -race ./...

test-short:
	go test -short -race ./...

vet:
	go vet ./...
	cd protocol && go vet ./...

lint:
	golangci-lint run

fmt:
	gofmt -w .
	go mod tidy
	cd protocol && go mod tidy

clean:
	rm -rf bin/
```

## 10. 常见陷阱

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

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
