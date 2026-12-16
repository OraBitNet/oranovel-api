// Package app 负责装配全部依赖、注册路由与生命周期。
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	adminapi "git.orabit.net/orabit/oranovel-api/internal/httpapi/admin"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/installhttp"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	publicapi "git.orabit.net/orabit/oranovel-api/internal/httpapi/public"
	"git.orabit.net/orabit/oranovel-api/internal/installer"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/module"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
	"git.orabit.net/orabit/oranovel-api/internal/update"
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
)

// Deps 汇总服务运行所需的依赖。尚未安装时 DB 可能为 nil。
type Deps struct {
	Config    *config.Config
	Log       *slog.Logger
	DB        *gorm.DB
	Redis     *redis.Client
	Ledger    *ledger.Service
	Wallet    *wallet.Service
	Loc       *time.Location
	Installed bool
	API       *api.Deps
	Installer *installer.Service
	Update    *update.Checker
	// Modules 是模块注册表；Run/RunWorker 退出时负责调用 CloseAll。
	Modules *module.Registry
	// Ops 是系统运维中心；nil 时相关中间件与页面降级为空操作。
	Ops *ops.Service
	// StorageResolver 持有当前存储驱动；后台改完存储设置后重建，
	// 因此这里每次请求都取当前实例。为 nil 时回落到 PublicStorage/PublicURL。
	StorageResolver *storage.Resolver
	// PublicStorage 是公开文件驱动（封面等直链图片）；nil 时封面能力降级为不可用。
	PublicStorage storage.Driver
	// PublicURL 是 PublicStorage 的访问前缀（/uploads 或 CDN 域名）。
	PublicURL string
}

// publicStorage 返回当前公开驱动与访问前缀。
func (d *Deps) publicStorage() (storage.Driver, string) {
	if d.StorageResolver != nil {
		if drv, prefix := d.StorageResolver.Public(); drv != nil {
			return drv, prefix
		}
	}
	return d.PublicStorage, d.PublicURL
}

