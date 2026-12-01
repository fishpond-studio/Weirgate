# 11 · 部署运维

## 1. 构建

### 1.1 前端

前端是独立的 React 项目（React 19 + Vite + TS + Tailwind CSS + shadcn/ui），位于 `web/`：

```bash
cd web
npm ci
npm run build          # 产物输出到 web/dist
```

构建产物在最终 Go 构建时复制到 `internal/webdist/assets/`，通过 `go:embed all:assets` 嵌入二进制。

- 仓库保留 `internal/webdist/assets/.gitkeep`，保证没构建前端时也能编译
- `web/dist` 和 `internal/webdist/assets/*` 中的构建产物加入 `.gitignore`
- 本地只写后端时，前端页面返回占位页；不影响 API

### 1.2 后端

```bash
# 主程序
CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=$(git describe --tags --always)" \
  -o bin/weirgate ./cmd/weirgate

# 交叉编译（Linux AMD64）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w" -o bin/weirgate-linux-amd64 ./cmd/weirgate
```

**为什么 `CGO_ENABLED=0`**：静态链接，不依赖 glibc；镜像可基于 `distroless`；避免目标机器缺库。本期用 `pgx`（纯 Go），不需要 CGO。

### 1.3 Makefile

```makefile
.PHONY: build build-backend web test test-short test-integration lint vet fmt clean

web:
	cd web && npm ci && npm run build
	rm -rf internal/webdist/assets/*
	touch internal/webdist/assets/.gitkeep
	cp -r web/dist/* internal/webdist/assets/

build-backend:
	CGO_ENABLED=0 go build -trimpath -o bin/weirgate ./cmd/weirgate

build: web build-backend

test:
	go test -race ./...
	cd protocol && go test -race ./...

test-short:
	go test -short -race ./...
	cd protocol && go test -short -race ./...

test-integration:
	WEIRGATE_TEST_DB_DSN=$${WEIRGATE_TEST_DB_DSN:?} \
	WEIRGATE_TEST_REDIS_ADDR=$${WEIRGATE_TEST_REDIS_ADDR:?} \
	go test -race ./...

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
	rm -rf bin/ web/dist
```

### 1.4 Dockerfile

实际文件见仓库根目录 [Dockerfile](../Dockerfile)（配套 [.dockerignore](../.dockerignore) 控制构建上下文、防止 `.env*` 泄入镜像）：

```dockerfile
FROM --platform=$BUILDPLATFORM node:20-alpine AS web-builder
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /build
# protocol/ 是 replace 进来的独立 module，下载依赖前需要它的 go.mod
COPY go.mod go.sum ./
COPY protocol/go.mod protocol/go.sum ./protocol/
RUN go mod download
COPY . .
# 用前端构建产物覆盖占位目录（git 中只有 .gitkeep）
COPY --from=web-builder /web/dist/ ./internal/webdist/assets/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/weirgate ./cmd/weirgate
# 用量落盘兜底目录；属主改为 distroless nonroot(65532) 以便运行时可写
RUN mkdir -p /var/lib/weirgate && chown 65532:65532 /var/lib/weirgate

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/weirgate /weirgate
COPY --from=builder --chown=nonroot:nonroot /var/lib/weirgate /var/lib/weirgate
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/weirgate"]
```

**要点**：

