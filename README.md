<div align="center">

<img src="assets/logo.svg" alt="Weirgate" width="560" />

**轻量 AI 网关** · 单 Go 二进制 · OpenAI / Anthropic / Gemini 协议互转 · React 管理面板

*Fishpond Studio*

</div>

---

Weirgate 把多个上游模型服务收成一个入口。对外同时说 OpenAI 和 Anthropic 两套协议,对内可以接任意类型的上游——**用 Claude Code 调一个只有 OpenAI 兼容渠道的模型,或者用 OpenAI SDK 调 Claude,都能直接跑通**,因为所有转换都经过一层统一的中间表示(canon)。

一个二进制里包含网关、迁移和管理面板:没有独立前端服务,没有 ORM,没有 Web 框架,只支持 PostgreSQL。按单实例场景设计,部署在一台服务器上即可,容量数字尚未压测验证。

名字来自"鱼梁"——在水中筑一道引导鱼群通过的通道。

---

## 它解决什么

| | |
|---|---|
| **协议不匹配** | 客户端只会一种协议、上游只有另一种。入口协议与上游类型完全解耦,任意组合互转,含流式 |
| **渠道故障** | 加权调度 + 优先级降级重试 + 渠道自动禁用(超时/状态码/错误关键字连续命中即停用,人工恢复);密钥池内失效密钥单独摘除,可选冷却后自动归队 |
| **成本不可见** | 每次调用的 Token 用量落库,按模型/渠道/用户/入口协议分组,含缓存读写分账、热力图、排行榜、数据看板 |
| **用量管控** | 六类渠道规则:时段窗口、用量百分比、并发排队、上下文长度、冷却退避、直接拒绝 |
| **密钥管理** | 一个渠道可挂多个上游密钥组成密钥池,按轮询/加权/随机/最少并发调度;密钥用 AES-256-GCM 加密存库;用户 token 只存哈希;管理端点全量 CSRF 校验 |
| **上游余额** | 渠道额度查询(OpenRouter / DeepSeek / Moonshot / new-api / sub2api / 自定义脚本),给管理员看上游账户还剩多少 |

**明确不做**:面向用户的计费/余额/账单(渠道额度只是只读展示上游账户余量)、多副本集群、插件系统、多数据库方言、本地注册与密码登录。

---

## 快速开始

### 方式一:Docker Compose(推荐)

需要 Docker 24+。生产形态为 gateway + PostgreSQL 16 + Redis 7；本地开发可只在容器中运行 PG + Redis。

本地开发时从仓库根目录启动依赖：

```bash
docker compose -f deploy/docker-compose.dev.yml up -d
```

生产部署：

```bash
git clone https://github.com/fishpond-studio/Weirgate.git
cd Weirgate/deploy
cp .env.example .env          # 必填:PUBLIC_BASE_URL / PG_PASSWORD / ENCRYPTION_KEY
                              #       SESSION_SECRET / OIDC_* / BOOTSTRAP_ADMIN_EMAIL
openssl rand -hex 32          # 用来生成上面两个密钥
mkdir -p data/weirgate && sudo chown 65532:65532 data/weirgate
docker compose pull && docker compose up -d
curl http://127.0.0.1:8080/health
```

打开 `https://<你的域名>/` 用 OIDC 登录即可。网关以 distroless nonroot(uid 65532)运行,**只绑 `127.0.0.1`**,TLS 由前置 nginx/Caddy 终止;数据直接落在宿主机 `deploy/data/`,不使用 docker volumes。

> ⚠️ 预构建镜像(`fpstd/weirgate`)要等第一个 release tag 打出来才存在。在那之前请改用源码构建:`docker compose up -d --build`(需再加回 `build: { context: .. }` 段,见 [deploy/docker-compose.yml](deploy/docker-compose.yml) 顶部注释)。

### 方式二:源码构建

```bash
make web      # 构建 React 面板,产物拷入 internal/webdist/assets/
make build    # 编译单二进制 → bin/weirgate
make test     # 单元测试
./bin/weirgate
```

未执行 `make web` 时二进制也能编译运行,只是面板为占位页(API-only 模式)。

### 跑起来之后

