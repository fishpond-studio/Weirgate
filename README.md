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
| 入口协议 | OpenAI（`/v1/chat/completions`、`/v1/embeddings`）+ Anthropic（`/v1/messages`），含流式 |
| 上游类型 | OpenAI 兼容 / Claude / Gemini |
| 协议互转 | 完整互转：任意入口协议 → canon → 任意上游协议 |
| 用户体系 | OIDC/OAuth2 登录；user/admin 两级角色；用户自建 `sk-` token |
| 渠道模型 | 完全共享池：任何用户可添加渠道，用量记在调用者头上 |
| 渠道规则 | 六类可配置规则：时段 / 用量百分比 / 并发 / 上下文长度 / 冷却 / 拒绝 |
| 模型映射 | 对外模型名 → 上游实际模型名 |
| 管理面 | Vue3 管理面板 + REST API |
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

仓库目前只有文档，**尚无代码**。实施从 [docs/14-roadmap.md](docs/14-roadmap.md) 的 M1 开始。

## 本地环境要求

| 组件 | 版本 | 用途 |
|---|---|---|
| Go | **1.26.10+** | 编译网关；补丁版要求见 `govulncheck` |
| PostgreSQL | **16+** | 主存储；分区表等特性必须用真实 PG 验证 |
| Redis | **7+** | 限流、并发计数、冷却状态、会话 |
| Node.js | 20+ | 构建 Vue3 管理面板（M6 起） |
| Docker | 24+ | 本地一键起 PG/Redis 或整套 compose |

> 注意：本机若 Go 版本低于 1.26.10 或缺少 PostgreSQL，请先升级/安装后再跑验收命令。`go.mod` 的 `go` 指令是 1.26.10，Go 会自动切换工具链。

## 快速开始（M1 完成后可用）

```bash
make build          # 编译
make test           # 单元测试
make test-integration   # 需要真实 PostgreSQL/Redis
make run            # 启动网关
curl http://localhost:8080/health
```

## 文档维护约定

- 任何影响外部行为的变更（API 字段、表结构、配置项）**先改文档再改代码**
- 文档中的代码片段是**契约说明**，不是可直接复制的实现
- 每份文档末尾有"变更记录"，修改时追加一行