- **为什么用 distroless**：无 shell、无包管理器，攻击面最小，体积约 20MB。调试困难时可临时改用 `alpine` 基础镜像
- **迁移不需要 COPY**：SQL 迁移经 `migrations/embed.go` 的 `go:embed` 打进二进制，启动时自动执行
- **Go 版本钉 1.26.11**：与 CI 一致（含 govulncheck 要求的 stdlib 补丁）；官方 golang 镜像 `GOTOOLCHAIN=local`，低于 `go.mod` 的 1.26.10 会直接构建失败
- **`--platform=$BUILDPLATFORM` + `TARGETOS/TARGETARCH`**：构建阶段始终跑在宿主机原生架构上，Go 交叉编译到目标架构。在 arm64 Mac 上 `docker buildx build --platform linux/amd64` 不必让 npm/tsc/go 全程跑 QEMU 模拟
- **数据目录属主**：distroless nonroot 是 uid 65532，镜像内预建并 chown 了 `/var/lib/weirgate`——这只在**无挂载**运行时提供可写默认路径；compose 用 bind mount 映射宿主机目录时，镜像内路径被遮蔽，属主以宿主机目录为准（一次性初始化见 §2.2）。网关启动时会对数据目录做**写探测**（建临时文件再删）：目录存在但不可写＝挂载属主错，直接打 error 并**禁用**兜底、把 `weirgate_data_dir_writable` 置 0（§6.2 Critical 告警），绝不静默改用容器可写层里的 `./data`（那份数据重建即丢，见 §2.2）
- 版本号通过构建参数注入：`docker build --build-arg VERSION=$(git describe --tags --always) .`

### 1.5 发版流程

发布由 GitHub Actions 的 `.github/workflows/release.yml` 完成，**打 tag 即发布**，不需要手动跑任何构建命令：

```bash
git tag -s v1.2.0 -m "release v1.2.0"
git push origin v1.2.0
```

tag 词汇表是**受限**的，只允许三种（其余一律在 `meta` job 报错并提示下一个该打的 tag）：

| tag | 含义 | GHCR `fishpond-studio/weirgate` | Docker Hub `fpstd/weirgate` |
|---|---|---|---|
| `v1.2.3` | 正式版 | `v1.2.3` `1.2.3` `latest` `v1` `v1.2` | 同左 |
| `v1.2.3-rc.N` | 候选版，N 取 0–9 | `v1.2.3-rc.N` `1.2.3-rc.N` `rc` | 同左 |
| `v1.2.3-beta.N` | 内测版，N 取 0–9 | `v1.2.3-beta.N` `1.2.3-beta.N` `beta` | **不发布** |

被拒绝的写法与对应提示：

- `alpha` 及任何其它标识符 —— 明确列出允许的三个渠道，并说明想新增渠道要先改 workflow 里的白名单和镜像仓库策略
- `v1.2.3-rc`（缺序号） —— 提示写成 `-rc.1`，理由是无序号无法排序，重打同名 tag 会静默改变用户拉到的内容
- `v1.2.3-rc.10` 及以上 —— 提示单版本十候选通常意味着没收敛，下一步该是 `-beta.1→rc.1` 或递增版本号
- `v1.2` / `v1.2.3.4` / `V1.2.3` / `1.2.3` —— 给出正确形态与常见错误清单

要点：

- **`latest` 只在真正式版移动**。手动把 `v1.4.0` 勾成 prerelease 重发，只会推精确版本标签，不会把 `latest` 挪走。
- **一次构建推两个仓库**：buildx 把同一份多架构 manifest（linux/amd64 + linux/arm64）分别打上两边标签，不是构建两遍。
- Docker Hub 凭据缺失时**自动跳过**，只发 GHCR，不会把发布弄失败（step 级 `if` 读不到 `secrets`，所以判定在 `meta` 里经 `env` 转成 output）。
- 同时产出 5 个平台的二进制（linux/darwin 的 amd64+arm64、windows amd64）+ `SHA256SUMS.txt` + 两个 compose 文件，挂到 GitHub Release，说明由 `--generate-notes` 从合并的 PR 生成。
- 发布前置一道 `verify`（build + 单元测试，不含数据库集成测试），坏 tag 不会发货。
- 发布中途失败（比如镜像推成功、Release 创建失败）用 `workflow_dispatch` 填同一个 tag 重跑：已存在的 Release 走 `gh release upload --clobber` 覆盖资产并保留已写的 notes。

需要配置的仓库 secret：`DOCKERHUB_USERNAME`、`DOCKERHUB_TOKEN`（Docker Hub 的 Read/Write access token）。镜像地址 `fpstd/weirgate` 写在 workflow 顶层 `env.HUB_IMAGE`，**不跟随 token 持有者**，换维护人或换 CI 机器人时对外地址不变。

---

## 2. 部署形态

