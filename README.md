# Weirgate

**Weirgate** — a lightweight AI gateway. Fishpond Studio.

> 名字来自"鱼梁"：在水中筑一道引导鱼群通过的通道，与 Fishpond 同一水域意象。仓库原名 `Liwai`，已改名 `Weirgate`。

## 基准方案

仓库现在只有**一套**设计文档：`docs/README.md` + `docs/01`–`14`。

2026-11-04 需求会议的决策记录已归档为历史资料：[docs/archive/meeting-2026-11-04.md](docs/archive/meeting-2026-11-04.md)，**不再是基准方案**。

统一后的方案是「**会议版的功能范围 + 工程设计版的工程规范**」：

| 维度 | 结论 |
|---|---|
| 团队 | 3–4 人 |
| 工期 | 不设硬期限，按里程碑交付 |
| 部署 | 单 Go 二进制 + 单台服务器 Docker（compose：gateway + PostgreSQL + Redis；前端构建后嵌入二进制） |
| 入口协议 | OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/embeddings`）+ Anthropic（`/v1/messages`），含流式 |
| 上游类型 | OpenAI 兼容 / Claude / Gemini |
| 协议互转 | 完整互转：任意入口协议 → canon → 任意上游协议 |
| 用户体系 | OIDC/OAuth2 登录；user/admin 两级角色；用户自建 `sk-` token |
| 渠道模型 | 完全共享池：渠道由 admin 统一管理（M6 起收紧，此前为 owner 自治），用量记在调用者头上 |
| 渠道规则 | 六类可配置规则：时段 / 用量百分比 / 并发 / 上下文长度 / 冷却 / 拒绝 |
| 模型映射 | 对外模型名 → 上游实际模型名 |
| 管理面 | React 管理面板（shadcn/ui）+ REST API |
| 用量 | 分区明细 + 每小时预聚合 + 仪表盘与明细查询 |
| 通知 | IM 推送（Telegram / 飞书 / 企微 / Slack） |

**明确不做**：计费 / 额度 / 余额、多副本集群、插件系统、多数据库方言兼容、本地注册与密码登录。

## 核心工程决策

- 分层：`cmd/` → `internal/httpapi` → `internal/relay` → `internal/channel|rules|usage|notify` → `internal/store`
- `protocol/` 是**独立 Go module**，只依赖 `uuid/lo/gjson/sjson`，不 import 主模块
- 上下文拆成三个对象：`RequestContext`（只读）/ `AttemptState`（每次重试重建）/ `UsageRecord`（只写一次）
- 适配器用**小接口组合**（`ChatAdaptor` + `EmbeddingAdaptor`），不用巨型接口
- 渠道缓存用 `atomic.Pointer` 整体替换，不用 `RWMutex`
- 配置热更新用快照原子替换，不逐条更新
- 只支持 PostgreSQL；不用 ORM、不用 Web 框架；`net/http` + `database/sql` + 手写 SQL
- 流式必须区分四种结局：`done` / `error` / `incomplete` / `client_gone`
- 已实现部分：`protocol`（canon + 六方向转换 + 流渲染）、`relay`（三上游适配器、同协议透传、流式结局分类、优先级降级重试、渠道自动禁用、出站代理）、`channel` 缓存与调度、`rules` 六类规则引擎、`usage` 异步落库/预聚合/分区/健康快照/缓存 Token 计量、`cryptox` 加密原语、`config` 快照热更新、限流（Redis + 本地降级）、OIDC 验签（`coreos/go-oidc`）、CSRF 双提交 Cookie、Prometheus 指标、管理 API（tokens/users/settings/audit-logs）、React 管理面板（`web/` 构建后嵌入 `internal/webdist/`）

## 文档

| 文档 | 内容 |
|---|---|
| [docs/README.md](docs/README.md) | 文档索引、范围、阅读顺序 |
| [docs/01-architecture.md](docs/01-architecture.md) | 分层、请求生命周期、模块边界 |
| [docs/02-api-contract.md](docs/02-api-contract.md) | AI 协议接口与管理接口契约 |
| [docs/03-data-model.md](docs/03-data-model.md) | 表结构、索引、分区 |
| [docs/04-channel-scheduling.md](docs/04-channel-scheduling.md) | 调度、缓存、规则引擎 |
| [docs/05-protocol-adaptors.md](docs/05-protocol-adaptors.md) | 适配器、canon、协议互转 |
| [docs/06-streaming.md](docs/06-streaming.md) | 流式互转与结局分类 |
| [docs/07-usage-stats.md](docs/07-usage-stats.md) | 异步写入、预聚合、查询 |
| [docs/08-notifications.md](docs/08-notifications.md) | IM 推送 |
| [docs/09-configuration.md](docs/09-configuration.md) | 环境变量、数据库配置、热更新 |
| [docs/10-security.md](docs/10-security.md) | OIDC、会话、密钥、限流、脱敏 |
| [docs/11-deployment.md](docs/11-deployment.md) | 构建、部署、监控、备份 |
| [docs/12-testing.md](docs/12-testing.md) | 测试分层、黄金用例、CI |
| [docs/13-coding-standards.md](docs/13-coding-standards.md) | 代码风格、提交、评审 |
| [docs/14-roadmap.md](docs/14-roadmap.md) | M1–M7 里程碑与验收 |

背景资料：

- [技术方案分析](docs/lightweight-ai-gateway-design.md) — 从 new-api 提炼的设计思路（历史存档）
- [项目命名建议](docs/project-naming.md) — 命名决策过程
- [2026-11-04 需求会议记录](docs/archive/meeting-2026-11-04.md) — 已归档
- [2026-11-05 方案收敛决策](docs/archive/decision-2026-11-05.md) — 基准选择与拍板项

## 当前状态

已完成 **M1（骨架）**、**M2（调度）**、**M3（协议互转与流式转发）**、**M4（六类规则引擎与状态上报）**、**M5（用量统计）** 与 **M6（React 管理面板）**，M7（通知、部署加固、压测）尚未开始。

| 里程碑 | 内容 | 状态 |
|---|---|---|
| M1 骨架 | 配置、迁移、OIDC 登录（含 JWKS 验签）、Token 鉴权、限流、`/metrics` | ✅ |
| M2 调度 | 渠道/规则 CRUD、abilities 同步、渠道缓存、加权调度、模型映射、审计 | ✅ |
| M3 互转 | canon 中间表示、OpenAI/Claude/Gemini 六方向转换、流式互转与结局分类 | ✅ |
| M4 规则引擎 | 六类规则判定（时段/拒绝/上下文/用量/并发/冷却）、租约释放、状态上报 | ✅ |
| M5 统计 | 用量异步落库与落盘恢复、分区管理、预聚合、规则用量快照、查询 API、渠道健康 | ✅ |
| M6 前端 | React 管理面板（shadcn/ui）、管理 API 补齐（tokens/users/settings/audit-logs）、渠道自动禁用、缓存 Token 计量、出站代理、数据看板与排行榜 | ✅ |
| M7 上线 | 通知、部署、监控 | ⬜ |

### 已实现的端点

```
GET  /health                    健康检查（PG 503 / Redis 降级 200）
GET  /metrics                   Prometheus 指标
GET  /                          React 管理面板（webdist 嵌入静态资源；未构建前端时为 API-only 模式）

