// Package installhttp 提供安装向导的 JSON 接口。
//
// 向导界面由前端（Next.js）的 /admin/setup 承担，本服务不再提供任何安装页面；
// 未安装时 /api/v1 下的业务路由统一返回 503 not_installed 信封。
package installhttp

import (
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/installer"
)

// Handler 安装向导 HTTP 层。
type Handler struct {
	cfg   *config.Config
	inst  *installer.Service
	redis *redis.Client
}

// New 构造 handler。inst 为 nil 时（数据库不可用）状态接口报 db_connected=false，
// 写接口返回 503。redis 只用于限流，为 nil 时放行。
func New(cfg *config.Config, inst *installer.Service, rdb *redis.Client) *Handler {
	return &Handler{cfg: cfg, inst: inst, redis: rdb}
}