1. 用 `BOOTSTRAP_ADMIN_EMAIL` 对应的账号登录,该用户会被提升为 admin
2. **渠道**页添加上游(选类型、填 Base URL 与上游密钥、勾选模型)→ 可用「测活」和「拉取上游模型」按钮验证;同一上游的多个账号密钥可加进同一渠道组成密钥池
3. **模型映射**把对外模型名映射到上游实际模型名
4. **Token** 页创建一个 `sk-` 密钥(明文只显示一次)
5. 把 SDK 指向网关:

```python
from openai import OpenAI
client = OpenAI(base_url="https://<你的域名>/v1", api_key="sk-...")
client.chat.completions.create(model="gpt-4o", messages=[{"role": "user", "content": "hi"}])
```

```python
# 同一个模型、同一个渠道,换成 Anthropic 客户端也一样能用
from anthropic import Anthropic
client = Anthropic(base_url="https://<你的域名>", api_key="sk-...")
client.messages.create(model="gpt-4o", max_tokens=64, messages=[{"role": "user", "content": "hi"}])
```

---

## 协议支持

**对外入口**

| 端点 | 协议 | 说明 |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI | 含流式;同协议走透传保留厂商扩展字段 |
| `POST /v1/responses` | OpenAI Responses | 含流式;网关无状态,`previous_response_id` 等留存特性返回 400 |
| `POST /v1/embeddings` | OpenAI | 支持 OpenAI / Gemini 上游(Claude 无此能力) |
| `POST /v1/messages` | Anthropic | 兼容官方 SDK 的 `x-api-key` 与 `Bearer` 两种鉴权 |
| `GET /v1/models` | OpenAI | 可用模型列表,不暴露渠道与上游真实模型名 |
| `GET /health` `GET /metrics` | — | 健康检查(PG 故障 503,Redis 故障降级 200)/ Prometheus 指标 |

**对内上游**:OpenAI 兼容 / Anthropic Claude / Google Gemini

任意入口协议 → canon → 任意上游类型,六个方向互转都已实现并有黄金用例覆盖。流式统一分类四种结局:`done` / `error` / `incomplete` / `client_gone`,断流不会污染下游的重试与统计决策。

完整字段、错误信封、流式事件映射见 **[API.md](API.md)**。

---

## 管理面板

React 19 + Vite + shadcn/ui,构建后 `go:embed` 进二进制。浅色 / 深色 / 跟随系统三档主题。

- **渠道**:CRUD、优先级与权重、模型映射、连通性测活、上游模型拉取、额度配置与快照、自动禁用开关、出站代理
- **规则**:六类准入规则按渠道配置,实时生效
- **用量**:仪表盘、时间序列、明细查询、每日热力图(全站汇总或按用户)、排行榜
- **模型**:可用模型状态(近 12h 成功率/延迟/吞吐)
- **Token**:用户自助创建/删除,管理员可代查他人
- **用户与设置**:角色管理、系统配置热更新、审计日志

非 admin 的所有用量查询接口强制过滤为本人数据;渠道与系统管理为 admin 专属。

### 前端测试

面板用 vitest 跑测试,`web/` 下 `npm test`:

- **纯函数测试**(默认 `node` 环境):直接 import 被测模块,无 DOM 开销。
- **组件渲染测试**:文件首行加 `// @vitest-environment jsdom`,用 `@testing-library/react` 渲染真实组件,断言用户可见的输出(输入框值、文案、禁用态)。需要 jsdom 缺失的浏览器 API 时在 [web/src/test/setup.ts](web/src/test/setup.ts) 里补桩,不要在每个测试文件里重复。

渲染断言优先写成**行为断言**(渲染后读值/交互),而不是读源码做正则匹配——源码正则拦不住「值对了但渲染错了」,只作为没有渲染环境时的兜底。`vitest` 配置了 `passWithNoTests: false`:测试文件被改名或移走后 CI 会红,而不是静默通过。

---

## 配置

全部配置走 `WEIRGATE_` 前缀环境变量,启动时读取一次;数据库内的运行时设置(色阶阈值、最早可见月份等)支持热更新。

