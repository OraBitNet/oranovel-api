# oranovel-api 环境变量参考

本文记录 API, Worker 和部署镜像使用的环境变量及代码默认值。最小生产配置见 [`.env.example`](.env.example)。

## 读取规则

- API 运行变量统一使用 `ORANOVEL_*` 前缀。
- `.env` 由 Docker Compose 通过 `env_file` 注入 `api` 和 `api-worker`。
- 表格中的“空”表示代码默认值为空字符串。
- `env()` 类型变量设置为空字符串时会回落到代码默认值。
- 私钥类变量支持用字面量 `\n` 表示换行。
- `ORANOVEL_ENV=production` 时 `ORANOVEL_SECRET_KEY` 和 `ORANOVEL_DATABASE_DSN` 必填。
- `.env.example` 为最小生产示例。它会主动覆盖部分代码默认值。例如自动迁移和容器内存储路径。

## 应用基础配置

| 变量 | 代码默认值 | 生产要求 | 说明 |
|---|---|---|---|
| `ORANOVEL_ENV` | `dev` | 建议设为 `production` | 运行模式。非 `production` 均按开发模式处理 |
| `ORANOVEL_SITE_NAME` | `OraBit` | 可选 | 站点名称 |
| `ORANOVEL_SITE_URL` | 空 | 建议必填 | 前端站点地址。必须带协议 |
| `ORANOVEL_FRONTEND_URL` | `ORANOVEL_SITE_URL` | 可选 | 安装提示和支付回跳使用的前端地址 |
| `ORANOVEL_API_URL` | 空 | 建议必填 | API 对外地址。必须带协议 |
| `ORANOVEL_TZ` | `Asia/Shanghai` | 可选 | IANA 时区名称 |
| `ORANOVEL_LISTEN` | `:8080` | 可选 | HTTP 监听地址 |
| `ORANOVEL_SECRET_KEY` | 空 | `production` 必填 | JWT 和签名密钥。至少 16 字节。建议生成 32 字节以上随机值 |
| `ORANOVEL_TRUSTED_PROXIES` | 空 | 可选 | 可信代理地址列表。多个值用 ASCII 逗号分隔 |
| `ORANOVEL_NODE_TYPE` | `master` | 可选 | `master` 可运行迁移和 Worker。`slave` 只运行 HTTP |
| `ORANOVEL_ADMIN_ROLES` | `admin,super_admin` | 可选 | 可进入管理 API 的角色列表 |
| `ORANOVEL_LOG_LEVEL` | `info` | 可选 | 设为 `debug` 启用调试日志。其他值按 `info` 处理 |

## 登录方式（SSO / 通行密钥）

通行密钥与第三方登录的开关、凭据、域名都在后台「用户与互动」里配置，不通过环境变量。
但下面两个地址是它们的根基，设错了会表现为「按钮点下去没反应」或「第三方报 redirect_uri 不匹配」：

| 变量 | 用途 |
|---|---|
| `ORANOVEL_SITE_URL` / `ORANOVEL_FRONTEND_URL` | 前端站点地址。通行密钥的 RP ID 与允许来源在后台留空时按它推导 |
| `ORANOVEL_API_URL` | API 对外地址。第三方登录的回调地址由它拼出（`{API_URL}/user/auth/oauth/{provider}/callback`） |

后台「用户与互动 → 通行密钥」里可以显式填 RP ID 与允许来源，填了就以填的为准，
适合前端与 API 不同域、或同时服务 www 与裸域的场景。

## CORS 和 Cookie

| 变量 | 代码默认值 | 生产要求 | 说明 |
|---|---|---|---|
| `ORANOVEL_CORS_ORIGINS` | `http://localhost:3000,http://127.0.0.1:3000` | 分域部署必填 | 精确 Origin 列表。携带凭据时禁止 `*` |
| `ORANOVEL_CORS_ALLOW_CREDENTIALS` | `true` | 通常保持默认 | 是否允许跨域凭据 |
| `ORANOVEL_CORS_MAX_AGE_MIN` | `600` | 可选 | 预检缓存分钟数 |
| `ORANOVEL_COOKIE_DOMAIN` | 空 | 分域共享会话时必填 | 留空为 host-only。示例为 `.oranovel.example.com` |
| `ORANOVEL_COOKIE_SECURE` | 生产为 `true`, 开发为 `false` | HTTPS 必须为 `true` | 是否只通过 HTTPS 发送 Cookie |
| `ORANOVEL_COOKIE_SAMESITE` | `lax` | 可选 | 可选 `lax`, `none`, `strict`。`none` 必须配合 Secure |

设置 `ORANOVEL_COOKIE_DOMAIN` 时必须同时提供匹配该域的 `ORANOVEL_FRONTEND_URL` 或 `ORANOVEL_SITE_URL`。

