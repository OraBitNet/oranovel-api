package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
)

// OpsPerformanceOverview 返回五个区域的聚合快照。
//
// GET /admin/ops/performance/overview
func (d *Deps) OpsPerformanceOverview(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()

	httpx.OK(c, gin.H{
		"host":    d.Ops.Host(),
		"runtime": ops.CollectRuntime(),
		"http":    d.Ops.HTTP.Global(),
		"database": gin.H{
			"connections": d.Ops.DBStats.Connections(),
			"queries":     d.Ops.DBStats.Queries(),
		},
		"redis": d.Ops.Redis(ctx),
		// 队列不放进 overview：它由 /ops/performance/queues 单独提供，并额外要求
		// ops.tasks.read。若在这里顺带返回，那层权限就被绕过了。
		"thresholds":       d.Ops.Thresholds(ctx),
		"sampling_enabled": d.Ops.SamplingEnabled(ctx),
		"server": gin.H{
			"started_at": d.Ops.StartedAt().UTC(),
			"uptime_sec": int64(time.Since(d.Ops.StartedAt()).Seconds()),
			"version":    versionOf(d),
			"env":        envOf(d),
		},
	}, "")
}

// OpsGetPerformanceSettings 读取性能监控设置。
//
// GET /admin/ops/performance/settings
func (d *Deps) OpsGetPerformanceSettings(c *gin.Context) {
	if d.Setting == nil || d.Schema == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	data, sec, err := d.Setting.Section(c.Request.Context(), "ops", "performance", true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"data": data, "schema": sectionEnvelope("ops", sec),
		"payload": gin.H{
			"domain": "ops", "section": "performance", "version": sec.Version,
		},
	}, "")
}

// OpsSavePerformanceSettings 保存性能监控设置。
//
// PUT /admin/ops/performance/settings {data}
func (d *Deps) OpsSavePerformanceSettings(c *gin.Context) {
	if d.Setting == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Data == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	values, err := d.Setting.SaveSection(c.Request.Context(), "ops", "performance", body.Data, nil, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "ops.performance.settings.save", "ops_setting", "performance", map[string]any{
		"keys": mapKeys(values),
	})
	httpx.OK(c, gin.H{"data": ops.RedactMap(values)}, "已保存")
}

// OpsRuntimeStats Go Runtime 指标。
//
// GET /admin/ops/performance/runtime
func (d *Deps) OpsRuntimeStats(c *gin.Context) {
	httpx.OK(c, ops.CollectRuntime(), "")
}

// OpsHTTPStats HTTP 指标（全局 + 路由明细）。
//
// GET /admin/ops/performance/http?limit=50
func (d *Deps) OpsHTTPStats(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	limit := parsePositiveInt(c.Query("limit"), 50, 1, 200)
	routes := d.Ops.HTTP.Snapshot()
	if len(routes) > limit {
		routes = routes[:limit]
	}
	httpx.OK(c, gin.H{"global": d.Ops.HTTP.Global(), "routes": routes}, "")
}

// OpsDatabaseStats PostgreSQL 连接池与查询统计。
//
// GET /admin/ops/performance/database
func (d *Deps) OpsDatabaseStats(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	httpx.OK(c, gin.H{
		"connections": d.Ops.DBStats.Connections(),
		"queries":     d.Ops.DBStats.Queries(),
	}, "")
}

// OpsRedisStats Redis 健康与容量。
//
// GET /admin/ops/performance/redis
func (d *Deps) OpsRedisStats(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	httpx.OK(c, d.Ops.Redis(ctx), "")
}

// OpsQueueStats Asynq 队列、worker 与调度器。
//
// GET /admin/ops/performance/queues
func (d *Deps) OpsQueueStats(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	httpx.OK(c, d.Ops.Queues(ctx), "")
}

// OpsQueueHistory 单个队列的历史趋势点（每分钟一个，最多 24 小时）。
//
// GET /admin/ops/performance/queues/:queue/history?limit=240
//
// 读接口走 ops.tasks.read：能看队列快照的人就应能看它的历史。
// 队列名先过 ops 的合法字符校验，避免拿任意字符串去拼 Redis 键。
func (d *Deps) OpsQueueHistory(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	queue := strings.TrimSpace(c.Param("queue"))
	if err := ops.ValidateQueueName(queue); err != nil {
		httpx.Fail(c, err)
		return
	}
	limit := parsePositiveInt(c.Query("limit"), 240, 1, 1440)
	ctx, cancel := opsCtx(c)
	defer cancel()
	points, err := d.Ops.QueueHistory(ctx, queue, limit)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"queue":            queue,
		"interval_seconds": 60,
		"max_points":       1440,
		"points":           points,
	}, "")
}