| 变量 | 必填 | 说明 |
|---|---|---|
| `WEIRGATE_HTTP_ADDR` | | 监听地址,默认 `:8080` |
| `WEIRGATE_PUBLIC_BASE_URL` | ✅ | 对外可访问地址,用于 OIDC 回调与 CSRF 校验 |
| `WEIRGATE_DB_DSN` | ✅ | PostgreSQL 连接串 |
| `WEIRGATE_ENCRYPTION_KEY` | ✅ | 32 字节 hex,加密渠道 Key 与额度 Key |
| `WEIRGATE_SESSION_SECRET` | ✅ | 32 字节 hex,会话签名 |
| `WEIRGATE_OIDC_ISSUER_URL` / `_CLIENT_ID` / `_CLIENT_SECRET` | ✅ | OIDC 提供方 |
| `WEIRGATE_BOOTSTRAP_ADMIN_EMAIL` | ✅ | 首个管理员邮箱 |
| `WEIRGATE_REDIS_ADDR` / `_PASSWORD` / `_DB` | | 限流、并发计数、冷却、会话 |
| `WEIRGATE_TRUST_PROXY` | | 反向代理后方可信 `X-Forwarded-*`。**只支持一层可信代理**:取自 `X-Forwarded-For` 最右条目(由直连本机的那一跳代理追加),更左侧条目视为调用方可控、不采信。多层代理(如 CDN → nginx → 网关)下记录的会是内层代理地址,而非最终客户端。malformed 值回落到 `RemoteAddr` |
| `WEIRGATE_METRICS_TOKEN` | | 设置后 `/metrics` 需 `Authorization: Bearer <token>`;留空则不校验(compose 默认绑 127.0.0.1) |
| `WEIRGATE_ENCRYPTION_KEY_PREVIOUS` | | 密钥轮换期间保留的旧密钥(逗号分隔 32 字节 hex,仅解密用);详见「运维」 |
| `WEIRGATE_DB_MAX_OPEN_CONNS` / `_MAX_IDLE_CONNS` | | PostgreSQL 连接池上限,默认 25 / 10 |
| `WEIRGATE_DATA_DIR` | | 用量落盘兜底目录,默认 `/var/lib/weirgate` |
| `WEIRGATE_LOG_LEVEL` / `_LOG_FORMAT` | | 日志;格式 `json` 或 `text` |

完整清单与热更新语义见 [deploy/.env.example](deploy/.env.example) 与 [.env.local.example](.env.local.example)。

**安全要点**:渠道密钥与自定义额度 Key 在库内均为密文,API 响应永不返回明文(密钥池只回末 4 位 `hint` 供区分,额度凭据只回 `*_configured` 布尔);用户 token 存哈希;日志与审计不出现 `sk-`、`Bearer`、会话 Cookie;上游 5xx 一律回脱敏文案,不外泄原始响应体。

---

## 代码结构

```
cmd/weirgate/          入口、优雅关闭(-health-check 供容器探针使用)
cmd/devseed/           本地开发数据填充
internal/httpapi/      路由与中间件(鉴权 / CSRF / 限流)、各 handler、OIDC
internal/relay/        请求编排、三上游适配器、同协议透传、流式转发、重试降级、自动禁用、出站代理
internal/channel/      渠道模型、atomic.Pointer 缓存、加权调度
internal/rules/        六类准入规则引擎与租约
internal/usage/        异步落库、落盘恢复、每小时预聚合、分区管理、健康快照
internal/channelquota/ 上游额度探测与自定义脚本(Goja 沙箱执行)
internal/auth/         会话与 token 校验
internal/config/       环境变量 + 设置快照热更新
internal/store/        postgres / redisstore 原语
internal/webdist/      go:embed 面板构建产物
protocol/              独立 Go module:canon 中间表示 + 六方向转换 + 流渲染
migrations/            内嵌 SQL 迁移(启动自动执行)
web/                   React 管理面板源码
API.md                 接口契约(仓库内唯一规格文档)
```

`protocol/` 只依赖 `uuid` / `lo` / `gjson` / `sjson`,不 import 主模块,可单独测试与复用。

---

## 开发

