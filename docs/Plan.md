# Liwai — 轻量 AI 网关项目规划

> 基于 [lightweight-ai-gateway-design.md](./lightweight-ai-gateway-design.md) 的分析结论，结合 2026-11-04 需求确认会议的决策整理。
> 团队：1–2 人，不赶时间。技术栈：Golang + PostgreSQL + Redis，Vue3。

---

## 一、项目定位

单机部署的轻量 AI 网关：统一接收 **OpenAI / Anthropic 双协议**请求，跨协议转发到任意上游（OpenAI / Claude / Gemini），提供**用户可配置的渠道熔断规则**与**用量统计**。

**明确不做**（与 new-api 的核心差异）：

- 不做计费 / 额度 / 余额（只做用量统计）
- 不做多副本 / 集群（单台服务器 Docker）
- 不做独立用户注册体系（OIDC/OAuth2.0 托管身份）
- 不做插件系统、任务型 API、Realtime/WS
- 不做多数据库方言兼容

## 二、已确认的关键决策

| 决策项 | 结论 |
|---|---|
| 部署形态 | 单 Go 二进制 + 单台服务器 Docker（compose：gateway + 前端 + PG + Redis） |
| 入口协议 | OpenAI（`/v1/chat/completions`、`/v1/embeddings`）+ Anthropic（`/v1/messages`），含流式 |
| 协议互转 | **完整互转**：任意入口协议 → 任意上游协议（OpenAI/Claude/Gemini） |
| 上游类型 | OpenAI 兼容 / Claude / Gemini 三类渠道适配器 |
| 计费 | 无。仅统计 用户×渠道×模型 维度的用量 |
| 用户体系 | 无注册。OIDC/OAuth2.0 登录（自建 IdP 与公共 OAuth 都要支持），token 由用户自行创建管理 |
| 角色 | 内置一个主 admin（系统初始化）；admin 可在面板添加其他 admin；admin/user 两级鉴权 |
| 渠道模型 | **完全共享池**：任何用户添加的渠道进入共享池供所有人使用，用量记在调用者头上 |
| 渠道管理 | user 可添加渠道、修改渠道规则；仅系统级配置限 admin |
| 熔断规则 | 按渠道配置，用户可自定义：分时段规则 / 用量百分比规则 / 并发上限 / 上下文长度上限 / 请求冷却池 / 暂时返回错误 |
| 模型映射 | 需要：对用户暴露的模型名 A → 实际转发模型名 B |
| 管理面 | 独立 Vue3 前端项目；仪表盘图表（聚合用量，可按时间筛选）+ 请求明细查询（request_id / 错误 / 延迟） |
| 用户 token 规则 | 不做（明确排除） |

## 三、系统架构

```
┌────────────────────────────────────────────────────────┐
│  Vue3 管理前端（独立项目，构建后由 gateway 静态托管）    │
└────────────────────────┬───────────────────────────────┘
                         ↓ /api/admin
┌────────────────────────────────────────────────────────┐
│  单 Go 二进制                                           │
│  ┌──────────┐  ┌──────────┐  ┌──────────────────────┐  │
│  │ 入口协议 │→ │ 调度器   │→ │ 协议转换（独立模块）  │  │
│  │ OpenAI   │  │ 共享池   │  │ OpenAI⇄Claude⇄Gemini │  │
│  │ Anthropic│  │ 熔断过滤 │  └──────────────────────┘  │
│  └──────────┘  └──────────┘                            │
│  ┌──────────────────────┐  ┌────────────────────────┐  │
│  │ 规则引擎             │  │ 用量统计（异步落库）   │  │
│  │ 时段/用量%/并发/冷却 │  └────────────────────────┘  │
│  └──────────────────────┘                               │
└──────────────┬─────────────────────┬────────────────────┘
               ↓                     ↓
        ┌────────────┐        ┌────────────┐
        │ PostgreSQL │        │   Redis    │
        │ 配置/日志  │        │ 并发计数/  │
        │ (真相源)   │        │ 冷却/限流  │
        └────────────┘        └────────────┘
```

要点：

