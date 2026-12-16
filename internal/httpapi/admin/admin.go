// Package admin 注册后台 /api/v1/admin 路由。
package admin

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// Deps 是后台路由依赖（与公共 api.Deps 相同，别名便于调用方）。
type Deps = api.Deps

// Register 挂载后台路由。
//
// 认证分两层：
//   - 公开：/auth/login、/auth/refresh、/auth/logout
//   - 受保护：其余全部要求 JWT；写操作再按权限点二次校验。
//
// requireService 让一组路由在依赖服务未装配时返回 503，而不是空指针 panic。
//
// 装配漏掉一个服务（wirePayment 之类的顺序错误）会让 handler 裸调 nil 方法，
// 进程里只会留下一条 panic 栈，后台页面则是一片 500。这里把失败变成一条可读的
// 503，并写明是哪个服务，故障一眼可见。
func requireService(name string, present bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if present {
			c.Next()
			return
		}
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", name+"未装配", nil))
	}
}

func Register(g *gin.RouterGroup, d Deps) {
	var corsOrigins []string
	if d.Config != nil {
		corsOrigins = d.Config.CORS.AllowedOrigins
	}

	// 公开认证端点：登录/刷新/登出都会读写下发 Cookie，因此
	//   - NoStore：响应含 access_token，任何中间层缓存都等于把令牌泄给下一个访客；
	//   - OriginCheck：挡住被诱骗的跨站写请求（浏览器带的 Origin 不在白名单即 403）。
	authGroup := g.Group("/auth", middleware.NoStore(), middleware.OriginCheck(corsOrigins))
	authGroup.POST("/login", middleware.RateLimit(d.Redis, "admin-login", 10, time.Minute), d.Login)
	authGroup.POST("/refresh", d.Refresh)
	authGroup.POST("/logout", d.Logout)

	// 三层准入：JWT 有效 -> 属于运营角色 -> 具体权限点。
	// 角色拦截用 ORANOVEL_ADMIN_ROLES 配置（默认 admin,super_admin）；
	// 现网若还有 editor 之类靠权限点工作的角色，必须显式加入，否则会被 403。
	// Deps.Config 在部分装配路径（测试）里可为 nil，此时 RequireAdminRole 使用默认角色集。
	var adminRoles []string
	if d.Config != nil {
		adminRoles = d.Config.AdminRoles
	}
	protected := g.Group("",
		middleware.RequireJWT(d.Tokens),
		middleware.RequireAdminRole(adminRoles...),
	)
	protected.GET("/auth/me", d.Me)
	protected.POST("/auth/password", d.ChangePassword)
	protected.GET("/me", d.Me)
	protected.PATCH("/me", d.UpdateProfile)

	protected.GET("/runtime", func(c *gin.Context) {
		mods := []string{}
		if d.Modules != nil {
			mods = d.Modules.Keys()
		}
		httpx.OK(c, gin.H{
			"site_name": d.Config.SiteName,
			"site_url":  d.Config.SiteURL,
			"version":   d.Config.Version,
			"env":       d.Config.Env,
			"features":  []string{"ledger", "payments", "membership"},
			"modules":   mods,
		}, "")
	})
	protected.GET("/dashboard", middleware.RequirePermission("dashboard.view"), d.DashboardStats)

	// 设置域（schema 驱动）
	settings := protected.Group("/settings")
	settings.GET("/schema/:domain", d.SchemaDomain)
	settings.GET("/schema/:domain/:section", d.GetSection)
	settings.POST("/schema/:domain/:section", middleware.RequirePermission("settings.edit"), d.SaveSection)
	settings.POST("/preview/tts", middleware.RequirePermission("settings.edit"), d.PreviewTTS)
	settings.POST("/preview/tts/voices", middleware.RequirePermission("settings.edit"), d.PreviewTTSVoices)
	settings.POST("/reset/:domain", middleware.RequirePermission("settings.edit"), d.ResetDomain)

	// 权限矩阵
	perms := protected.Group("/permissions", middleware.RequirePermission("permissions.manage", "settings.view"))
	perms.GET("/capabilities", d.CapabilitiesGet)
	perms.POST("/capabilities", d.CapabilitiesSave)

	// 角色与权限点：后台唯一能改 role_permissions 的入口。
	// 读也要权限点，避免只读账号顺手看到整套权限布局。
	rbac := protected.Group("/roles", middleware.RequirePermission("permissions.manage"))
	rbac.GET("", d.AdminListRoles)
	rbac.POST("", d.AdminCreateRole)
	rbac.GET("/:id", d.AdminGetRole)
	rbac.PUT("/:id/permissions", d.AdminSaveRolePermissions)
	protected.GET("/permissions", middleware.RequirePermission("permissions.manage"),
		d.AdminListPermissions)

	// 用户
	//
	// 读走 users.view；资料编辑/建号/改密/软删除走 users.edit；
	// 状态变更（封禁、停用）走 users.restrict，两者刻意分开：
	// 能改昵称的人不一定应该能封号。
	users := protected.Group("/users", middleware.RequirePermission("users.view"))
	users.GET("", d.AdminListUsers)
	users.GET("/search", d.AdminSearchUsers)
	users.GET("/roles", d.AdminListUserRoles)
	users.POST("", middleware.RequirePermission("users.edit"), d.AdminCreateUser)
	users.GET("/:id", d.AdminGetUser)
	users.PATCH("/:id", middleware.RequirePermission("users.edit"), d.AdminUpdateUser)
	// 角色变更是提权操作，单独挂 permissions.manage；users.edit 只管资料字段。
	users.PUT("/:id/roles", middleware.RequirePermission("permissions.manage"), d.AdminSetUserRoles)
	users.POST("/:id/status", middleware.RequirePermission("users.restrict"), d.AdminSetUserStatus)
	users.POST("/:id/password", middleware.RequirePermission("users.edit"), d.AdminResetUserPassword)
	// 头像走上传而不是填 URL：用户表只存附件 id，服务端负责裁剪与存储。
	users.POST("/:id/avatar", middleware.RequirePermission("users.edit"), d.AdminUploadUserAvatar)
	users.DELETE("/:id/avatar", middleware.RequirePermission("users.edit"), d.AdminClearUserAvatar)
	users.DELETE("/:id", middleware.RequirePermission("users.edit"), d.AdminDeleteUser)
	users.GET("/:id/oauth", d.AdminListUserOAuth)
	users.DELETE("/:id/oauth/:provider", middleware.RequirePermission("users.edit"), d.AdminUnbindUserOAuth)

	// 资产与账本
	assets := protected.Group("/assets", middleware.RequirePermission("ledger.view"))
	assets.GET("/accounts", d.AdminListAccounts)
	assets.POST("/accounts/:user_id/adjust", middleware.RequirePermission("assets.adjust"), d.AdminAdjustAsset)
	assets.GET("/ledger", d.AdminListLedger)
	assets.GET("/reconcile", d.AdminReconcile)

	// 提现与佣金
	fin := protected.Group("", requireService("提现服务", d.Withdrawals != nil), middleware.RequirePermission("withdrawals.view"))
	fin.GET("/withdrawals", d.AdminListWithdrawals)
	fin.POST("/withdrawals/:id/status", middleware.RequirePermission("withdrawals.process"), d.AdminSetWithdrawalStatus)
	fin.GET("/commissions", middleware.RequirePermission("commissions.view"), d.AdminListCommissions)

	// 内容举报与作者身份审核仍属于网文运营闭环。
	rep := protected.Group("/reports", requireService("举报服务", d.Reports != nil), middleware.RequirePermission("reports.manage"))
	rep.GET("", d.AdminListReports)
	rep.POST("/:id/process", d.AdminProcessReport)

	// 工单：处理器已实现但此前未挂路由，后台工单页会 404。
	tk := protected.Group("/tickets", requireService("工单服务", d.Tickets != nil), middleware.RequirePermission("tickets.view"))
	tk.GET("", d.AdminListTickets)
	tk.GET("/statuses", d.AdminTicketStatuses)
	tk.GET("/:id", d.AdminGetTicket)
	tk.POST("/:id/reply", middleware.RequirePermission("tickets.reply"), d.AdminReplyTicket)
	tk.POST("/:id/status", middleware.RequirePermission("tickets.reply"), d.AdminSetTicketStatus)
	tk.POST("/:id/notes", middleware.RequirePermission("tickets.reply"), d.AdminAddTicketNote)

	idn := protected.Group("/identity", requireService("实名服务", d.Identity != nil), middleware.RequirePermission("users.identity"))
	idn.GET("", d.AdminListIdentity)
	idn.POST("/:id/review", d.AdminReviewIdentity)

	// 订单与退款
	orders := protected.Group("/orders", middleware.RequirePermission("orders.view"))
	orders.GET("", d.AdminListOrders)
	orders.GET("/:number", d.AdminGetOrder)
	orders.POST("/:number/refund", middleware.RequirePermission("orders.refund"), d.AdminRefundOrder)
	orders.POST("/:number/refund-query", middleware.RequirePermission("orders.refund"), d.AdminQueryWechatRefund)

	// 优惠券管理：列表、创建、编辑、删除、启停与核销记录。
	coupons := protected.Group("/coupons",
		requireService("优惠券服务", d.Coupons != nil),
		middleware.RequirePermission("coupons.manage"))
	coupons.GET("", d.AdminListCoupons)
	coupons.POST("", d.AdminCreateCoupon)
	coupons.PATCH("/:id", d.AdminUpdateCoupon)
	coupons.DELETE("/:id", d.AdminDeleteCoupon)
	coupons.POST("/:id/status", d.AdminSetCouponStatus)
	coupons.GET("/:id/usages", d.AdminListCouponUsages)

	// 兑换码管理：列表、批量生成、停用。
	chargeCards := protected.Group("/charge-cards",
		requireService("兑换码服务", d.ChargeCards != nil),
		middleware.RequirePermission("charge_cards.manage"))
	chargeCards.GET("", d.AdminListChargeCards)
	chargeCards.POST("/batches", d.AdminCreateChargeCardBatch)
	chargeCards.POST("/:id/disable", d.AdminDisableChargeCard)

	// 小说：分类树（物化路径）、标签矩阵与作品元数据。
	// 与 /categories（V1 文章分类）刻意分开：两者是不同的表与不同的权限域。
	novelCats := protected.Group("/novel/categories", middleware.RequirePermission("novel.categories.manage"))
	novelCats.GET("", d.AdminListNovelCategories)
	novelCats.POST("", d.AdminCreateNovelCategory)
	novelCats.POST("/reorder", d.AdminReorderNovelCategories)
	novelCats.PATCH("/:id", d.AdminUpdateNovelCategory)
	novelCats.POST("/:id/move", d.AdminMoveNovelCategory)
	novelCats.DELETE("/:id", d.AdminDeleteNovelCategory)

	novelTags := protected.Group("/novel/tags", middleware.RequirePermission("novel.tags.manage"))
	novelTags.GET("", d.AdminListNovelTags)
	novelTags.POST("", d.AdminCreateNovelTag)
	novelTags.PATCH("/:id", d.AdminUpdateNovelTag)
	novelTags.DELETE("/:id", d.AdminDeleteNovelTag)

	novelBooks := protected.Group("/novel/books", middleware.RequirePermission("novel.books.manage"))
	novelBooks.GET("", d.AdminListNovelBooks)
	novelBooks.POST("", d.AdminCreateNovelBook)
	novelBooks.GET("/:id", d.AdminGetNovelBook)
	novelBooks.PATCH("/:id", d.AdminUpdateNovelBook)
	novelBooks.DELETE("/:id", d.AdminDeleteNovelBook)
	novelBooks.PUT("/:id/tags", middleware.RequirePermission("novel.tags.manage"), d.AdminSetNovelBookTags)
	// 封面走上传而不是填 URL：服务端按后台设置的 3:4 比例裁剪并落公开存储。
	novelBooks.POST("/:id/cover", d.AdminUploadNovelCover)
	novelBooks.DELETE("/:id/cover", d.AdminClearNovelCover)

	// 阶段 5：收费配置与章节管理。
	paywall := novelBooks.Group("/:id/paywall", middleware.RequirePermission("novel.paywall.manage"))
	paywall.PATCH("", d.AdminUpdateNovelPaywall)
	paywall.POST("/recalculate", d.AdminRecalculateNovelPaywall)

	novelChapters := novelBooks.Group("/:id/chapters", middleware.RequirePermission("novel.chapters.manage"))
	novelChapters.GET("", d.AdminListNovelChapters)
	novelChapters.POST("/:cid/publish", d.AdminPublishNovelChapter)
	novelChapters.POST("/:cid/approve", d.AdminApproveNovelChapter)
	novelChapters.DELETE("/:cid", d.AdminDeleteNovelChapter)

	novelBooks.GET("/:id/stats", middleware.RequirePermission("novel.chapters.manage"), d.AdminNovelStudioStats)

	// 删除申请审核：独立权限，独立页面。
	deleteRequests := protected.Group("/novel/delete-requests", middleware.RequirePermission("novel.delete.review"))
	deleteRequests.GET("", d.AdminListNovelDeleteRequests)
	deleteRequests.POST("/:id/approve", d.AdminApproveNovelDeletion)
	deleteRequests.POST("/:id/reject", d.AdminRejectNovelDeletion)

	mem := protected.Group("/membership", middleware.RequirePermission("membership.manage"))
	mem.GET("/plans", d.AdminListMembershipPlans)
	mem.POST("/plans", d.AdminCreateMembershipPlan)
	mem.POST("/plans/reorder", middleware.RequirePermission("membership.manage"), d.AdminReorderMembershipPlans)
	mem.POST("/plans/:id", d.AdminUpdateMembershipPlan)
	mem.DELETE("/plans/:id", d.AdminDeleteMembershipPlan)

	// 签约与合同：模板管理、审核与平台签署。
	// 读侧统一 contract.view；写侧按动作再收口，法务可以只拿审核与签署权。
	contracts := protected.Group("/contracts", middleware.RequirePermission("contract.view"))
	tpl := contracts.Group("/templates")
	tpl.GET("", d.AdminListContractTemplates)
	tpl.POST("", middleware.RequirePermission("contract.templates.manage"), d.AdminCreateContractTemplate)
	tpl.GET("/:id", d.AdminGetContractTemplate)
	tpl.PATCH("/:id", middleware.RequirePermission("contract.templates.manage"), d.AdminUpdateContractTemplate)
	tpl.POST("/:id/publish", middleware.RequirePermission("contract.templates.manage"), d.AdminPublishContractTemplate)
	tpl.POST("/:id/archive", middleware.RequirePermission("contract.templates.manage"), d.AdminArchiveContractTemplate)

	apps := contracts.Group("/applications")
	apps.GET("", d.AdminListContractApplications)
	apps.GET("/:id", d.AdminGetContractApplication)
	apps.GET("/:id/certificate", d.AdminContractCertificate)
	apps.POST("/:id/review", middleware.RequirePermission("contract.review"), d.AdminReviewContractApplication)
	apps.POST("/:id/sign", middleware.RequirePermission("contract.sign"), d.AdminSignContractApplication)
	apps.POST("/:id/terminate/review", middleware.RequirePermission("contract.review"), d.AdminReviewContractTermination)

	// 归档导出：静态路径，必须与 /:id 同级的参数路由区分开（gin 允许静态优先）。
	contracts.GET("/export", d.AdminExportContracts)

	grants := contracts.Group("/grants")
	grants.GET("", d.AdminListContractGrants)
	grants.POST("/:id/review", middleware.RequirePermission("contract.review"), d.AdminReviewContractGrant)
	grants.POST("/:id/revoke", middleware.RequirePermission("contract.review"), d.AdminRevokeContractGrant)

	// 稿酬对账：合同生效后的月度结算。查看与结算分开授权，
	// 运营可查阅对账单，只有管理员能确认金额使其对作者可见。
	royalty := protected.Group("/finance/royalty",
		middleware.RequirePermission("royalty.statements.view"))
	royalty.GET("/statements", d.AdminListRoyaltyStatements)
	royalty.GET("/summary", d.AdminRoyaltyStatementSummary)
	royalty.GET("/statements/:id", d.AdminGetRoyaltyStatement)
	royalty.POST("/statements/:id/settle",
		middleware.RequirePermission("royalty.statements.settle"), d.AdminSettleRoyaltyStatement)

	// 阶段 8：赛马流量池监控与三级 AI 审核台。
	// 池表主键是 (content_type, target_id) 复合键，路由里带 :type。
	rec := protected.Group("/recommend", middleware.RequirePermission("recommend.pools.manage"))
	rec.GET("/pools", d.AdminListRecommendPools)
	rec.POST("/pools/:type/:id/boost", d.AdminBoostPool)
	rec.POST("/pools/:type/:id/level", d.AdminSetPoolLevel)

	// 审核台：任务队列与敏感词库。处理器此前已实现但未挂路由，后台两页 404。
	moderationGrp := protected.Group("/moderation", middleware.RequirePermission("moderation.review", "recommend.pools.manage"))
	moderationGrp.GET("/tasks", d.AdminListModerationTasks)
	moderationGrp.GET("/tasks/:id", d.AdminGetModerationTask)
	moderationGrp.POST("/tasks/:id/review", middleware.RequirePermission("moderation.review"), d.AdminReviewModerationTask)
	moderationGrp.GET("/words", d.AdminListModerationWords)
	moderationGrp.POST("/words", middleware.RequirePermission("moderation.review"), d.AdminSaveModerationWord)
	moderationGrp.DELETE("/words/:id", middleware.RequirePermission("moderation.review"), d.AdminDeleteModerationWord)

	// 活动运营：阅读宝箱、征文全勤、预算熔断与领奖补发。
	cp := protected.Group("/campaigns", middleware.RequirePermission("campaign.manage"))
	cp.GET("", d.AdminListCampaigns)
	cp.POST("", d.AdminCreateCampaign)
	// 机制列表必须注册在 /:id 之前，避免静态段被参数段吞掉。
	cp.GET("/mechanics", d.AdminListCampaignMechanics)
	cp.GET("/:id", d.AdminGetCampaign)
	cp.PATCH("/:id", d.AdminUpdateCampaign)
	cp.PUT("/:id/config", d.AdminSaveCampaignConfig)
	cp.POST("/:id/preview", d.AdminPreviewCampaignConfig)
	cp.POST("/:id/publish", d.AdminPublishCampaign)
	cp.POST("/:id/status", d.AdminSetCampaignStatus)
	cp.POST("/:id/budget/reset", d.AdminResetCampaignBudget)
	cp.POST("/:id/contest/entries", d.AdminEnrollContestBook)
	cp.GET("/:id/contest/entries", d.AdminListContestEntries)
	cp.POST("/claims/repair", d.AdminRepairClaimGrants)

	lb := protected.Group("/leaderboards", middleware.RequirePermission("leaderboard.manage"))
	lb.GET("/config", d.AdminListLeaderboardConfig)
	lb.POST("/config/reorder", d.AdminReorderLeaderboardConfig)
	lb.PATCH("/config/:code", d.AdminUpdateLeaderboardConfig)
	lb.POST("/rebuild", d.AdminRebuildLeaderboards)
	lb.GET("/:board/top", d.AdminLeaderboardTop)

	// 用户等级与勋章。
	levels := protected.Group("/levels", middleware.RequirePermission("levels.view"))
	levels.GET("", d.AdminListUserLevels)
	levels.POST("/:user_id/award", middleware.RequirePermission("levels.manage"), d.AdminAwardUserLevel)
	levels.GET("/:user_id/badges", d.AdminListUserBadges)
	levels.POST("/:user_id/badges", middleware.RequirePermission("badges.manage"), d.AdminGrantUserBadge)
	levels.DELETE("/:user_id/badges/:badge_id", middleware.RequirePermission("badges.manage"), d.AdminRevokeUserBadge)

	badges := protected.Group("/badges", middleware.RequirePermission("levels.view"))
	badges.GET("", d.AdminListBadges)
	badges.POST("", middleware.RequirePermission("badges.manage"), d.AdminSaveBadge)
	badges.POST("/reorder", middleware.RequirePermission("badges.manage"), d.AdminReorderBadges)
	badges.DELETE("/:id", middleware.RequirePermission("badges.manage"), d.AdminDeleteBadge)

	// 系统：升级、更新检查、集成（搜索/邮件）与审计。
	sys := protected.Group("/system", middleware.RequirePermission("settings.view"))
	sys.GET("/upgrade", d.SystemUpgradeInfo)
	sys.GET("/update", d.SystemUpdateInfo)
	sys.GET("/integrations", d.AdminSearchStatus)
	sys.POST("/search/rebuild", middleware.RequirePermission("settings.edit"), d.AdminRebuildSearchIndex)
	sys.POST("/email/test", middleware.RequirePermission("settings.edit"), d.AdminSendTestEmail)
	protected.POST("/notifications/broadcast", middleware.RequirePermission("notifications.broadcast"), d.AdminSendBroadcast)
	protected.GET("/audit-logs", middleware.RequirePermission("audit.view"), d.AdminAuditLogs)

	// ---------------- 系统运维中心 ----------------
	//
	// 所有读接口按 ops.* 权限点分别保护；写操作（导出/清理/GC/缓存清理）
	// 额外叠加权限与限流。pprof 仅在 ORANOVEL_OPS_ENABLE_PPROF=true 时注册。
	logs := protected.Group("/ops", middleware.RequirePermission("ops.logs.read"))
	logs.GET("/logs", d.OpsListLogs)
	logs.GET("/logs/statistics", d.OpsLogStatistics)
	logs.GET("/logs/:id", d.OpsGetLog)
	logs.GET("/logs/export", middleware.RequirePermission("ops.logs.export"), d.OpsExportLogs)
	logs.GET("/log-settings", d.OpsGetLogSettings)
	logs.PUT("/log-settings", middleware.RequirePermission("ops.logs.cleanup"), d.OpsSaveLogSettings)
	logs.POST("/logs/cleanup",
		middleware.RequirePermission("ops.logs.cleanup"),
		middleware.RateLimit(d.Redis, "ops-cleanup", 6, time.Hour),
		d.OpsCleanupLogs)

	perf := protected.Group("/ops/performance", middleware.RequirePermission("ops.performance.read"))
	perf.GET("/overview", d.OpsPerformanceOverview)
	perf.GET("/runtime", d.OpsRuntimeStats)
	perf.GET("/http", d.OpsHTTPStats)
	perf.GET("/database", d.OpsDatabaseStats)
	perf.GET("/redis", d.OpsRedisStats)
	perf.GET("/queues", middleware.RequirePermission("ops.tasks.read"), d.OpsQueueStats)
	// 单队列历史趋势：读接口，随队列下钻一起授予 ops.tasks.read。
	perf.GET("/queues/:queue/history", middleware.RequirePermission("ops.tasks.read"), d.OpsQueueHistory)

	// 队列处置：能改运行状态的动作单独要求 ops.tasks.manage，并与读权限分开授予。
	// 暂停/恢复与批量处置限到每分钟 30 次：误点连击不应把 Redis 打满。
	queueWrite := middleware.RequirePermission("ops.tasks.manage")
	queueWriteLimit := middleware.RateLimit(d.Redis, "ops-queue", 30, time.Minute)
	perf.POST("/queues/:queue/pause", queueWrite, queueWriteLimit, d.OpsPauseQueue)
	perf.POST("/queues/:queue/resume", queueWrite, queueWriteLimit, d.OpsResumeQueue)
	perf.POST("/queues/:queue/tasks/:id/retry", queueWrite, queueWriteLimit, d.OpsRetryQueueTask)
	perf.DELETE("/queues/:queue/tasks/:id", queueWrite, queueWriteLimit, d.OpsDeleteQueueTask)
	perf.POST("/queues/:queue/archived/retry", queueWrite, queueWriteLimit, d.OpsRetryArchivedTasks)
	perf.POST("/queues/:queue/archived/purge", queueWrite, queueWriteLimit, d.OpsPurgeArchivedTasks)
	perf.GET("/history", d.OpsHistory)
	perf.GET("/settings", d.OpsGetPerformanceSettings)
	perf.PUT("/settings",
		middleware.RequirePermission("ops.performance.manage"),
		d.OpsSavePerformanceSettings)
	perf.POST("/reset",
		middleware.RequirePermission("ops.performance.manage"),
		middleware.RateLimit(d.Redis, "ops-perf", 6, time.Minute),
		d.OpsResetStats)
	perf.POST("/gc",
		middleware.RequirePermission("ops.performance.manage"),
		middleware.RateLimit(d.Redis, "ops-perf", 6, time.Minute),
		d.OpsForceGC)
	perf.POST("/cache/preview",
		middleware.RequirePermission("ops.performance.manage"),
		d.OpsPreviewCacheCleanup)
	perf.POST("/cache/cleanup",
		middleware.RequirePermission("ops.performance.manage"),
		middleware.RateLimit(d.Redis, "ops-cleanup", 6, time.Hour),
		d.OpsCleanupCache)
	if d.Config != nil && d.Config.Ops.EnablePprof {
		perf.GET("/pprof", middleware.RequirePermission("ops.performance.manage"), d.OpsPprof)
		perf.GET("/pprof/:name", middleware.RequirePermission("ops.performance.manage"), d.OpsPprof)
	}

	finAudit := protected.Group("/ops", middleware.RequirePermission("ops.audit.read"))
	finAudit.GET("/audit", middleware.RequirePermission("ops.audit.read"), d.OpsListFinancialAudit)
	finAudit.GET("/audit/:id", middleware.RequirePermission("ops.audit.read"), d.OpsGetFinancialAudit)

	// 系统信息：沿用既有 /system 前缀，避免与 /ops 的日志/性能路由混淆。
	sysInfo := protected.Group("/system", middleware.RequirePermission("ops.system.read"))
	sysInfo.GET("/info", d.OpsSystemInfo)
	sysInfo.GET("/components", d.OpsComponents)
	sysInfo.GET("/nodes", d.OpsNodes)
	sysInfo.DELETE("/nodes/stale",
		middleware.RequirePermission("ops.tasks.read"),
		middleware.RateLimit(d.Redis, "ops-system", 10, time.Minute),
		d.OpsDeleteStaleNodes)
	sysInfo.GET("/tasks", middleware.RequirePermission("ops.tasks.read"), d.OpsListTasks)
	sysInfo.GET("/tasks/:id", middleware.RequirePermission("ops.tasks.read"), d.OpsGetTask)
	sysInfo.GET("/active-tasks", middleware.RequirePermission("ops.tasks.read"), d.OpsActiveTasks)
	sysInfo.GET("/task-runs", middleware.RequirePermission("ops.tasks.read"), d.OpsListTaskRuns)
	sysInfo.DELETE("/task-runs",
		middleware.RequirePermission("ops.tasks.read"),
		middleware.RateLimit(d.Redis, "ops-system", 10, time.Minute),
		d.OpsCleanupTaskRuns)

	// ---------------- 站点内容页（协议 / 公告） ----------------
	//
	// 三层准入与其它后台分组一致：分组上挂 pages.view，写操作各自叠加权限点。
	// 发布权只给 admin（pages.publish）：公告一旦发布即对外生效。
	pages := protected.Group("/pages", middleware.RequirePermission("pages.view"))
	pages.GET("", d.AdminListPages)
	pages.POST("", middleware.RequirePermission("pages.edit"), d.AdminCreatePage)
	pages.GET("/:id", d.AdminGetPage)
	pages.PATCH("/:id", middleware.RequirePermission("pages.edit"), d.AdminUpdatePage)
	pages.POST("/:id/status", middleware.RequirePermission("pages.publish"), d.AdminSetPageStatus)
	pages.POST("/:id/publish", middleware.RequirePermission("pages.publish"), d.AdminPublishPage)
	pages.POST("/:id/revisions/:rev/publish", middleware.RequirePermission("pages.publish"), d.AdminPublishRevision)
	pages.GET("/:id/revisions", d.AdminPageRevisions)
	pages.GET("/:id/revisions/:rev", d.AdminPageRevision)
	pages.DELETE("/:id", middleware.RequirePermission("pages.edit"), d.AdminDeletePage)
	pages.POST("/:id/restore", middleware.RequirePermission("pages.edit"), d.AdminRestorePage)
}