### 2.1 单实例（推荐）

```
┌──────────────────────────────────────────┐
│  nginx / Caddy（TLS 终止、限流、访问日志） │
│         ↓                                │
│  weirgate（单二进制，内含 React 前端）     │
│         ↓                                │
│  PostgreSQL + Redis                      │
└──────────────────────────────────────────┘
```

**为什么单实例**：3–4 人团队，运维成本优先；单实例可支撑数千 QPS；无分布式一致性问题。结构上已预留扩展点（`atomic.Pointer` 缓存、无状态请求处理）。

### 2.2 docker-compose

实际文件见 [deploy/docker-compose.yml](../deploy/docker-compose.yml)（gateway + PostgreSQL 16 + Redis 7），环境变量模板见 [deploy/.env.example](../deploy/.env.example)。

```bash
cd deploy
cp .env.example .env      # 填写 PUBLIC_BASE_URL、PG_PASSWORD、密钥与 OIDC 配置
mkdir -p data/weirgate && sudo chown 65532:65532 data/weirgate   # 一次性初始化
docker compose pull       # 拉取 fpstd/weirgate:latest
docker compose up -d
curl http://127.0.0.1:8080/health
```

**注意**：

- `127.0.0.1:8080` 只绑本地，由 nginx 转发，不直接暴露
- `stop_grace_period: 40s` 配合优雅关闭（覆盖 Shutdown 25s + 两段排空宽限各 5s）
- `sslmode=disable` 仅因为同一 docker 网络内
- 没有独立前端容器：前端已经嵌入 Go 二进制
- 存储**直接映射宿主机目录**（不使用 docker volumes）：`deploy/data/{weirgate,postgres,redis}`，开发栈用 `deploy/data-dev/`，两者均已被 gitignore；重置 = 删目录
- ⚠️ `deploy/data/` 位于 git 工作树内：**勿在部署目录执行 `git clean -xdf`**，它会连生产 PGDATA 与 `deploy/.env` 一起删掉（不可恢复）；必须清理时带排除参数 `git clean -xdf -e deploy/data -e deploy/.env`
- PostgreSQL 备份用 `pg_dump`（§8.1）：运行中直接拷贝数据目录**不是崩溃一致**的，不能当备份手段
- 属主处理：PG/Redis 官方镜像 entrypoint 首启会自动 chown 自己的数据目录；gateway 是 distroless nonroot(65532) 且无 shell，**不能**自行 chown，首次启动前必须执行 `mkdir -p data/weirgate && sudo chown 65532:65532 data/weirgate`。漏做时启动写探测会显式报 `data dir not writable, usage fallback disabled`（error 级，附 chown 提示）并把 `weirgate_data_dir_writable` 置 0，网关仍运行但**禁用**用量落盘兜底——§6.2 的 Critical 告警立即可见，当天即发现
  - 这里刻意**不回退**到 `./data`：distroless 的 `WORKDIR` 是 `/home/nonroot`，容器内 `./data` 落在镜像可写层，兜底文件看似写成功、下次 `docker compose down`/重建即全部丢失，比直接禁用更隐蔽。只有「配置目录压根建不出来」（如非 root 本机跑默认的 `/var/lib/weirgate`）才回退 `./data`，此时打 warn `data dir not creatable, using ./data`
- SELinux 启用的主机（RHEL/Fedora 系）给挂载路径加 `:z` 后缀
- 必填变量用 `${VAR:?}` 语法，缺失时 compose 直接报错，避免带着空密钥启动
- 健康检查：gateway 用 `/weirgate -health-check`（distroless 无 curl）；Redis 的 healthcheck 带密码探测，`REDIS_PASSWORD` 为空时等价于无认证 ping
- `depends_on` 等 postgres/redis 都 healthy 才启动 gateway，首次部署时迁移自动执行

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
TimeoutStopSec=45

NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/weirgate
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
```

## 3. 前端开发与联调

**开发模式**：

```bash
# 终端 1：后端
go run ./cmd/weirgate

