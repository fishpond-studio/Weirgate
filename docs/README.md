# Weirgate 开发文档

Weirgate 是一个轻量 AI 网关：统一接收 **OpenAI / Anthropic 双协议**请求，跨协议转发到任意上游（OpenAI 兼容 / Claude / Gemini），提供可配置的渠道规则引擎、用量统计、IM 通知与 React 管理面板。

**技术栈**：Go 1.26.10+ / PostgreSQL 16+ / Redis 7+ / React 19（shadcn/ui）
**范围**：不含计费系统，不含集群部署，不含多数据库方言
**团队**：3–4 人，不设硬期限，按里程碑交付

> **基准说明**：本目录 01–14 章是唯一基准方案，采用「2026-11-04 会议版功能范围 + 工程设计版工程规范」。
> 会议原始记录已归档到 [archive/meeting-2026-11-04.md](archive/meeting-2026-11-04.md)，不再是并行方案。

---

## 阅读顺序

新成员按以下顺序阅读：

| # | 文档 | 内容 | 何时读 |
|---|---|---|---|
| 1 | [架构总览](01-architecture.md) | 分层结构、请求生命周期、模块边界 | 第一天 |
| 2 | [数据模型](03-data-model.md) | 表结构、索引、分区策略 | 第一天 |
| 3 | [API 契约](02-api-contract.md) | AI 协议接口、认证与管理接口 | 第一天 |
| 4 | [渠道调度](04-channel-scheduling.md) | 优先级/权重、缓存、规则引擎 | 第二周 |
| 5 | [协议适配](05-protocol-adaptors.md) | 适配器接口、canon、互转矩阵 | 第二周 |
| 6 | [流式处理](06-streaming.md) | SSE 转发、互转、结局分类 | 第三周 |
| 7 | [用量统计](07-usage-stats.md) | 异步写入、预聚合、聚合查询 | 第四周 |
| 8 | [通知推送](08-notifications.md) | Notifier 接口、告警场景 | 第五周 |
| 9 | [配置管理](09-configuration.md) | 环境变量、数据库配置、热更新 | 第二周 |
| 10 | [安全设计](10-security.md) | OIDC、会话、密钥存储、鉴权、限流 | 第二周 |
| 11 | [部署运维](11-deployment.md) | 构建、部署、优雅关闭、监控 | 第六周起 |
| 12 | [测试策略](12-testing.md) | 测试分层、黄金用例、CI | 全程 |
| 13 | [开发规范](13-coding-standards.md) | 代码风格、提交约定、评审要点 | 第一天 |
| 14 | [实施路线](14-roadmap.md) | M1–M7 里程碑、验收标准 | 第一天 |

## 背景资料

| 文档 | 内容 |
|---|---|
| [技术方案分析](lightweight-ai-gateway-design.md) | 从 new-api 提炼的设计思路、方案对比（历史存档） |
| [项目命名建议](project-naming.md) | 命名决策过程（已定名 Weirgate） |
| [2026-11-04 需求会议记录](archive/meeting-2026-11-04.md) | 会议决策原文（已归档，仅供追溯） |
| [2026-11-05 方案收敛决策](archive/decision-2026-11-05.md) | 为什么统一成现在这套文档、四项拍板与默认值 |
| [本地开发环境](dev-setup.md) | PostgreSQL/Redis 准备、环境变量、集成测试 |

## 文档维护约定

- 任何接口、表结构、配置项的变更**必须先改文档再改代码**
- 文档中的代码片段是**契约说明**，不是可直接复制的实现
- 每份文档末尾有"变更记录"，修改时追加一行
- 不再引入第二套并行方案；范围变化直接修订 01–14 并记录变更

## 快速导航（文档层面）

```
想了解整体       → 01-architecture.md
想写代码         → 13-coding-standards.md + 14-roadmap.md
想联调           → 02-api-contract.md
想加渠道         → 04-channel-scheduling.md + 05-protocol-adaptors.md
想做协议互转     → 05-protocol-adaptors.md + 06-streaming.md
想加监控指标     → 07-usage-stats.md + 11-deployment.md
想做管理面板     → 02-api-contract.md + 10-security.md
```