POST /v1/chat/completions       OpenAI 对话接口（含流式、跨协议互转、同协议透传）
POST /v1/responses              OpenAI Responses 接口（含流式；无状态，经 canon 转发到任意上游）
POST /v1/embeddings             OpenAI 向量接口（支持 OpenAI / Gemini 上游）
POST /v1/messages               Anthropic Claude 对话接口（兼容 Bearer 与 x-api-key，含流式互转）
GET  /v1/models                 OpenAI 兼容的模型列表（Bearer token）

GET  /api/auth/login            OIDC 授权码登录入口
GET  /api/auth/callback         回调（PKCE + state/nonce + JWKS 验签）
POST /api/auth/logout           退出
GET  /api/auth/me               当前用户

GET  /api/channels              渠道列表（admin，含健康快照）
POST /api/channels              创建渠道（admin）
GET  /api/channels/{id}         渠道详情（admin）
PUT  /api/channels/{id}         更新渠道（admin）
DELETE /api/channels/{id}       软删除渠道（admin）
POST /api/channels/{id}/test    已存渠道连通性探测（admin，不计入用量与规则统计）
POST /api/channels/test         创建前瞬态测活（admin，不落库）
POST /api/channels/fetch-models 拉取上游模型列表（admin，建/改渠道时勾选）
GET  /api/models                对外模型列表（admin）

GET  /api/channels/{id}/rules   渠道规则列表（admin）
POST /api/channels/{id}/rules   新增规则（admin）
PUT  /api/rules/{id}            更新规则（admin）
DELETE /api/rules/{id}          删除规则（admin）

GET  /api/usage/summary         用量汇总（model/channel/user/entry_protocol/kind 分组）
GET  /api/usage/timeseries      用量时间序列（hour/day；已完成 bucket 读预聚合）
GET  /api/usage/logs            用量明细（request_id/model/channel/status 过滤 + 分页）
GET  /api/usage/totals          个人总量（近 24h / 历史总 Token 与总请求）
GET  /api/model-stats           可用模型统计（双角色：12h 成功率/延迟/吞吐）
GET  /api/usage/ranking         排行榜（今天/本周/本月/本年/自定义；模型榜 + 用户榜，用户榜管理员可关）
GET  /api/usage/analysis        数据看板（admin：时段统计、按 Token/按请求分流、用户消耗排行）

GET  /api/tokens                自己的 API token 列表（admin 可按 user_id 查他人）
POST /api/tokens                创建 token（明文只返回一次）
DELETE /api/tokens/{id}         删除 token