# 终端 2：前端
cd web && npm run dev
```

Vite 配置代理，把 `/api` 和 `/v1` 转发到 `http://localhost:8080`。前端与后端同源部署，**不需要 CORS**。

**生产构建**：`make build` 会先构建前端再编译 Go 二进制。

## 4. 优雅关闭

```go
func main() {
    srv := &http.Server{Addr: env.HTTPAddr, Handler: router}

    go func() {
        if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
            slog.Error("http server error", "err", err)
            os.Exit(1)
        }
    }()

    sigCh := make(chan os.Signal, 1)
    signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
    <-sigCh

    slog.Info("shutting down")

    // 1. 停止接收新请求，等待在途请求完成（最多 25s）
    ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
    defer cancel()
    if err := srv.Shutdown(ctx); err != nil {
        slog.Error("http shutdown error", "err", err)
    }

    // 2. 等活跃 handler 真正退出（最多 5s 宽限）；宽限到期则 srv.Close 强制
    //    断开剩余连接、再给 5s 二次排空，最后才停用量 Recorder
    stopRecorderAfterHandlers(&activeRequests, 5*time.Second,
        func() { _ = srv.Close() }, cancelRecorder, logger)

    // 3. 取消其余后台任务，等待退出（Recorder 会在退出前 flush）
    cancelBackground()
    wg.Wait()

    // 4. 关闭 DB/Redis 连接
    db.Close()
    redis.Close()

    slog.Info("shutdown complete")
}
```

`activeRequests` 是最外层中间件维护的显式计数器 `activeTracker`（每个 handler 进入 +1、
退出 -1，归零时关闭 idle 通道）。这里不能用 `sync.WaitGroup`：计数归零后再 `Add(1)` 与
`Wait` 并发是文档明令禁止的竞态，而 `Shutdown` 关闭监听后，已接受连接上的新请求仍可能
在排空等待期间进入 handler。

**关键顺序**：

1. `srv.Shutdown` 等待在途请求完成（包括流式请求）
2. **`Shutdown` 的超时不会终止仍在跑的 handler**：超时返回后 handler 可能还在执行、
   还会在最后一刻 `Enqueue` 用量记录。必须先等 `activeRequests` 排空（有界宽限 5s，
   防止卡死的 handler 拖住停机），再取消 Recorder——否则尾部请求的用量会丢
3. **宽限到期后 `srv.Close` 强制断开剩余连接**，让 handler 的请求 context 被取消、
   走到最后的 `Enqueue`，再给一段有界宽限（5s）二次排空，然后才停 Recorder
4. 其余后台任务显式取消；**用量写入的 flush 必须在 DB 关闭之前**
5. 容器 `stop_grace_period`（40s）必须覆盖 `Shutdown` 超时（25s）+ 两段排空宽限（各 5s）

**流式请求**：`srv.Shutdown` 会等待所有连接关闭。如果某个流式请求持续 5 分钟，`Shutdown` 会被 25s 超时打断。建议对长流式请求在 SIGTERM 后主动发送结束事件并关闭。

## 5. 健康检查

### 5.1 `/health` 端点

```go
func (h *HealthHandler) Check(w http.ResponseWriter, r *http.Request) {
    status := "ok"
    checks := map[string]string{}

    ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
    defer cancel()

    if err := h.db.PingContext(ctx); err != nil {
        checks["postgres"] = "fail"
        status = "degraded"
    } else {
        checks["postgres"] = "ok"
    }

    if err := h.redis.Ping(ctx).Err(); err != nil {
        checks["redis"] = "degraded"
        status = "degraded"
    } else {
        checks["redis"] = "ok"
    }

    age := int(time.Since(channelCache.BuiltAt()).Seconds())
    checks["channel_cache_age_seconds"] = strconv.Itoa(age)
    cacheStale := age > 120
    if cacheStale {
        status = "degraded"
    }

    // PG 故障或缓存严重过期 → 503；Redis 故障 → 200 + degraded
    code := http.StatusOK
    if checks["postgres"] != "ok" || cacheStale {
        code = http.StatusServiceUnavailable
    }
    // ... 写 JSON
}
```