- **无计费简化**：没有预扣/结算/退款链路，请求路径大幅缩短；Redis 只承担并发计数、冷却池、时段限流，不再是额度真相源，挂了可降级为放行 + 记日志。
- **协议转换独立 Go module**（借鉴 new-api 的 relaykit）：`openai⇄canon⇄claude/gemini`，以内部规范格式（canon）为中转，可独立测试。适配器用小接口组合（`ChatAdaptor` / `EmbeddingAdaptor`），不用 new-api 的 14 方法巨型接口。
- **上下文对象拆分**：`RequestContext`（不可变输入）+ `AttemptState`（每次重试），避免 new-api 的 RelayInfo 上帝对象。
- **渠道缓存**：进程内全量缓存 + 周期重建（30s），单机场景足够；熔断状态用 Redis 存（重启不丢）+ 进程内热缓存。

## 四、数据模型（最小集）

```sql
-- 用户（OIDC 登录后创建/关联）
CREATE TABLE users (
  id           BIGSERIAL PRIMARY KEY,
  oidc_issuer  TEXT NOT NULL,
  oidc_subject TEXT NOT NULL,
  name         TEXT NOT NULL,
  role         SMALLINT NOT NULL DEFAULT 0,   -- 0 user / 1 admin
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (oidc_issuer, oidc_subject)
);

-- 主 admin 标记（系统初始化时指定，不可在面板中删除）
-- 通过环境变量/配置指定首个登录用户，或 bootstrap token

-- 访问令牌（用户自行创建，只存哈希）
CREATE TABLE tokens (
  id         BIGSERIAL PRIMARY KEY,
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key_hash   TEXT NOT NULL UNIQUE,
  name       TEXT,
  status     SMALLINT NOT NULL DEFAULT 1,
  expires_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 渠道（共享池，记录添加者）
CREATE TABLE channels (
  id           BIGSERIAL PRIMARY KEY,
  owner_id     BIGINT NOT NULL REFERENCES users(id),   -- 添加者（用量统计/管理用）
  name         TEXT NOT NULL,
  type         TEXT NOT NULL,        -- openai / claude / gemini
  base_url     TEXT NOT NULL,
  api_key_enc  BYTEA NOT NULL,       -- AES-GCM 加密存储，密钥来自环境变量
  models       TEXT[] NOT NULL,      -- 对外暴露的模型名（映射前）
  model_mapping JSONB NOT NULL DEFAULT '{}',  -- {"对外名": "上游实际名"}
  priority     BIGINT NOT NULL DEFAULT 0,
  weight       INT NOT NULL DEFAULT 0,
  status       SMALLINT NOT NULL DEFAULT 1,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 能力矩阵（调度依据；无用户分组，简化 new-api 的三元组为二元组）
CREATE TABLE abilities (
  model      TEXT NOT NULL,          -- 对外模型名
  channel_id BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  enabled    BOOLEAN NOT NULL DEFAULT true,
  priority   BIGINT NOT NULL DEFAULT 0,
  weight     INT NOT NULL DEFAULT 0,
  PRIMARY KEY (model, channel_id)
);
CREATE INDEX ON abilities (model, priority DESC);

-- 熔断/限流规则（按渠道，用户可配置）
CREATE TABLE channel_rules (
  id         BIGSERIAL PRIMARY KEY,
  channel_id BIGINT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  rule_type  TEXT NOT NULL,
  -- time_window（分时段启停）/ usage_percent（周期用量百分比熔断）
  -- concurrency（并发上限）/ context_limit（上下文 token 上限）
  -- cooldown（失败后冷却 N 分钟）/ reject（暂时直接返回错误）
  config     JSONB NOT NULL,
  enabled    BOOLEAN NOT NULL DEFAULT true,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 用量日志（异步写入，按时间分区）
CREATE TABLE usage_logs (
  id                BIGSERIAL,
  request_id        TEXT NOT NULL,
  user_id           BIGINT NOT NULL,
  token_id          BIGINT,
  channel_id        BIGINT NOT NULL,
  model             TEXT NOT NULL,        -- 对外模型名
  upstream_model    TEXT,                 -- 映射后实际模型名
  entry_protocol    TEXT NOT NULL,        -- openai / anthropic
  kind              TEXT NOT NULL,        -- chat / embeddings
  prompt_tokens     INT NOT NULL DEFAULT 0,
  completion_tokens INT NOT NULL DEFAULT 0,
  status_code       INT,
  error_code        TEXT,
  latency_ms        INT,
  retry_count       INT NOT NULL DEFAULT 0,
  stream            BOOLEAN NOT NULL DEFAULT false,
  end_reason        TEXT,                 -- done / error / client_gone / incomplete
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
) PARTITION BY RANGE (created_at);
-- 每月一个分区，老分区 DROP；仪表盘聚合直接查最近 N 个分区
```