| 组件 | 版本 |
|---|---|
| Go | 1.26.10+(补丁版要求见 `govulncheck`) |
| PostgreSQL | 16+(分区表必须真实 PG 验证) |
| Redis | 7+ |
| Node.js | 22+(构建与测试面板;vitest 3 需 ≥18) |
| Docker | 24+ |

```bash
docker compose -f deploy/docker-compose.dev.yml up -d   # 只起 PG + Redis
cp .env.local.example .env.local && set -a && . ./.env.local && set +a
make run                                                # 网关跑在宿主机

make test             # 单元测试(两个模块)
make test-integration # 需要真实 PG / Redis
make lint && make vet && make fmt
```

CI 在 Linux 上跑 `-race`(需要 CGO 与 C 编译器;Windows 本地装 MinGW-w64,没装就只跑 `make test`)。

### 跳过 CI

纯文档或无代码影响的改动,可以在 **commit message 或 PR 标题**里写 `[ci skip]`(`[skip ci]`、`[no ci]` 等价,大小写不敏感,分隔符可用空格、`-`、`_`)跳过重量级作业。只有 PR 的**标题和 head commit** 参与判断——PR 正文常引用含该字样的 issue 讨论,故不读;分支历史里的旧提交也不读,否则标记会一直生效。

`ci-policy` 作业始终运行,并在 step summary 与 notice 里写明本次是「跳过(原因)」还是「完整 CI」。这样:

- **有 `ci-policy` 且显示跳过** = 有意跳过
- **完全没有 check** = 可能是一次未触发的 run(如 webhook 故障),需要人工确认或补跑

跳过时 `web` / `test` / `test-windows` 显示为 `skipped`,GitHub 将其视为通过,不会卡住将来开启的必需检查。需要补跑时用 Actions 页面上的 **Run workflow**(`workflow_dispatch`),它总是跑完整 CI,忽略跳过标记。

**改接口前先改 [API.md](API.md)**:路径与字段是对外契约,客户端依赖它。该文件末尾的变更记录表随每次契约变动追加一行。

---

## 发布与版本

推一个 semver tag 即触发发布流水线(`.github/workflows/release.yml`):交叉编译 5 个平台的二进制、构建多架构镜像、开 GitHub Release。

| tag | GHCR `fishpond-studio/weirgate` | Docker Hub `fpstd/weirgate` |
|---|---|---|
| `v1.2.3` | `v1.2.3` `1.2.3` `latest` `v1` `v1.2` | 同左 |
| `v1.2.3-rc.N` | + `rc` | + `rc` |
| `v1.2.3-beta.N` | + `beta` | 不发布 |

N 取 0–9,其余标签形态会被拒绝并提示下一个该打的 tag。`latest` 只在正式版移动。Release 附带各平台压缩包与 `SHA256SUMS.txt`。

```bash
git tag -s v1.0.0 -m "release v1.0.0" && git push origin v1.0.0
```

---

## 运维

### 升级

1. **备份**(见下),新版本迁移不可逆时尤其重要。
2. 拉取新镜像或替换二进制,重启。迁移在启动时自动执行,只前进不回退:本仓库的 `.down.sql` 不随二进制执行。
3. 迁移失败网关会拒绝启动(而非带残缺 schema 运行),看日志里的 `migration` 行定位。
4. 回滚:`git checkout` 旧 tag 重启即可,但**只有该版本之后的迁移都没有破坏性变更时**才安全——涉及 `DROP COLUMN` 的版本(如 0006)回滚会丢数据。回滚前先看对应 `migrations/*.up.sql`。

### 备份

数据全部在 PostgreSQL(渠道密钥密文、用量、审计、配置),Redis 只存限流计数、会话与冷却状态,可丢。

```bash
# 逻辑备份(推荐,跨版本可恢复)
pg_dump "$WEIRGATE_DB_DSN" -Fc -f weirgate-$(date +%F).dump

# 恢复
pg_restore -d "$WEIRGATE_DB_DSN" --clean --if-exists weirgate-2026-12-05.dump
```

**备份要连同 `WEIRGATE_ENCRYPTION_KEY` 一起保管**:没有密钥,`pg_restore` 出来的渠道密钥全是无法解密的密文。建议把密钥放进密码管理器,而不是和备份文件放同一处。