**设计要点**：

- PG 故障 → 503（服务确实不可用）
- Redis 故障 → 200 + `degraded`（AI 流量可降级运行：限流走本地、会话不可用）
- 缓存过期 → 503（数据可能严重过期）

**权衡**：健康检查太严格会让 Redis 抖动导致所有实例被摘除。

### 5.2 `-health-check` 参数

distroless 镜像没有 curl，容器健康检查用二进制自身：

```bash
/weirgate -health-check   # 请求 http://127.0.0.1:8080/health，失败退出非 0
```

## 6. 监控指标

### 6.1 Prometheus 指标

```
# 请求
weirgate_http_requests_total{method, path, status}
weirgate_http_request_duration_seconds{method, path}       # Histogram
weirgate_http_request_size_bytes{method, path}
weirgate_http_response_size_bytes{method, path}

# 鉴权
weirgate_auth_token_total{result}
weirgate_auth_session_total{result}
weirgate_auth_oidc_login_total{result}

# 上游
weirgate_upstream_requests_total{channel_id, type, status}
weirgate_upstream_duration_seconds{channel_id}             # Histogram
weirgate_upstream_errors_total{channel_id, error_code}

# 渠道与规则
weirgate_channel_cache_age_seconds
weirgate_channel_cache_rebuild_total{status}
weirgate_channel_select_total{model}
weirgate_channel_select_no_candidate_total
weirgate_rule_filter_total{rule_type, action}
weirgate_rule_cooldown_open
weirgate_rule_concurrency_inflight{channel_id}

# 用量
weirgate_usage_records_total
weirgate_usage_dropped_total
weirgate_usage_batch_flush_total{status}
weirgate_usage_aggregate_total{status}
weirgate_usage_snapshot_age_seconds
weirgate_data_dir_writable                                # 启动写探测置位：1 可写 / 0 兜底失效

# 通知
weirgate_notify_total{notifier, status}

# 运行时
go_goroutines
go_memstats_alloc_bytes
go_gc_duration_seconds
```

### 6.2 关键告警

| 告警 | 条件 | 严重度 |
|---|---|---|
| 服务不可用 | `/health` 连续 3 次 503 | Critical |
| 错误率过高 | 5 分钟窗口错误率 > 10% | Critical |
| 上游延迟 | P95 > 3s 持续 5 分钟 | Warning |
| 缓存过期 | `cache_age_seconds > 120` | Warning |
| 无可用渠道 | `no_candidate_total` 5 分钟内 > 100 | Critical |
| 规则大量跳过 | `rule_filter_total{action="skip"}` 5 分钟内 > 500 | Warning |
| 冷却渠道堆积 | `rule_cooldown_open > 0` 持续 10 分钟 | Warning |
| 数据目录不可用 | `data_dir_writable == 0` | Critical |
| 用量丢弃 | `usage_dropped_total` 增加 | Warning |
| 落盘兜底 | `usage_fallback_file_total > 0` | Warning |
| 用量批次落库失败 | `usage_batch_flush_total{status="error"}` 增加 | Warning |
| 统计快照过期 | `usage_snapshot_age_seconds > 300` | Warning |
| Redis 故障 | 健康检查 `redis: degraded` | Warning |
| 通知失败 | `notify_total{status="error"} > 0` 持续 | Warning |

### 6.3 Grafana 面板建议

| 面板 | 内容 |
|---|---|
| 总览 | QPS、错误率、P50/P95 延迟、活跃渠道数 |
| 按渠道 | 每渠道的 QPS、错误率、延迟、冷却状态 |
| 按模型 | 每模型的 QPS、token 吞吐 |
| 规则 | 各规则触发次数、并发使用率 |
| 用量 | 每小时请求数、token 数趋势 |
| 系统 | goroutine 数、内存、GC |

## 7. 日志

### 7.1 结构化日志

```go
slog.Info("request completed",
    "request_id", reqID,
    "method", "POST",
    "path", "/v1/chat/completions",
    "status", 200,
    "duration_ms", 823,
    "channel_id", 1,
    "model", "gpt-4o",
    "upstream_model", "gpt-4o-2024-08-06",
    "attempts", 1,
    "end_reason", "done",
)
```

