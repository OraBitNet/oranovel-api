# oranovel-api

OraBit 小说平台的后端。纯 JSON API：Gin + GORM + Goose + Asynq(Redis)，不含任何页面渲染、
静态资源托管或前端构建。

- 前端仓库：[oranovel-web](ssh://git@git.orabit.net:222/Orabit/oranovel-web.git)（Next.js）
- 接口分组：`/api/v1/user/*`（匿名可读，登录态增强）与 `/api/v1/admin/*`（JWT + 管理员角色）

## 命令

```bash
go run ./cmd/oranovel migrate
go run ./cmd/oranovel serve
go run ./cmd/oranovel worker
go run ./cmd/oranovel seed
go run ./cmd/oranovel check       # 进程内冒烟自检
go run ./cmd/oranovel version
```

构建：

```bash
make build        # bin/oranovel
make test         # go test ./... -race -count=1
make vet
make lint         # golangci-lint（当前只做 gofmt 门禁，见 .golangci.yml）
make fmt-check    # 只检查不改文件，判定与 CI 一致；make fmt 才是写入
```

## 本地依赖

PostgreSQL 与 Redis 由外部服务提供。复制 `deploy/.env.example` 后配置
`ORANOVEL_DATABASE_DSN` 和 `ORANOVEL_REDIS_ADDR`, 或使用你现有的本地实例。

## 环境变量

全部使用 `ORANOVEL_` 前缀；不读取统一的旧 `JIO_` 名称。最小生产模板见
`deploy/.env.example`, 完整变量清单和代码默认值见 `deploy/ENV.md`:

| 变量 | 说明 |
|---|---|
| `ORANOVEL_ENV` | `dev` / `production`；生产环境缺少密钥与 DSN 时启动直接失败 |
| `ORANOVEL_LISTEN` | 监听地址，默认 `:8080` |
| `ORANOVEL_DATABASE_DSN` | PostgreSQL 连接串 |
| `ORANOVEL_REDIS_ADDR` | Redis 地址 |
| `ORANOVEL_SECRET_KEY` | JWT 派生密钥，≥16 字节（建议 32+） |
| `ORANOVEL_CORS_ORIGINS` | 允许的前端 Origin，逗号分隔、精确匹配 |
| `ORANOVEL_COOKIE_DOMAIN` | 生产 `.example.com`，本地留空 |
| `ORANOVEL_COOKIE_SECURE` | 生产 `true` |
| `ORANOVEL_COOKIE_SAMESITE` | `lax`（默认）/ `none` / `strict` |
| `ORANOVEL_ADMIN_ROLES` | 允许进入 `/api/v1/admin` 的角色，默认 `admin,super_admin` |
| `ORANOVEL_SITE_URL` / `ORANOVEL_FRONTEND_URL` | 前端站点地址 |
| `ORANOVEL_API_URL` | 本服务的对外地址 |

## 响应契约

成功：

```json
{ "success": true, "code": "success", "data": {}, "message": "", "request_id": "..." }
```

失败：

```json
{ "success": false, "code": "error", "message": "...",
  "error": { "code": "...", "details": {} }, "request_id": "..." }
```

分页数据统一为 `{ "items": [...], "total": 0, "page": 1, "page_size": 20 }`。

## 认证

- 管理端：`POST /api/v1/admin/auth/login` 返回 `access_token`（15 分钟，`Authorization: Bearer`），
  刷新令牌写 HttpOnly Cookie `oranovel_admin_refresh`（path `/api/v1/admin`，30 天）。
- 用户端：登录后写 HttpOnly 会话 Cookie `oranovel_session`（数据库会话，非 JWT）。
- 跨域：API 与前端分域部署，CORS 精确 Origin + `Allow-Credentials`，不使用 `*`。

## 迁移

`migrations/sql` 是唯一的 Goose 迁移流，版本记录在 `goose_db_version`。

## 许可

MIT