// New 构造 HTTP 引擎。
func New(d *Deps) (*gin.Engine, error) {
	if d.Config.Env == "production" {
		gin.SetMode(gin.ReleaseMode)
	}
	// 未归类错误只在日志里保留原始信息，响应体统一给通用文案。
	httpx.ErrorReporter = func(err error, requestID string) {
		d.Log.Error("unhandled api error", "error", err, "request_id", requestID)
	}
	r := gin.New()
	r.Use(middleware.RequestID(), middleware.Recover(d.Log), middleware.Logger(d.Log), middleware.SecurityHeaders())
	// HTTP 指标必须放在 RequestID 之后、业务路由之前：它按路由模板聚合，
	// 不含查询串与用户 ID。
	if d.Ops != nil {
		r.Use(d.Ops.HTTP.Middleware())
	}
	_ = r.SetTrustedProxies(d.Config.TrustedProxies)

	// CORS 必须在安装守卫与所有路由之前挂上：Gin 在注册路由时拷贝当时的
	// 中间件链；而预检若被守卫先拦成 503，浏览器只会报一个无法解读的跨域错误。
	r.Use(middleware.CORS(d.Config.CORS))

	// 公开上传文件（作品封面等）直链输出。key 是随机串，内容不可变，
	// 因此可以永久缓存。
	//
	// 无论驱动是本地还是 S3 都保留这个路由：数据库里已有的封面 URL 都是
	// /uploads/...，切到对象存储时不能让它们集体 404。走本站转发比直连 CDN
	// 多一跳，但切换是零数据迁移的；新上传的 URL 用 PublicURL（CDN 域名），
	// 只有历史 URL 会落到这里。
	r.GET("/uploads/*key", func(c *gin.Context) {
		drv, _ := d.publicStorage()
		if drv == nil {
			c.Status(http.StatusNotFound)
			return
		}
		{
			key := strings.TrimPrefix(c.Param("key"), "/")
			rc, info, err := drv.Open(c.Request.Context(), key)
			if err != nil {
				c.Status(http.StatusNotFound)
				return
			}
			defer rc.Close()
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
			if info.ContentType != "" {
				c.Header("Content-Type", info.ContentType)
			}
			c.Status(http.StatusOK)
			_, _ = io.Copy(c.Writer, rc)
		}
	})

	// 安装守卫只拦 /api/v1 下的业务路由；健康检查与安装接口本身在
	// isPublicPath 里放行。安装接口必须注册在守卫之前：Gin 在注册路由时
	// 拷贝当时的中间件链，而安装向导恰恰要在数据库未迁移（d.API == nil）时工作。
	installed := &atomic.Bool{}
	installed.Store(d.Installed || (d.Installer != nil && d.Installer.Installed(context.Background())))
	if d.Installer != nil {
		d.Installer.OnInstalled(func() { installed.Store(true) })
	}

	installHandler := installhttp.New(d.Config, d.Installer, d.Redis)
	installHandler.RegisterAPI(r.Group("/api/v1/install"))

	r.Use(func(c *gin.Context) {
		if installed.Load() || isPublicPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		details := map[string]any{"install_url": strings.TrimRight(d.Config.FrontendURL, "/") + "/admin/setup"}
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "not_installed", "站点尚未安装", details))
	})

	r.GET("/healthz", func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	r.GET("/readyz", func(c *gin.Context) {
		if d.DB != nil {
			if err := d.DB.Exec("SELECT 1").Error; err != nil {
				c.String(http.StatusServiceUnavailable, "database unavailable")
				return
			}
		}
		if d.Redis != nil {
			if err := d.Redis.Ping(c.Request.Context()).Err(); err != nil {
				c.String(http.StatusServiceUnavailable, "redis unavailable")
				return
			}
		}
		c.String(http.StatusOK, "ready")
	})

	if d.API != nil {
		sessionMW := middleware.OptionalSession(d.DB)
		v1 := r.Group("/api/v1")

		// 用户侧：匿名可读，登录态增强（书架、已购、是否点赞）。
		// OriginCheck 兜住「带 Cookie 的写请求」的 CSRF：CORS 只拦读取，
		// 拦不住请求本身；网关回调不带 Origin，因此不受影响。
		user := v1.Group("/user", sessionMW,
			middleware.OriginCheck(d.Config.CORS.AllowedOrigins),
			middleware.RateLimit(d.Redis, "user", 1200, time.Minute))
		publicapi.Register(user, *d.API)
		publicapi.RegisterCatalog(user, *d.API)
		// 读者侧写接口：书架、解锁、段评书评、书友圈。
		// 身份由会话 Cookie 判定（组内 RequireSession），资金端点另要求
		// Idempotency-Key，因此不额外加限流维度以外的守卫。
		publicapi.RegisterUserWrites(user, *d.API)
		// 创作者工作台：写操作密集（自动保存 30s 一次），单独一个限流桶。
		publicapi.RegisterStudio(user.Group("/studio",
			middleware.RateLimit(d.Redis, "studio", 600, time.Minute)), *d.API)

		// 原先独立挂在根下的三个高频前缀并进 /api/v1/user，保持限流维度不变。
		if d.API.Engagement != nil {
			publicapi.RegisterEngagement(user.Group("/engagement",
				middleware.RateLimit(d.Redis, "engagement", 600, time.Minute),
				middleware.RequireSession()), *d.API)
		}
		if d.API.Campaign != nil {
			publicapi.RegisterCampaign(user.Group("/campaign",
				middleware.RateLimit(d.Redis, "campaign", 240, time.Minute),
				middleware.RequireSession()), *d.API)
			// 前台活动中心：列表/详情匿名可读，领取/签到在处理器内部检查登录。
			publicapi.RegisterCampaignCenter(user.Group("/campaigns",
				middleware.RateLimit(d.Redis, "campaign", 240, time.Minute)), *d.API)
		}
		if d.API.Novel != nil {
			publicapi.RegisterTrack(user.Group("/track",
				middleware.RateLimit(d.Redis, "track", 120, time.Minute)), *d.API)
		}

		// 运营侧：/auth/login|refresh|logout 在 admin.Register 内部保持公开，
		// 其余路由统一 RequireJWT + RequireAdminRole（见 admin.Register）。
		// 路径保持 /api/v1/admin，管理端刷新 Cookie 的 Path 因此无需迁移。
		admin := v1.Group("/admin", middleware.RateLimit(d.Redis, "admin", 600, time.Minute))
		adminapi.Register(admin, *d.API)
	}

	r.NoRoute(func(c *gin.Context) {
		httpx.Fail(c, httpx.NotFound("接口不存在"))
	})

	// 模块 Boot：路由装配完成后，模块可挂载自己的路由组。
	if d.Modules != nil {
		if err := d.Modules.BootAll(context.Background(), r); err != nil {
			return nil, fmt.Errorf("模块启动失败: %w", err)
		}
	}
	return r, nil
}

// Run 启动 HTTP 服务并等待退出信号。
func Run(ctx context.Context, d *Deps) error {
	engine, err := New(d)
	if err != nil {
		return err
	}
	// 停止运维采集协程。
	if d.Ops != nil {
		defer d.Ops.Stop()
	}
	// 模块逆序关闭：放在最外层 defer，保证 ListenAndServe 因任何原因返回后都会执行。
	defer func() {
		if d.Modules == nil {
			return
		}
		if err := d.Modules.CloseAll(context.Background()); err != nil {
			d.Log.Warn("模块关闭时有错误", "err", err)
		}
	}()
	srv := &http.Server{
		Addr:              d.Config.ListenAddr,
		Handler:           engine,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if d.Ops != nil {
		d.Ops.Start(ctx)
	}
	d.Log.Info("HTTP 服务已启动", "addr", d.Config.ListenAddr, "env", d.Config.Env, "version", d.Config.Version)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// wantsJSON 判断路径是否属于 API 前缀，用于 404 的信封化。
func wantsJSON(c *gin.Context) bool {
	return len(c.Request.URL.Path) >= 4 && c.Request.URL.Path[:4] == "/api"
}

// isPublicPath 是安装守卫的放行名单。
//
// 不再包含 /static、/install、/admin：页面与静态资源都由前端（Next.js）
// 承担，本服务只输出 JSON。
func isPublicPath(p string) bool {
	switch {
	case p == "/healthz", p == "/readyz", p == "/ping":
		return true
	case len(p) >= 8 && p[:8] == "/uploads":
		return true
	case p == "/api/v1/install", len(p) >= 16 && p[:16] == "/api/v1/install/":
		return true
	}
	return false
}