**必含字段**：`request_id`、`channel_id`、`attempts`、`end_reason`。

**禁止**：完整请求体/响应体、`Authorization`、`Cookie`、API Key、OIDC token。

### 7.2 日志级别

| 级别 | 使用场景 |
|---|---|
| `error` | 需要人工介入的故障（DB 不可用、panic） |
| `warn` | 异常但已自动恢复（重试成功、规则冷却触发） |
| `info` | 正常业务事件（请求完成、缓存重建） |
| `debug` | 排查用（上游响应摘要，必须脱敏） |

**生产环境**：`info`。`debug` 只在排查问题时临时开启。

### 7.3 日志采集

```
应用 → stdout（JSON）→ 容器日志 → 采集器（Loki/ELK）
```

**不要写文件**——容器环境下文件会丢，且不利于采集。

## 8. 备份与恢复

### 8.1 数据库备份

```bash
pg_dump -Fc -h host -U weirgate weirgate > /backup/weirgate-$(date +%Y%m%d).dump
find /backup -name "weirgate-*.dump" -mtime +30 -delete
```

**恢复**：

```bash
pg_restore -h host -U weirgate -d weirgate_restored -Fc /backup/weirgate-20261105.dump
```

**注意**：

- `usage_logs` 数据量大，可以排除（预聚合数据可保留，明细丢失可接受）
- `audit_logs` 必须备份（合规与追溯）
- `channels.api_key_enc` 依赖 `WEIRGATE_ENCRYPTION_KEY`，恢复时必须用同一个密钥

### 8.2 配置备份

`/etc/weirgate/env` 必须备份且**加密存储**，包含：

- `WEIRGATE_ENCRYPTION_KEY`
- `WEIRGATE_SESSION_SECRET`
- `WEIRGATE_OIDC_CLIENT_SECRET`

**密钥丢失的后果**：渠道 Key 无法解密、所有会话失效。

## 9. 升级流程

```
1. 备份数据库和环境变量文件
2. 取新版本镜像（`docker compose pull`）或二进制（下载 Release 附件并核对 SHA256SUMS.txt）
3. 检查迁移文件（新版本可能含 DDL）
4. 停旧版本（优雅关闭，30s）
5. 启动新版本（自动执行迁移）
6. 检查 /health
7. 验证一次真实请求 + 一次面板登录
```

生产环境建议把 `image:` 钉到具体版本（如 `fpstd/weirgate:1.2.3`）而不是 `latest`，升级就是改这一行再 `pull` + `up -d`，回滚同样是改回上一版；用 `latest` 时注意它只在正式版移动，`-rc` 版需要显式写标签。

**回滚**：

```
1. 停新版本
2. 恢复数据库备份（如果迁移改变了 schema）
3. 启动旧版本
```

**注意**：迁移的 `down` 脚本必须可靠。上线前在测试环境验证过回滚。

