# oranovel-api 部署

此 Compose 只运行核心应用服务:

- `api`: Go JSON API
- `api-worker`: 异步任务和定时任务

PostgreSQL, Redis, Meilisearch, S3, TLS 和反向代理均由外部服务提供。

完整变量清单, 代码默认值和必填条件见 [`ENV.md`](ENV.md)。最小生产模板见 [`.env.example`](.env.example)。

## 1. 外部依赖

启动前准备:

- Docker Engine 24+
- Docker Compose v2
- 可访问的 PostgreSQL
- 可访问的 Redis
- 可选的 Meilisearch 或 S3 兼容存储
- 外部 OpenResty, Nginx, Caddy 或 1Panel 反向代理

数据库和 Redis 地址必须从 `api` 容器视角可达。不要填写 Compose 中不存在的 `postgres` 或 `redis` 服务名, 除非外部 DNS 确实能解析这些名称。

## 2. 最小启动

```bash
cd deploy
cp .env.example .env
vim .env
```

至少修改:

```ini
ORANOVEL_SITE_URL=https://oranovel.example.com
ORANOVEL_API_URL=https://api.oranovel.example.com
ORANOVEL_SECRET_KEY=<openssl rand -base64 48>
ORANOVEL_CORS_ORIGINS=https://oranovel.example.com
ORANOVEL_COOKIE_DOMAIN=.oranovel.example.com
ORANOVEL_DATABASE_DSN=postgres://user:password@db.example.com:5432/oranovel?sslmode=require
ORANOVEL_REDIS_ADDR=redis.example.com:6379
ORANOVEL_REDIS_PASSWORD=<redis password>
```

启动核心服务:

```bash
docker compose up -d --build
docker compose ps
docker compose logs --tail=200 api
docker compose logs --tail=100 api-worker
```

## 3. 反向代理

API 仅发布到宿主机回环地址:

```text
127.0.0.1:8080
```

1Panel 或宿主机上的 OpenResty 应代理到:

```text
http://127.0.0.1:8080
```

不要从其他容器使用这个回环地址。其他容器应通过 API 公网域名访问, 或由运维侧显式配置共享网络和稳定网络别名。

## 4. 验证

```bash
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/api/v1/user/ping
curl -i https://api.oranovel.example.com/api/v1/user/ping
```

预期三个请求均返回 HTTP 200。

## 5. 可选外部服务

### Meilisearch

默认关闭并回落到 PostgreSQL 搜索。启用外部实例时设置:

```ini
ORANOVEL_MEILI_ENABLED=true
ORANOVEL_MEILI_HOST=https://search.example.com
ORANOVEL_MEILI_API_KEY=<search key>
ORANOVEL_MEILI_INDEX_PREFIX=oranovel
```

### S3

默认使用 `noveldata` 卷保存本地文件。改用外部 S3 时设置 `.env.example` 中的 `ORANOVEL_S3_*` 变量。`noveldata` 卷可以保留, 它不会启动额外服务。

## 6. 运维

升级:

```bash
git pull
docker compose up -d --build
```

手工迁移:

```bash
docker compose run --rm api migrate
```

查看状态:

```bash
docker compose ps -a
docker compose logs --tail=200 api
docker compose logs --tail=100 api-worker
```

生产环境应由外部平台负责 PostgreSQL, Redis, 对象存储和 TLS 的备份及监控。
