package installhttp

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/installer"
)

// apiStatus 是安装向导页面读取的完整状态。
//
// db_connected=false 表示进程没拿到数据库句柄，此时其余字段都无意义；
// 用 200 返回而不是 503，让页面能渲染「数据库未连接」而不是抛错。
type apiStatus struct {
	DBConnected       bool   `json:"db_connected"`
	Installed         bool   `json:"installed"`
	Migrated          bool   `json:"migrated"`
	SiteConfigured    bool   `json:"site_configured"`
	HasAdmin          bool   `json:"has_admin"`
	PendingMigrations int    `json:"pending_migrations"`
	SiteName          string `json:"site_name"`
	SiteURL           string `json:"site_url"`
	Timezone          string `json:"timezone"`
	Version           string `json:"version"`
}

// installedStatus 是已安装站点的最小状态，不再暴露站点配置。
type installedStatus struct {
	DBConnected bool   `json:"db_connected"`
	Installed   bool   `json:"installed"`
	Version     string `json:"version"`
}

// RegisterAPI 把 JSON 安装接口挂到 api 组（/api/v1/install）。
//
// 这一组必须在安装守卫放行名单里（isPublicPath）并且挂在 d.API 之外：
// 数据库未迁移时整个 /api/v1/admin 组都不存在，而安装向导恰恰要在那时工作。
func (h *Handler) RegisterAPI(api *gin.RouterGroup) {
	api.Use(func(c *gin.Context) {
		// 安装状态是逐请求变化的，任何代理缓存都会让页面停在上一步。
		c.Header("Cache-Control", "no-store")
		c.Next()
	})

	api.GET("/status", h.apiStatus)

	write := api.Group("", middleware.RateLimit(h.redis, "install-write", 30, time.Minute))
	write.POST("/migrate", h.apiMigrate)
	write.POST("/site", h.apiSite)
	write.POST("/finish", h.apiFinish)
	// 创建管理员是唯一会做密码哈希的写接口，单独收紧。
	api.POST("/admin", middleware.RateLimit(h.redis, "install-admin", 10, time.Minute), h.apiAdmin)
}

// requireInstallable 是每个写接口的前置检查。
//
// 安装守卫放行了 /install* 与 /api/v1/install*，因此站点安装完成后这些接口
// 仍然可被匿名访问。没有这层检查，任何人都能改写 settings 或探测安装接口。
func (h *Handler) requireInstallable(c *gin.Context) bool {
	if h.inst == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "db_unavailable",
			"数据库未连接，请检查 ORANOVEL_DATABASE_DSN 配置后重启服务。", nil))
		return false
	}
	if h.inst.Installed(c.Request.Context()) {
		httpx.Fail(c, httpx.Conflict("already_installed", "站点已完成安装。"))
		return false
	}
	return true
}

// status 汇总当前安装进度。
func (h *Handler) status(c *gin.Context) apiStatus {
	out := apiStatus{Version: h.cfg.Version}
	if h.inst == nil {
		return out
	}
	out.DBConnected = true
	st := h.inst.Status(c.Request.Context())
	out.Installed = st.Installed
	out.Migrated = st.Migrated
	out.SiteConfigured = st.SiteConfigured
	out.HasAdmin = st.HasAdmin
	out.PendingMigrations = st.PendingMigrations
	if !st.Installed {
		site := h.inst.SiteSettings(c.Request.Context())
		out.SiteName = firstNonEmpty(site.SiteName, h.cfg.SiteName)
		out.SiteURL = firstNonEmpty(site.SiteURL, h.cfg.SiteURL)
		out.Timezone = firstNonEmpty(site.Timezone, h.cfg.Timezone)
	}
	return out
}

func (h *Handler) apiStatus(c *gin.Context) {
	st := h.status(c)
	if st.Installed {
		httpx.OK(c, installedStatus{DBConnected: st.DBConnected, Installed: true, Version: st.Version}, "")
		return
	}
	httpx.OK(c, st, "")
}

func (h *Handler) apiMigrate(c *gin.Context) {
	if !h.requireInstallable(c) {
		return
	}
	if err := h.inst.Migrate(c.Request.Context()); err != nil {
		httpx.Fail(c, httpx.Internal("迁移失败："+err.Error()))
		return
	}
	httpx.OK(c, h.status(c), "")
}

type siteRequest struct {
	SiteName string `json:"site_name"`
	SiteURL  string `json:"site_url"`
	Timezone string `json:"timezone"`
}

func (h *Handler) apiSite(c *gin.Context) {
	if !h.requireInstallable(c) {
		return
	}
	var req siteRequest
	// ShouldBindJSON 只接受 JSON：跨站表单（application/x-www-form-urlencoded）
	// 发不出这种请求，等于给这组无鉴权写接口补上一层 CSRF 防护。
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请填写站点名称、地址与时区"))
		return
	}
	err := h.inst.SaveSite(c.Request.Context(), installer.SiteInput{
		SiteName: req.SiteName,
		SiteURL:  req.SiteURL,
		Timezone: req.Timezone,
	})
	if err != nil {
		var ve *installer.ValidationError
		if errors.As(err, &ve) {
			httpx.Fail(c, httpx.Unprocessable(ve.Message, map[string]any{"field": ve.Field}))
			return
		}
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, h.status(c), "")
}

type adminRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handler) apiAdmin(c *gin.Context) {
	if !h.requireInstallable(c) {
		return
	}
	var req adminRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请填写用户名、邮箱与密码"))
		return
	}
	_, err := h.inst.CreateAdmin(c.Request.Context(), installer.AdminInput{
		Username: req.Username,
		Email:    req.Email,
		Password: req.Password,
		IP:       c.ClientIP(),
	})
	if err != nil && !errors.Is(err, installer.ErrAdminExists()) {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, h.status(c), "")
}

func (h *Handler) apiFinish(c *gin.Context) {
	if !h.requireInstallable(c) {
		return
	}
	// 优先用第二步保存的地址：配置里的 ORANOVEL_SITE_URL 可能还是占位值。
	siteURL := strings.TrimRight(h.inst.SiteSettings(c.Request.Context()).SiteURL, "/")
	if siteURL == "" {
		siteURL = h.cfg.SiteURL
	}
	if err := h.inst.Finish(c.Request.Context(), siteURL, h.cfg.Version); err != nil {
		httpx.Fail(c, httpx.Internal("写入安装记录失败："+err.Error()))
		return
	}
	httpx.OK(c, gin.H{"installed": true, "site_url": siteURL}, "")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
