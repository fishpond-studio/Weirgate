# 11 · 部署运维

## 1. 构建

### 1.1 本地构建

```bash
# 主程序
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe --tags --always)" \
  -o bin/weirgate ./cmd/weirgate

# 交叉编译（Linux AMD64）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w" -o bin/weirgate-linux-amd64 ./cmd/weirgate
```

**为什么 `CGO_ENABLED=0`**

- 静态链接，不依赖 glibc 版本
- 镜像可以基于 `scratch` 或 `distroless`
- 避免目标机器缺库

**注意**：如果用了需要 CGO 的库（如某些 SQLite 驱动），不能关。本期用 `pgx`（纯 Go），不需要 CGO。

### 1.2 Dockerfile

```dockerfile
FROM golang:1.25-alpine AS builder

WORKDIR /build
COPY go.mod go.sum ./
COPY protocol/go.mod protocol/go.sum ./protocol/
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/weirgate ./cmd/weirgate

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/weirgate /weirgate
COPY --from=builder /build/migrations /migrations

USER nonroot:nonroot
EXPOSE 8080

ENTRYPOINT ["/weirgate"]
```

**为什么用 distroless**

- 无 shell、无包管理器 → 攻击面最小
- 体积小（约 20MB）
- 但**调试困难**（没有 shell 进不去）

**如果团队需要调试**：改用 `alpine` 基础镜像，装 `curl`、`bash`。

### 1.3 构建脚本

```bash
#!/usr/bin/env bash
# scripts/build.sh
set -euo pipefail

VERSION="${VERSION:-$(git describe --tags --always --dirty)}"
LDFLAGS="-s -w -X main.version=${VERSION}"

echo "Building weirgate ${VERSION}"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -trimpath -ldflags "${LDFLAGS}" \
  -o bin/weirgate-linux-amd64 ./cmd/weirgate

echo "Done: bin/weirgate-linux-amd64"
ls -lh bin/weirgate-linux-amd64
```

## 2. 部署形态

### 2.1 单实例（推荐）

```
┌──────────────────────────────────┐
│  nginx / Caddy（TLS 终止）        │
│         ↓                        │
│  weirgate (单实例)                │
│         ↓                        │
│  PostgreSQL + Redis              │
└──────────────────────────────────┘
```

**为什么单实例**

- 5 人团队，运维成本优先
- 单实例可支撑数千 QPS
- 无分布式一致性问题