对照设计文档方案 A 的调整：去掉 `quota`/`used_quota`、`group_name`；`channels` 增加 `owner_id`、`model_mapping`；新增 `channel_rules`；`usage_logs` 增加协议、结局分类字段（为熔断规则提供统计输入）。

## 五、核心流程

### 5.1 请求主链路（以 OpenAI 入口为例）

```
1. TokenAuth          sk-xxx → tokens 表哈希查找 → user + 角色
2. ParseRequest       解析 + 校验（含上下文长度预估，供 context_limit 规则）
3. SelectChannel      查 abilities（进程内缓存）→ 按优先级分档 → 同档加权随机
                      → 逐候选过规则引擎过滤（熔断/冷却中的渠道跳过）
4. Convert            入口协议 → canon → 上游协议（含 model_mapping 改名）
5. Forward            转发；流式响应边转发边解析 usage
6. Record             异步写 usage_logs；规则引擎上报本次结果（成功/失败/耗时）
7. Retry              失败且可重试（非 4xx 参数错）→ 降档优先级重试
```

### 5.2 规则引擎（本项目最核心的自研部分）

每渠道挂多条规则，请求前做**准入过滤**，请求后做**状态上报**：

| 规则类型 | 触发判定 | 执行动作 |
|---|---|---|
| `time_window` | 当前时间落在配置时段内 | 跳过该渠道（如"凌晨 0-6 点停用"） |
| `usage_percent` | 周期内该渠道用量达到基准的 X% | 熔断至周期结束（基准 = 总量或配额值，周期 = 日/周/自定义） |
| `concurrency` | 活跃并发数 ≥ 上限 | 排队等待（带超时）或直接拒绝，可配置 |
| `context_limit` | 预估 tokens（prompt + max_tokens）超上限 | 返回 400，不转发 |
| `cooldown` | 滑动窗口内失败率/连续失败数超阈值 | 冷却 N 分钟，期间跳过；冷却结束自动恢复 |
| `reject` | 手动触发或条件触发 | 直接返回上游格式的错误（可指定状态码），用于"暂时返回报错" |

实现要点：

- 并发计数用 Redis `INCR/DECR` + 请求结束兜底回收（TTL 防泄漏）
- 时段/用量百分比规则随渠道缓存一起加载，进程内判定（无并发安全问题），每 30s 随缓存重建刷新
- `usage_percent` 的用量基数来自 usage_logs 的聚合查询，随缓存周期刷新（分钟级精度足够，不做实时）
- cooldown 状态写 Redis（跨重启存活），判定在进程内
- 规则变更由管理 API 触发缓存局部刷新（单机，直接失效本进程即可）

### 5.3 协议互转矩阵

| 入口 \ 上游 | OpenAI 兼容 | Claude | Gemini |
|---|---|---|---|
| OpenAI | 透传（最小改动） | canon 转换 | canon 转换 |
| Anthropic | canon 转换 | 透传 | canon 转换 |

- 中间表示 canon 覆盖：messages（含 system 提取/合并）、tools/tool_calls、多模态 content parts、stream 事件序列、usage 字段
- 流式互转是难点：OpenAI 的增量 delta 与 Anthropic 的事件模型（message_start / content_block_delta / message_delta）需双向映射；Gemini 的 SSE 格式第三套
- 每个转换方向都要有**黄金用例测试**（固定输入 → 固定输出快照），这是回归安全网

### 5.4 认证流程