## PostgreSQL

PostgreSQL 是外部依赖。连接地址必须从容器内可达。

| 变量 | 代码默认值 | 生产要求 | 说明 |
|---|---|---|---|
| `ORANOVEL_DATABASE_DSN` | 空 | `production` 必填 | PostgreSQL DSN |
| `ORANOVEL_AUTO_MIGRATE` | `false` | 可选 | `master` 的 `serve` 启动时自动执行迁移。生产示例设为 `true` |
| `ORANOVEL_DB_MAX_OPEN` | `25` | 可选 | 最大打开连接数 |
| `ORANOVEL_DB_MAX_IDLE` | `10` | 可选 | 最大空闲连接数 |
| `ORANOVEL_DB_CONN_LIFETIME_MIN` | `30` | 可选 | 连接最大生命周期。单位为分钟 |
| `ORANOVEL_DB_CONNECT_TIMEOUT_SEC` | `30` | 可选 | `serve` 和 `worker` 启动时等待数据库的总秒数。`0` 表示只尝试一次 |
| `ORANOVEL_DB_DEBUG` | 关闭 | 可选 | 只有值为 `1` 时启用数据库调试日志 |

示例:

```ini
ORANOVEL_DATABASE_DSN=postgres://user:password@db.example.com:5432/oranovel?sslmode=require
```

## Redis

Redis 是外部依赖。它用于缓存, 限流和异步任务队列。

| 变量 | 代码默认值 | 生产要求 | 说明 |
|---|---|---|---|
| `ORANOVEL_REDIS_ADDR` | `127.0.0.1:6379` | 外部部署必填 | Redis 地址。格式为 `host:port` |
| `ORANOVEL_REDIS_PASSWORD` | 空 | 按外部实例配置 | Redis 密码 |
| `ORANOVEL_REDIS_DB` | `0` | 可选 | Redis DB 编号 |

## 文件存储

| 变量 | 代码默认值 | 说明 |
|---|---|---|
| `ORANOVEL_STORAGE_DRIVER` | `local` | `local` 或 `s3` |
| `ORANOVEL_STORAGE_LOCAL_ROOT` | `./data/uploads` | 本地公开文件目录。生产示例覆盖为 `/data/uploads` |
| `ORANOVEL_PRIVATE_STORAGE_ROOT` | `./data/private` | 本地私有文件目录。生产示例覆盖为 `/data/private` |
| `ORANOVEL_STORAGE_PUBLIC_URL` | 空 | 公开文件或 CDN 地址前缀 |
| `ORANOVEL_S3_ENDPOINT` | 空 | S3 兼容端点 |
| `ORANOVEL_S3_BUCKET` | 空 | 私有桶 |
| `ORANOVEL_S3_PUBLIC_BUCKET` | 空 | 公开桶。留空时与私有桶共用 |
| `ORANOVEL_S3_REGION` | 空 | S3 Region |
| `ORANOVEL_S3_ACCESS_KEY` | 空 | S3 Access Key |
| `ORANOVEL_S3_SECRET_KEY` | 空 | S3 Secret Key |
| `ORANOVEL_S3_FORCE_PATH_STYLE` | `true` | 是否使用 path-style URL |

本地存储由 Compose 的 `noveldata` 卷持久化。使用 S3 时服务本身不会启动对象存储。

## Meilisearch

Meilisearch 是可选外部依赖。未启用时自动回落到 PostgreSQL 搜索。

| 变量 | 代码默认值 | 说明 |
|---|---|---|
| `ORANOVEL_MEILI_ENABLED` | `false` | 是否启用 Meilisearch |
| `ORANOVEL_MEILI_HOST` | 空 | 外部 Meilisearch 地址 |
| `ORANOVEL_MEILI_API_KEY` | 空 | 索引和搜索 API Key |
| `ORANOVEL_MEILI_INDEX_PREFIX` | `oranovel` | 多站点共享实例时的索引前缀 |

## 支付

| 变量 | 代码默认值 | 说明 |
|---|---|---|
| `ORANOVEL_PAYMENT_DEFAULT` | `mock` | 默认网关。可选 `mock`, `alipay`, `wechat` |
| `ORANOVEL_PAYMENT_AUTO_REFUND` | `false` | 是否自动退款 |
| `ORANOVEL_ALIPAY_APP_ID` | 空 | 支付宝 App ID |
| `ORANOVEL_ALIPAY_PRIVATE_KEY` | 空 | 支付宝应用私钥 |
| `ORANOVEL_ALIPAY_PUBLIC_KEY` | 空 | 支付宝平台公钥 |
| `ORANOVEL_ALIPAY_NOTIFY_URL` | 空 | 支付宝异步通知地址 |
| `ORANOVEL_WECHAT_MCH_ID` | 空 | 微信商户号 |
| `ORANOVEL_WECHAT_APP_ID` | 空 | 微信 App ID |
| `ORANOVEL_WECHAT_API_V3_KEY` | 空 | 微信 API v3 Key |
| `ORANOVEL_WECHAT_SERIAL` | 空 | 微信证书序列号 |
| `ORANOVEL_WECHAT_PRIVATE_KEY` | 空 | 微信商户私钥 |
| `ORANOVEL_WECHAT_NOTIFY_URL` | 空 | 微信支付通知地址 |