GET  /api/users                 用户列表（admin）
PUT  /api/users/{id}/role       修改角色（admin）
PUT  /api/users/{id}/status     启用/停用用户（admin）

GET  /api/settings              系统配置快照（admin）
PUT  /api/settings              更新系统配置（admin，保存后触发热更新）
GET  /api/audit-logs            审计日志（admin，过滤 + 分页）
```

用量查询类接口（summary/timeseries/logs/totals）对非 admin 强制过滤为本人数据。通知管理端点尚未实现，随 M7 落地。`/api/*` 的写操作均经 CSRF 校验：有 `Origin` 头时必须与公开地址一致，否则要求 `X-CSRF-Token` 头与 `weirgate_csrf` Cookie 双提交一致。

### 代码结构

```
cmd/weirgate/          main 入口与优雅关闭
cmd/devseed/           本地开发数据填充（创建用户、token、渠道）
internal/auth/         会话管理、token 校验、身份类型（OIDC 流程在 internal/httpapi）
internal/channel/      渠道模型、缓存、调度算法、持久化类型
internal/config/       环境变量 + settings 快照（热更新）
internal/cryptox/      AES-256-GCM、SHA-256 token
internal/httpapi/      路由、中间件（鉴权/CSRF/限流）、各 handler、OIDC、渠道探测
internal/metrics/      Prometheus 收集器
internal/relay/        请求编排、三类上游适配器（adaptor/）、同协议透传、流式转发与重试降级、自动禁用、出站代理
internal/rules/        六类渠道准入规则引擎（时段、拒绝、上下文、用量百分比、并发排队、冷却退避）
internal/store/        postgres / redisstore 原语
internal/usage/        用量异步写入、落盘恢复、预聚合、规则快照、分区管理、渠道健康
internal/webdist/      go:embed 前端构建产物（嵌入单二进制）
protocol/              独立 module：canon / convert（六方向互转与黄金用例）
migrations/            内嵌的 SQL 迁移
web/                   React 19 + Vite + shadcn/ui 管理面板（make web 构建，产物拷入 internal/webdist/assets/）
```

## 本地环境要求

| 组件 | 版本 | 用途 |
|---|---|---|
| Go | **1.26.10+** | 编译网关；补丁版要求见 `govulncheck` |
| PostgreSQL | **16+** | 主存储；分区表等特性必须用真实 PG 验证 |
| Redis | **7+** | 限流、并发计数、冷却状态、会话 |
| Node.js | 20+ | 构建 React 管理面板（`make web` 需要） |
| Docker | 24+ | 本地一键起 PG/Redis 或整套 compose |

> 注意：本机若 Go 版本低于 1.26.10 或缺少 PostgreSQL，请先升级/安装后再跑验收命令。`go.mod` 的 `go` 指令是 1.26.10，Go 会自动切换工具链。

## 快速开始

```bash
cp .env.local.example .env.local   # 填写数据库、Redis、OIDC 配置
set -a && . ./.env.local && set +a

make web                # 构建管理面板并嵌入（需要 Node.js 20+；仅跑后端可跳过）
make build              # 编译（把已嵌入的前端产物打进单二进制）
make test               # 单元测试
make test-integration   # 集成测试，需要真实 PostgreSQL/Redis
make run                # 启动网关

curl http://localhost:8080/health
```

首次启动会自动执行迁移；启动后访问 `http://localhost:8080/` 即管理面板（未执行 `make web` 时以 API-only 模式运行）。完整的本地环境准备见 [docs/dev-setup.md](docs/dev-setup.md)。

> 本地 `-race` 需要 CGO 与 C 编译器（Windows 上装 MinGW-w64）。没有时跑 `make test`，CI 在 Linux 上始终跑 `-race`。

## Docker 部署

```bash
# 本地开发：只起 PostgreSQL + Redis（凭据与 .env.local.example 一致），网关仍跑在宿主机
docker compose -f deploy/docker-compose.dev.yml up -d

# 整套部署：gateway + PostgreSQL + Redis（单机生产形态）
cd deploy
cp .env.example .env        # 填写 PUBLIC_BASE_URL、数据库密码、密钥与 OIDC 配置
mkdir -p data/weirgate && sudo chown 65532:65532 data/weirgate   # 一次性初始化（网关以 nonroot 运行）
docker compose pull && docker compose up -d
curl http://127.0.0.1:8080/health
```

数据直接落在宿主机 `deploy/data/`（开发栈为 `deploy/data-dev/`），不使用 docker volumes。

镜像为多阶段构建：React 面板 → 嵌入 Go 二进制（迁移同样内嵌）→ distroless nonroot 运行时；端口只绑 `127.0.0.1`，由 nginx/Caddy 做 TLS 终止。构建、备份、升级细节见 [docs/11-deployment.md](docs/11-deployment.md)。

## 文档维护约定

- 任何影响外部行为的变更（API 字段、表结构、配置项）**先改文档再改代码**
- 文档中的代码片段是**契约说明**，不是可直接复制的实现
- 每份文档末尾有"变更记录"，修改时追加一行