- **面板登录**：OIDC Authorization Code Flow（自建 IdP 与 GitHub/Google 等公共 OAuth 统一抽象为 issuer+subject）
- **API 调用**：用户在面板创建 `sk-xxx` token（原文只显示一次），网关只存 SHA-256
- **主 admin**：环境变量指定初始 admin（如 `BOOTSTRAP_ADMIN_EMAIL`），首次 OIDC 登录匹配即授 admin；其他 admin 由面板添加
- 权限边界：系统级配置（OIDC 配置、全局参数、admin 管理）仅 admin；渠道/规则/自己的 token 全部用户可用

## 六、里程碑（不赶时间，按依赖顺序推进）

| 阶段 | 内容 | 验收标准 |
|---|---|---|
| **M1 骨架** | 项目结构、配置加载、PG 迁移、OIDC 登录 + token 鉴权 | 能登录面板占位页、创建 token、curl 调通鉴权中间件 |
| **M2 调度** | channels/abilities 数据模型 + 进程内缓存 + 优先级/加权随机 + 模型映射；渠道 CRUD API | 假上游（httptest）下调度行为符合预期（含降档重试） |
| **M3 互转** | 协议转换独立 module：OpenAI⇄canon⇄Claude/Gemini，chat + embeddings，含流式 | 黄金用例全绿；真实上游 3 家各跑通流式对话 |
| **M4 规则引擎** | 六类规则 + 状态上报 + cooldown 持久化 | 并发压测下不超并发上限；熔断/恢复行为正确 |
| **M5 统计** | usage_logs 分区表 + 异步落库 + 聚合查询 API + admin API 补全 | 明细与仪表盘数据源 API 可用；分区创建/清理自动化 |
| **M6 前端** | Vue3 管理面板：登录、渠道管理、规则编辑、token 管理、仪表盘、明细查询 | 全功能走面板可完成 |
| **M7 上线** | Dockerfile + docker-compose（PG/Redis/gateway/前端）、密钥加密、日志与监控四指标、备份脚本 | compose 一键起，生产可用 |

依赖关系：M1→M2→M3 是主线；M4 依赖 M2；M5 依赖 M3；M6 可与 M4/M5 并行（前端先行对接假数据）。M1+M2 完成即可内测"仅 OpenAI 透传"。

## 七、风险与待确认项

**风险**

1. **流式互转的正确性**是最大工作量所在——三套协议的事件模型差异大，必须靠黄金用例测试兜底，预算给足。
2. **完全共享池的规则影响面**：任何用户改了渠道规则会影响所有人，规则变更需要**操作日志**（谁在何时改了什么），否则无法追溯。
3. **usage_percent 的"基准"定义**（渠道总量？模型总量？自定义值？）直接影响规则语义，M4 开工前需定稿。
4. Redis 挂掉时并发计数失效——降级策略：放行 + 日志告警（无计费，可接受超发）。

**待确认（不阻塞 M1–M3）**

- [ ] 渠道规则修改权限：只有渠道 owner 能改，还是任何 user 都能改任何渠道的规则？（共享池语义下建议 owner + admin）
- [ ] `usage_percent` 的基准与周期定义
- [ ] usage_logs 明细保留时长（建议 90 天，聚合数据永久保留）
- [ ] 前端是否需要响应渠道健康状态实时刷新（轮询 vs SSE）

## 八、与设计文档的偏离记录

| 设计文档方案 A | 本项目 | 原因 |
|---|---|---|
| 计费三段式 + Redis Lua 额度扣减 | 全部移除 | 无计费需求 |
| 用户分组 group × 优先级 × 权重三层调度 | 二元组 (model, channel) 调度 | 无分组语义 |
| 仅 REST API 无前端 | 独立 Vue3 前端 | 需求确认结果 |
| 渠道 admin 创建 | 用户共享池 + owner 记录 | 需求确认结果 |
| 管理面无熔断配置 | 规则引擎为核心功能 | 需求确认结果 |

保留的设计文档核心结论：预扣计费之外的所有"值得抄"项——进程内渠道缓存、小接口适配器、协议转换独立 module、`skipRetry` 显式可重试性、流式结局分类（含 `client_gone`）、错误码枚举双层结构、密钥加密存储、配置快照原子替换。
