# 本地开发环境

M1 起，本地跑网关需要 PostgreSQL 16+ 和 Redis 7+。

## 方式一：Docker Compose（推荐，与部署形态一致）

```bash
docker compose -f deploy/docker-compose.dev.yml up -d
```

（compose 文件随 M7 的部署章节一起完善；M1 阶段可先手动起容器。）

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

- `go test -race` 在 Windows 上需要 CGO 和 C 编译器（如 MinGW-w64）。没有时先跑不带 `-race` 的测试，CI（Linux）会跑 `-race`。
- 数据库相关验证必须用真实 PostgreSQL，不能用 SQLite 模拟（分区表、advisory lock 等特性不支持）。