### 加密密钥轮换

换 `WEIRGATE_ENCRYPTION_KEY` 会让库里所有渠道密钥、额度凭据解不开。用三步轮换,期间**不停机**:

```bash
# 1. 新密钥设为当前,旧密钥放进 PREVIOUS(逗号分隔可放多个)。重启网关。
WEIRGATE_ENCRYPTION_KEY=<new-hex>
WEIRGATE_ENCRYPTION_KEY_PREVIOUS=<old-hex>

# 2. 把所有存量密文改写到新密钥。幂等,可重复跑。
/weirgate -reencrypt-secrets

# 3. 命令退出码为 0(且 summary 中 failed=0、unrotated_after_scan=0)后,
#    移除 PREVIOUS 再重启。
```

第 1 步后旧密文靠 PREVIOUS 兜底仍能解密,所以网关照常服务;第 3 步之后旧密钥彻底失效。第 2 步结束时还会做一次全量复查,确认库里没有残留旧密钥加密的密文。**只有退出码为 0 才能移除 PREVIOUS**;若退出码非零(有解不开的行、持续并发写入未收敛,或复查发现残留旧密文),先重跑 `-reencrypt-secrets`;若仍有个别行解不开(日志里带 `id`),把对应的旧密钥也加进 PREVIOUS 后再跑。

`changed_during` 指轮换期间发生过并发修改的行:命令会重读最新密文确认它已用当前密钥加密(若是旧密钥加密的旧副本写入,会重试改写),只有确认已是当前密钥密文才会计入该项。若多实例滚动重启中仍有旧实例用旧密钥写库,命令会以非零退出并提示保留 PREVIOUS——等所有实例重启为新密钥后重跑即可,不要在失败状态下移除 PREVIOUS。

### 连接池

`WEIRGATE_DB_MAX_OPEN_CONNS` / `WEIRGATE_DB_MAX_IDLE_CONNS` 默认 25 / 10。多实例部署时把两者按实例数摊开,别一起超过 PostgreSQL 的 `max_connections`。

---

## 项目状态

| 里程碑 | 内容 | 状态 |
|---|---|---|
| M1 | 骨架:配置、迁移、OIDC 验签、Token 鉴权、限流、指标 | ✅ |
| M2 | 调度:渠道 CRUD、abilities 同步、缓存、加权调度、模型映射、审计 | ✅ |
| M3 | 互转:canon、六方向转换、流式互转与结局分类 | ✅ |
| M4 | 规则引擎:六类规则、租约释放、状态上报、熔断冷却 | ✅ |
| M5 | 统计:异步落库与恢复、分区、预聚合、查询 API、渠道健康 | ✅ |
| M6 | 面板:React 管理面板、管理 API 补齐、自动禁用、缓存计量、看板与排行榜、出站代理 | ✅ |
| M7 | 上线:Dockerfile 与 compose ✅ / 额度查询 ✅ / IM 通知 🚧(仅配置存储,发送未接入) / 压测 ⬜ / 安全加固 ✅ | 🚧 |

## License

Copyright 2026 Fishpond Studio

Weirgate is licensed under the **GNU Affero General Public License v3.0 only**
([LICENSE](LICENSE)).

```
Weirgate — a lightweight AI gateway
Copyright (C) 2026  Fishpond Studio

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
```

**AGPL 第 13 条的实际含义**:如果你把 Weirgate(含任何修改版)通过计算机网络提供给用户使用,就必须同时向这些用户提供完整对应源码——即使你没有分发二进制、只是自建服务对外提供接口。普通 GPL 管不到的「托管服务」场景,正是 AGPL 覆盖的部分。自用、内部部署、不分发给他人的场景不受此条约束。

部分运行时依赖采用 Apache License 2.0 并附带 NOTICE,已按第 4 条要求汇总在 [NOTICE](NOTICE);其余依赖为 MIT / BSD-3-Clause / ISC,与 AGPL-3.0 兼容。

如需以其他许可分发本项目的全部或部分代码(例如集成进闭源产品),请先与项目维护者协商另行授权。