**扩容路径**（如果需要）：见 [01-architecture.md](01-architecture.md#5-并发模型)。结构上已经预留了扩展点（`atomic.Pointer` 缓存、无状态请求处理），加副本时只需改 3 处。

### 2.2 docker-compose（开发/小规模）

```yaml
# deploy/docker-compose.yml
services:
  weirgate:
    image: weirgate:latest
    container_name: weirgate
    restart: unless-stopped
    ports:
      - "127.0.0.1:8080:8080"
    environment:
      WEIRGATE_DB_DSN: postgres://weirgate:${PG_PASSWORD}@postgres:5432/weirgate?sslmode=disable
      WEIRGATE_REDIS_ADDR: redis:6379
      WEIRGATE_ADMIN_TOKEN: ${ADMIN_TOKEN}
      WEIRGATE_ENCRYPTION_KEY: ${ENCRYPTION_KEY}
      WEIRGATE_LOG_LEVEL: info
    depends_on:
      postgres:
        condition: service_healthy
      redis:
        condition: service_started
    volumes:
      - ./fallback:/var/lib/weirgate
    healthcheck:
      test: ["CMD", "/weirgate", "-health-check"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
    stop_grace_period: 30s

  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_DB: weirgate
      POSTGRES_USER: weirgate
      POSTGRES_PASSWORD: ${PG_PASSWORD}
    volumes:
      - pgdata:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U weirgate"]
      interval: 10s
      timeout: 5s
      retries: 5

  redis:
    image: redis:7-alpine
    command: redis-server --requirepass ${REDIS_PASSWORD} --appendonly yes
    volumes:
      - redisdata:/data

volumes:
  pgdata:
  redisdata:
```

**注意**：

- `127.0.0.1:8080` 只绑本地，由 nginx 转发（不直接暴露）
- `stop_grace_period: 30s` 配合优雅关闭
- `sslmode=disable` 仅因为同一 docker 网络内

### 2.3 systemd（裸机）

```ini
# /etc/systemd/system/weirgate.service
[Unit]
Description=Weirgate AI Gateway
After=network.target postgresql.service redis.service
Wants=postgresql.service redis.service

[Service]
Type=simple
User=weirgate
Group=weirgate
WorkingDirectory=/opt/weirgate
EnvironmentFile=/etc/weirgate/env
ExecStart=/opt/weirgate/weirgate
Restart=on-failure
RestartSec=5s
KillSignal=SIGTERM
TimeoutStopSec=35

# 安全加固
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/weirgate
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
```

## 3. 优雅关闭

```go
func main() {
    // ... 初始化 ...

    srv := &http.Server{
        Addr:    env.HTTPAddr,
        Handler: router,
    }

    // 启动 HTTP 服务
    go func() {
        if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
            slog.Error("http server error", "err", err)
            os.Exit(1)
        }
    }()

    // 等待信号
    sigCh := make(chan os.Signal, 1)
    signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
    <-sigCh

    slog.Info("shutting down")

    // 1. 停止接收新请求，等待在途请求完成（最多 30s）
    ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()

    if err := srv.Shutdown(ctx); err != nil {
        slog.Error("http shutdown error", "err", err)
    }

    // 2. 取消后台任务
    cancelBackground()

    // 3. 等待后台任务退出
    wg.Wait()

    // 4. 关闭 DB/Redis 连接
    db.Close()
    redis.Close()

    slog.Info("shutdown complete")
}
```

**关键顺序**：

1. `srv.Shutdown` 会等待在途请求完成（包括流式请求）
2. 后台任务（缓存重建、用量写入）需要显式取消
3. **用量写入的 flush 必须在最后**——否则 channel 里的记录会丢失

**流式请求的特殊处理**：

`srv.Shutdown` 会等待所有连接关闭。如果某个流式请求持续 5 分钟，`Shutdown` 会被 30s 超时打断。

**建议**：对长流式请求，在收到 SIGTERM 后主动发送一个"服务即将重启"的提示事件，然后关闭连接。

## 4. 健康检查

### 4.1 `/health` 端点

```go
func (h *HealthHandler) Check(c *gin.Context) {
    status := "ok"
    checks := map[string]string{}

    // PG
    ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
    defer cancel()
    if err := h.db.PingContext(ctx); err != nil {
        checks["postgres"] = "fail: " + err.Error()
        status = "degraded"
    } else {
        checks["postgres"] = "ok"
    }

    // Redis
    if err := h.redis.Ping(ctx).Err(); err != nil {
        checks["redis"] = "fail: " + err.Error()
        status = "degraded"
    } else {
        checks["redis"] = "ok"
    }

    // 缓存年龄
    age := int(time.Since(channelCache.BuiltAt()).Seconds())
    checks["channel_cache_age_seconds"] = strconv.Itoa(age)
    if age > 120 {
        status = "degraded"
    }

    code := http.StatusOK
    if status != "ok" {
        code = http.StatusServiceUnavailable
    }

    c.JSON(code, gin.H{
        "status":         status,
        "version":        version,
        "uptime_seconds": int(time.Since(startTime).Seconds()),
        "checks":         checks,
    })
}
```

**设计要点**：

- PG/Redis 故障 → 503（服务确实不可用）
- 缓存过期 → 503（数据可能过期，但服务仍能响应）

**注意**：Redis 故障时服务**仍能工作**（限流降级到本地）。所以 Redis 故障应该返回 `degraded` 而非 `fail`，让负载均衡器继续路由流量。

**权衡**：如果健康检查太严格，Redis 抖动会导致所有实例被摘除。建议：

- 数据库故障 → 503（必须摘除）
- Redis 故障 → 200 + `degraded`（继续服务）

## 5. 监控指标

### 5.1 Prometheus 指标

```
# 请求
weirgate_http_requests_total{method, path, status}
weirgate_http_request_duration_seconds{method, path}       # Histogram
weirgate_http_request_size_bytes{method, path}
weirgate_http_response_size_bytes{method, path}

# 上游
weirgate_upstream_requests_total{channel_id, channel_name, protocol, status}
weirgate_upstream_duration_seconds{channel_id}              # Histogram
weirgate_upstream_errors_total{channel_id, error_code}

# 渠道
weirgate_channel_cache_age_seconds
weirgate_channel_cache_rebuild_total{status}
weirgate_channel_select_total{group, model}
weirgate_channel_select_no_candidate_total
weirgate_channel_circuit_open

# 用量
weirgate_usage_records_total
weirgate_usage_dropped_total
weirgate_usage_batch_flush_total{status}

# 通知
weirgate_notify_total{notifier, status}

# 运行时
go_goroutines
go_memstats_alloc_bytes
go_gc_duration_seconds
```

### 5.2 关键告警

| 告警 | 条件 | 严重度 |
|---|---|---|
| 服务不可用 | `/health` 连续 3 次 503 | Critical |
| 错误率过高 | 5 分钟窗口错误率 > 10% | Critical |
| 上游延迟 | P95 > 3s 持续 5 分钟 | Warning |
| 缓存过期 | `cache_age_seconds > 120` | Warning |
| 无可用渠道 | `no_candidate_total` 5 分钟内 > 100 | Critical |
| 用量丢弃 | `usage_dropped_total` 增加 | Warning |
| 落盘兜底 | `usage_fallback_file_total > 0` | Warning |
| Redis 故障 | 健康检查 `redis: fail` | Warning |
| 通知失败 | `notify_total{status="error"} > 0` 持续 | Warning |

### 5.3 Grafana 面板建议

| 面板 | 内容 |
|---|---|
| 总览 | QPS、错误率、P50/P95 延迟、活跃渠道数 |
| 按渠道 | 每渠道的 QPS、错误率、延迟 |
| 按模型 | 每模型的 QPS、token 吞吐 |
| 用量 | 每小时请求数、token 数趋势 |
| 系统 | goroutine 数、内存、GC |

## 6. 日志

### 6.1 结构化日志

```go
slog.Info("request completed",
    "request_id", ctx.RequestID,
    "method", "POST",
    "path", "/v1/chat/completions",
    "status", 200,
    "duration_ms", 823,
    "channel_id", 1,
    "model", "gpt-4o",
    "attempts", 1,
)
```

**必含字段**：

- `request_id`（用于串联一次请求的所有日志）
- `channel_id`（用于排查渠道问题）
- `attempts`（是否重试过）

**禁止**：

- 完整请求体（可能含用户数据）
- Authorization 头
- API Key

### 6.2 日志级别

| 级别 | 使用场景 |
|---|---|
| `error` | 需要人工介入的故障（DB 不可用、panic） |
| `warn` | 异常但已自动恢复（重试成功、熔断触发） |
| `info` | 正常业务事件（请求完成、缓存重建） |
| `debug` | 排查用（请求参数、上游响应摘要） |

**生产环境**：`info`。`debug` 只在排查问题时临时开启。

### 6.3 日志采集

```
应用 → stdout（JSON）→ 容器日志 → 采集器（Loki/ELK）
```

**不要写文件**——容器环境下文件会丢，且不利于采集。

## 7. 备份与恢复

### 7.1 数据库备份

```bash
# 每天全量备份
pg_dump -Fc -h host -U weirgate weirgate > /backup/weirgate-$(date +%Y%m%d).dump

# 保留 30 天
find /backup -name "weirgate-*.dump" -mtime +30 -delete
```

**恢复**：

```bash
pg_restore -h host -U weirgate -d weirgate_restored -Fc /backup/weirgate-20261105.dump
```

**注意**：

- `usage_logs` 数据量大，可以排除（它可以从预聚合恢复或直接丢弃）
- `channels.api_key_enc` 依赖 `WEIRGATE_ENCRYPTION_KEY`，恢复时必须用同一个密钥

### 7.2 配置备份

环境变量文件 `/etc/weirgate/env` 必须备份，且**加密存储**（含加密密钥）。

## 8. 升级流程

```
1. 备份数据库
2. 构建新版本镜像/二进制
3. 检查迁移文件（新版本可能含 DDL）
4. 停旧版本（优雅关闭，30s）
5. 启动新版本（自动执行迁移）
6. 检查 /health
7. 验证一次真实请求
```

**回滚**：

```
1. 停新版本
2. 恢复数据库备份（如果迁移改变了 schema）
3. 启动旧版本
```

**注意**：迁移的 `down` 脚本必须可靠。上线前在测试环境验证过回滚。

## 9. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 用 CGO 编译 | 依赖 glibc 版本，部署失败 | `CGO_ENABLED=0` |
| 优雅关闭时没 flush 用量 | 丢数据 | `Shutdown` 后再 cancel 后台任务 |
| `stop_grace_period` 小于 `Shutdown` 超时 | 被 SIGKILL，丢失在途请求 | 容器 30s，Shutdown 25s |
| 健康检查太严格（Redis 故障就 503） | Redis 抖动导致全实例摘除 | Redis 故障返回 degraded |
| 日志写文件 | 容器重启后丢失 | 写 stdout |
| 日志打印请求体 | 泄露用户数据 | 只打印摘要 |
| 备份时没备份加密密钥 | 恢复后渠道 Key 无法解密 | 密钥单独加密备份 |
| 迁移 `down` 没验证 | 回滚失败 | 上线前测回滚 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿 |
