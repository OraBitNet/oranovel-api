// Package public 注册前台 /api/v1 路由。
package public

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Deps 是前台 API 依赖。
type Deps = api.Deps

// Register 挂载前台路由。
func Register(g *gin.RouterGroup, d Deps) {
	registerAuth(g, d)
	// 验证码登录：/auth/options 能力探测、发码、验证码登录。
	registerAuthCode(g, d)
	// 手机号验证码登录与账号中心绑定/解绑。
	registerPhoneAuth(g, d)
	// 找回密码：发链接、校验令牌、重置。
	registerPasswordReset(g, d)
	// 推广归因：落地页带 ?ref= 时把码落进 Cookie，注册时再取用。
	registerReferral(g, d)
	// 通行密钥登录与第三方登录。
	registerPasskeyLogin(g, d)
	registerOAuth(g, d)
	registerOrders(g, d)
	registerVip(g, d)
	RegisterLeaderboard(g, d)
	g.GET("/ping", func(c *gin.Context) {
		httpx.OK(c, gin.H{"pong": true, "version": d.Config.Version}, "")
	})
	g.GET("/runtime", func(c *gin.Context) {
		httpx.OK(c, gin.H{
			"site_name": d.Config.SiteName,
			"site_url":  d.Config.SiteURL,
			"version":   d.Config.Version,
			"env":       d.Config.Env,
		}, "")
	})
}
