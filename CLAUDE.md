# oranovel-api

Go JSON API。装配入口 `cmd/oranovel`，路由在 `internal/httpapi`（`admin` / `public` / `api`）。

## 边界

- 不含 templ、`go:embed` 前端产物、Tailwind、任何 HTML 页面。`sitemap`/`robots` 由前端生成。
- 前端是独立仓库 oranovel-web（Next.js），数据只走 `/api/v1/user/*` 与 `/api/v1/admin/*`。
- 上传的公开媒体由本服务 `/uploads/*` 直出；业务页面一律 JSON。

## 路由分层

- `/api/v1/user/*`：`OptionalSession`，匿名可读；写操作再挂 `RequireSession`。
- `/api/v1/admin/*`：`RequireJWT` → `RequireAdminRole` → `RequirePermission`。
  角色白名单来自 `ORANOVEL_ADMIN_ROLES`（默认 `admin,super_admin`）。
- 网关回调：`POST /api/v1/user/payment/:gateway/notify`、`/payment/wechat/refund-notify`（服务端直连，无需会话）。

## 命令

```bash
go run ./cmd/oranovel migrate
go run ./cmd/oranovel serve
go run ./cmd/oranovel worker
go run ./cmd/oranovel check
go test ./... -count=1
go build ./... && go vet ./...
```

## 约定

- 响应统一信封 `{success, code, data, message, error, request_id}`；分页 `{items,total,page,page_size}`。
- `message` 是面向用户的中文提示：写成功必填（动宾或“已+动词”，≤20 字，不加句号），失败时说明原因与下一步。
- 原始错误文本只进日志，不进 `message`；5xx 对外统一“服务器内部错误”，用 `request_id` 追查。
- 环境变量只读 `ORANOVEL_*`；生产缺 `SECRET_KEY`/`DATABASE_DSN` 直接启动失败。
- Cookie 一律经 `config.SetCookie` 写，保证 Domain/Secure/SameSite 一致。
- 新增公开读接口放在 `internal/httpapi/api/catalog.go`，路由注册在 `internal/httpapi/public/catalog.go`。