// OpsHistory 历史趋势。
//
// GET /admin/ops/performance/history?range=5m|15m|1h|24h
func (d *Deps) OpsHistory(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	minutes := rangeToMinutes(c.Query("range"))
	points := d.Ops.History.Range(minutes)
	httpx.OK(c, gin.H{
		"range":            c.DefaultQuery("range", "1h"),
		"interval_seconds": 60,
		"minutes":          minutes,
		"points":           points,
	}, "")
}

// OpsResetStats 清空统计（HTTP、DB、历史）。
//
// POST /admin/ops/performance/reset
func (d *Deps) OpsResetStats(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	d.Ops.ResetStatistics()
	d.audit(c, "ops.performance.reset", "ops", "statistics", nil)
	httpx.OK(c, gin.H{"reset": true}, "统计已重置")
}

// OpsForceGC 手动触发 GC。
//
// POST /admin/ops/performance/gc
func (d *Deps) OpsForceGC(c *gin.Context) {
	res := ops.ForceGC()
	d.audit(c, "ops.performance.gc", "ops", "runtime", map[string]any{
		"freed_mb": res["freed_mb"], "duration_ms": res["duration_ms"],
	})
	httpx.OK(c, res, "GC 已执行")
}

// OpsPreviewCacheCleanup 预览缓存清理影响范围。
//
// POST /admin/ops/performance/cache/preview {prefixes: []string}
func (d *Deps) OpsPreviewCacheCleanup(c *gin.Context) {
	if d.CacheCleaner == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	var body struct {
		Prefixes []string `json:"prefixes"`
	}
	_ = c.ShouldBindJSON(&body)
	ctx, cancel := opsCtx(c)
	defer cancel()
	res, err := d.CacheCleaner.Preview(ctx, body.Prefixes)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("cleanup_rejected", err.Error()))
		return
	}
	httpx.OK(c, gin.H{"preview": res, "allowed_prefixes": ops.AllowedPrefixes()}, "")
}

// OpsCleanupCache 清理白名单内缓存。
//
// POST /admin/ops/performance/cache/cleanup {prefixes: []string}
func (d *Deps) OpsCleanupCache(c *gin.Context) {
	if d.CacheCleaner == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	var body struct {
		Prefixes []string `json:"prefixes"`
	}
	_ = c.ShouldBindJSON(&body)
	ctx, cancel := opsCtx(c)
	defer cancel()
	res, err := d.CacheCleaner.Clean(ctx, body.Prefixes)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("cleanup_rejected", err.Error()))
		return
	}
	d.audit(c, "ops.performance.cache.cleanup", "redis", "cache", map[string]any{
		"deleted": res.Total, "prefixes": res.Prefixes,
	})
	httpx.OK(c, res, "缓存已清理")
}

// OpsPprof 是受保护的 pprof 入口（仅当 ORANOVEL_OPS_ENABLE_PPROF=true 时挂载）。
//
// 这里只提供索引与常用 profile；不暴露 cmdline 等含敏感参数的类型。
func (d *Deps) OpsPprof(c *gin.Context) {
	if d.Config == nil || !d.Config.Ops.EnablePprof {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "pprof 未启用", nil))
		return
	}
	name := c.Param("name")
	switch name {
	case "", "index":
		c.JSON(http.StatusOK, gin.H{
			"enabled": true,
			"profiles": []string{
				"goroutine", "heap", "allocs", "threadcreate", "block", "mutex", "trace",
			},
			"seconds": "支持 ?seconds=N（trace/block/mutex），默认 5",
		})
		return
	case "goroutine", "heap", "allocs", "threadcreate", "block", "mutex", "trace":
		seconds := parsePositiveInt(c.Query("seconds"), 5, 1, 30)
		d.audit(c, "ops.pprof.view", "pprof", name, map[string]any{"seconds": seconds})
		servePprofProfile(c, name, seconds)
		return
	default:
		// 明确拒绝 cmdline/profile/symbol 等可能泄露信息的端点。
		httpx.Fail(c, httpx.NotFound("不支持的 profile 类型"))
	}
}

// rangeToMinutes 把前端 range 参数转成分钟数。
func rangeToMinutes(v string) int {
	switch v {
	case "5m":
		return 5
	case "15m":
		return 15
	case "1h":
		return 60
	case "6h":
		return 360
	case "24h":
		return 1440
	default:
		return 60
	}
}

func versionOf(d *Deps) string {
	if d.Config == nil {
		return ""
	}
	return d.Config.Version
}

func envOf(d *Deps) string {
	if d.Config == nil {
		return ""
	}
	return d.Config.Env
}