## 更新检查

| 变量 | 代码默认值 | 说明 |
|---|---|---|
| `ORANOVEL_UPDATE_SERVER` | `https://git.orabit.net` | Gitea 服务根地址 |
| `ORANOVEL_UPDATE_REPO` | `Orabit/oranovel-api` | Release 仓库。格式为 `owner/repo` |
| `ORANOVEL_UPDATE_TOKEN` | 空 | 私有仓库访问令牌 |
| `ORANOVEL_UPDATE_CHECK` | `true` | Worker 是否执行每日更新检查 |

## 运维参数

| 变量 | 代码默认值 | 说明 |
|---|---|---|
| `ORANOVEL_OPS_LOG_RING_SIZE` | `5000` | 内存日志条数。`0` 关闭日志环 |
| `ORANOVEL_OPS_SAMPLE_INTERVAL_SEC` | `5` | 性能指标采样间隔秒数 |
| `ORANOVEL_OPS_HISTORY_MINUTES` | `1440` | 指标历史保留分钟数 |
| `ORANOVEL_OPS_TASKLOG_SIZE` | `2000` | Redis 中保留的任务日志条数 |
| `ORANOVEL_OPS_ENABLE_PPROF` | `false` | 是否注册受权限保护的 pprof 路由 |
| `ORANOVEL_OPS_EXPORT_MAX_DAYS` | `31` | 导出天数硬上限 |
| `ORANOVEL_OPS_EXPORT_MAX_ROWS` | `100000` | 导出行数硬上限 |
| `ORANOVEL_AUDIT_RETAIN_DAYS` | `180` | 审计日志保留天数 |
| `ORANOVEL_OPS_TASKRUN_RETAIN_DAYS` | `30` | 任务执行历史保留天数 |

## 自检和测试

这些变量不属于常规生产启动配置。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ORANOVEL_SELFCHECK_PASSWORD` | 空 | `check` 命令用于管理员登录冒烟的密码 |
| `ORANOVEL_TEST_DSN` | 空 | Catalog 真实数据库冒烟测试 DSN。为空时跳过 |
| `TEST_DATABASE_URL` | 空 | 集成测试数据库 DSN。为空时相关测试跳过 |

## Compose 和镜像构建变量

这些变量由 Compose 或 Dockerfile 使用。API 运行配置加载器不会直接读取它们。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `ORANOVEL_VERSION` | `dev` | Compose 传给镜像构建。写入二进制版本 |
| `BUILD_PROXY` | 空 | Go 镜像构建阶段使用的 HTTP/HTTPS 代理 |
| `GO_VERSION` | `1.26` | Dockerfile 构建参数。Compose 未暴露该参数 |
| `GOPROXY_URL` | `https://goproxy.cn,direct` | Dockerfile 构建参数。Compose 未暴露该参数 |

## 最小生产配置

以下变量足以表达当前最小外部依赖拓扑。实际密钥和地址必须替换:

```ini
ORANOVEL_ENV=production
ORANOVEL_VERSION=v1.0.0
ORANOVEL_TZ=Asia/Shanghai
ORANOVEL_SITE_URL=https://oranovel.example.com
ORANOVEL_API_URL=https://api.oranovel.example.com
ORANOVEL_SECRET_KEY=CHANGE_ME_32_BYTES_MIN

ORANOVEL_CORS_ORIGINS=https://oranovel.example.com
ORANOVEL_COOKIE_DOMAIN=.oranovel.example.com
ORANOVEL_COOKIE_SECURE=true
ORANOVEL_COOKIE_SAMESITE=lax

ORANOVEL_DATABASE_DSN=postgres://user:password@db.example.com:5432/oranovel?sslmode=require
ORANOVEL_AUTO_MIGRATE=true

ORANOVEL_REDIS_ADDR=redis.example.com:6379
ORANOVEL_REDIS_PASSWORD=

ORANOVEL_STORAGE_DRIVER=local
ORANOVEL_STORAGE_LOCAL_ROOT=/data/uploads
ORANOVEL_PRIVATE_STORAGE_ROOT=/data/private
```
