# 本地开发环境

M1 起，本地跑网关需要 PostgreSQL 16+ 和 Redis 7+。

## 方式一：Docker Compose（推荐，与部署形态一致）

```bash
docker compose -f deploy/docker-compose.dev.yml up -d
```

[deploy/docker-compose.dev.yml](../deploy/docker-compose.dev.yml) 只起 PostgreSQL + Redis（网关本身仍用 `make run` 跑在宿主机）：端口只绑 `127.0.0.1`，凭据与 `.env.local.example` 一致，无需额外配置。整套部署用的 compose（gateway + PG + Redis）见 [11-deployment.md](11-deployment.md)。

也可以手动起容器：

```bash
docker run -d --name weirgate-pg -p 5432:5432 \
  -e POSTGRES_DB=weirgate -e POSTGRES_USER=weirgate -e POSTGRES_PASSWORD=weirgate \
  postgres:16-alpine

docker run -d --name weirgate-redis -p 6379:6379 redis:7-alpine
```

## 方式二：本机安装

- PostgreSQL 16 及以上
- Redis 7 及以上

注意：Windows 原生 Redis 移植版只到 3.x，**不满足文档要求**；在 Windows 上请优先用 Docker，或使用 WSL。

## 环境变量

复制 `.env.local.example` 为 `.env.local` 并填写：

```bash
cp .env.local.example .env.local
set -a && . ./.env.local && set +a
make run
```

`.env.local` 已被 `.gitignore` 忽略，不要提交。

## 集成测试

```bash
export WEIRGATE_TEST_DB_DSN='postgres://weirgate:weirgate@localhost:5432/weirgate?sslmode=disable'
export WEIRGATE_TEST_REDIS_ADDR='localhost:6379'
make test-integration
```

未设置 `WEIRGATE_TEST_DB_DSN` 时，集成测试会自动跳过；`make test-short` 只跑单元测试。

## 已知限制

- `go test -race` 在 Windows 上需要 CGO 和 C 编译器。装 MinGW-w64 后设置 `CGO_ENABLED=1` 即可本地跑；没有时跑 `make test`，CI（Linux）始终跑 `-race`。
- 数据库相关验证必须用真实 PostgreSQL，不能用 SQLite 模拟（分区表、advisory lock 等特性不支持）。
- Windows 上的 Redis 移植版只到 3.x。M1/M2 用到的命令（`SET`/`GET`/`DEL`/`GETDEL`/`INCR`）在 3.x 上可用，但不满足文档要求的 7+；正式环境请用 Docker 或 WSL 中的 7.x。
- 若无法安装 PostgreSQL，可用 Go 的嵌入式方案临时起一个实例做验证（例如 `fergusstrange/embedded-postgres`，会下载 PostgreSQL 18 二进制到本地缓存）。这只用于本地验证，部署仍按 [11-deployment.md](11-deployment.md)。
