# Weirgate 开发文档

Weirgate 是一个轻量 AI 网关，支持 OpenAI 兼容协议与 Anthropic Claude 协议，提供渠道调度、用量统计与 IM Bot 推送。

**技术栈**：Go 1.25+ / PostgreSQL 16+ / Redis 7+
**范围**：不含计费系统，不含集群部署
**团队规模**：5 人

> **注意**：仓库中另有一份 [Plan.md](Plan.md)（会议决策版），基于不同的需求假设（1–2 人团队、含 Vue3 前端、OIDC 登录、跨协议互转、规则引擎）。
> **本目录下的 14 份文档是"工程设计版"，尚未与 Plan.md 合并。** 团队需先确定基准方案。

---

## 阅读顺序

新成员按以下顺序阅读：

| # | 文档 | 内容 | 何时读 |
|---|---|---|---|
| 1 | [架构总览](01-architecture.md) | 分层结构、请求生命周期、模块边界 | 第一天 |
| 2 | [数据模型](03-data-model.md) | 表结构、索引、分区策略 | 第一天 |
| 3 | [API 契约](02-api-contract.md) | 对客户端暴露的接口与错误格式 | 第一天 |
| 4 | [渠道调度](04-channel-scheduling.md) | 优先级/权重算法、缓存策略 | 第二周 |
| 5 | [协议适配](05-protocol-adaptors.md) | 适配器接口、转换规则 | 第二周 |
| 6 | [流式处理](06-streaming.md) | SSE 转发、结局分类 | 第三周 |
| 7 | [用量统计](07-usage-stats.md) | 异步写入、聚合查询、预聚合 | 第四周 |
| 8 | [通知推送](08-notifications.md) | Notifier 接口、告警场景 | 第五周 |
| 9 | [配置管理](09-configuration.md) | 配置项、热更新机制 | 第二周 |
| 10 | [安全设计](10-security.md) | 密钥存储、鉴权、限流 | 第二周 |
| 11 | [部署运维](11-deployment.md) | 构建、部署、优雅关闭、监控 | 第六周 |
| 12 | [测试策略](12-testing.md) | 测试分层、必备用例 | 全程 |
| 13 | [开发规范](13-coding-standards.md) | 代码风格、提交约定、评审要点 | 第一天 |
| 14 | [实施路线](14-roadmap.md) | 周计划、里程碑、验收标准 | 第一天 |

## 背景资料

| 文档 | 内容 |
|---|---|
| [技术方案分析](lightweight-ai-gateway-design.md) | 从 new-api 提炼的设计思路、方案对比（历史存档） |
| [项目命名建议](project-naming.md) | 命名决策过程（已定名 Weirgate） |

## 文档维护约定

- 任何接口、表结构、配置项的变更**必须先改文档再改代码**
- 文档中的代码片段是**契约说明**，不是可直接复制的实现
- 每份文档末尾有"变更记录"，修改时追加一行

## 快速开始（文档层面）

```
想了解整体       → 01-architecture.md
想写代码         → 13-coding-standards.md + 14-roadmap.md
想联调           → 02-api-contract.md
想加渠道         → 04-channel-scheduling.md + 05-protocol-adaptors.md
想加监控指标     → 07-usage-stats.md + 11-deployment.md
```