## 10. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 用 CGO 编译 | 依赖 glibc 版本，部署失败 | `CGO_ENABLED=0` |
| 前端产物没嵌入 | 面板 404 | `make build` 先构建前端；保留 `.gitkeep` 保证可编译 |
| 优雅关闭时没 flush 用量 | 丢数据 | 等活跃 handler 排空后再停 Recorder，flush 在 DB 关闭前 |
| `Shutdown` 超时返回就 cancel Recorder | 尾部 handler 的用量丢失 | `stopRecorderAfterHandlers` 有界宽限等 `activeRequests` 排空，到期 `srv.Close` 后再二次排空 |
| 用 `sync.WaitGroup` 计活跃请求 | 归零后再 Add 与 Wait 竞态 | 用显式计数器 `activeTracker`（mutex + idle 通道） |
| `stop_grace_period` 小于停机总时长 | 被 SIGKILL，丢失在途请求 | 容器 40s ≥ Shutdown 25s + 两段排空宽限各 5s |
| 健康检查太严格（Redis 故障就 503） | Redis 抖动导致全实例摘除 | Redis 故障返回 200 + degraded |
| 日志写文件 | 容器重启后丢失 | 写 stdout |
| 日志打印请求体/Authorization | 泄露用户数据/凭据 | 只打印摘要，统一脱敏 |
| 备份时没备份加密密钥 | 恢复后渠道 Key 无法解密 | 密钥单独加密备份 |
| 迁移 `down` 没验证 | 回滚失败 | 上线前测回滚 |
| `/metrics` 暴露公网 | 运行信息泄露 | 只监听内网/反向代理限制 |
| OIDC 回调地址与 PUBLIC_BASE_URL 不一致 | 登录失败 | 启动时校验 origin |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版：无前端、ADMIN_TOKEN） |
| 2026-11-05 | 收敛：Vue3 嵌入构建、compose 环境变量改为 OIDC、健康检查降级策略、规则/鉴权指标 |
| 2026-11-23 | PR #7 二轮评审修正：优雅关闭先等活跃 handler 排空（有界宽限 5s）再停用量 Recorder，避免尾部请求用量丢失 |
| 2026-11-24 | PR #7 三轮评审修正：活跃请求改用显式计数器 `activeTracker`；排空宽限到期后 `srv.Close` 强制断连并二次排空；`stop_grace_period` 提到 40s、`TimeoutStopSec` 提到 45 |
| 2026-11-25 | M6 选型：前端由 Vue3 改为 React 19 + shadcn/ui；嵌入路径修正为 `internal/webdist/assets/`（与代码一致）；未构建前端时返回占位页而非 404 |
| 2026-11-27 | M7 部署：落地根目录 `Dockerfile`/`.dockerignore`、`deploy/docker-compose.yml`、`deploy/docker-compose.dev.yml`、`deploy/.env.example`；文档片段与实现同步（迁移已 go:embed 无需 COPY、Go 钉 1.26.11、BUILDPLATFORM 交叉编译、存储直接映射宿主机目录 `deploy/data/`，gateway 数据目录需一次性 `chown 65532`） |
| 2026-11-27 | PR #13 评审修正：数据目录启动写探测（漏 chown 由静默丢兜底改为启动即 error）；`WEIRGATE_REDIS_DB` 实装（此前为死配置）；`deploy/.env.example` 移除合法全零密钥、改空值快速失败；澄清镜像内 chown 仅在无挂载时生效 |
| 2026-11-27 | PR #13 复审修正：新增 `weirgate_data_dir_writable` gauge（启动写探测置位，error 日志不再依赖人工翻日志）；§6.2 补「数据目录不可用」（Critical）与「用量批次落库失败」（Warning）两条告警；§2.2 补 `git clean -xdf` 会删生产数据的警告、修正备份口径为 `pg_dump`（运行中拷贝数据目录非崩溃一致） |
| 2026-11-27 | PR #13 容器实测修正：区分数据目录两种失败模式——「存在但不可写」（挂载属主错）改为 error + **禁用**兜底，不再回退 `./data`（distroless `WORKDIR=/home/nonroot`，回退会落到镜像可写层、重建即丢，且 `data_dir_writable` 会误报 1）；「压根建不出来」（非 root 本机）仍回退 `./data` 并打 warn。同步修正 §1.4/§2.2 的日志文本（原写的 `no usable data dir` 在 compose 形态下永不出现） |
| 2026-12-01 | 新增 `.github/workflows/release.yml`：推 tag 自动发 Release（5 平台二进制 + SHA256SUMS + compose 附件）并一次构建推 GHCR 与 Docker Hub；tag 仅允许 `vX.Y.Z` / `-beta.N` / `-rc.N`（N 0–9）。§2.2 与 README 的部署改为 `docker compose pull`，compose 去掉 `build:` 段改用 `fpstd/weirgate:${WEIRGATE_IMAGE_TAG:-latest}`（`.env.example` 的 `VERSION` 换为 `WEIRGATE_IMAGE_TAG`）；新增 §1.5 发版流程、§9 补钉版本与回滚口径 |
