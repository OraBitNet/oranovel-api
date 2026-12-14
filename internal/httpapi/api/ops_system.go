package api

import (
	"context"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
	"git.orabit.net/orabit/oranovel-api/migrations"
)

// OpsSystemInfo 系统基本信息。
//
// GET /admin/system/info
func (d *Deps) OpsSystemInfo(c *gin.Context) {
	out := gin.H{
		"version":    versionOf(d),
		"go_version": runtime.Version(),
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
		"pid":        os.Getpid(),
		"started_at": processStart().UTC(),
		"uptime_sec": int64(time.Since(processStart()).Seconds()),
		"env":        envOf(d),
		"num_cpu":    runtime.NumCPU(),
		"goroutines": runtime.NumGoroutine(),
	}
	if d.Config != nil {
		out["node_type"] = d.Config.NodeType
		out["site_name"] = d.Config.SiteName
		out["site_url"] = d.Config.SiteURL
		// 敏感配置一律不返回：DSN、SecretKey、支付密钥、S3 凭据。
		out["timezone"] = d.Config.Timezone
	}
	// 存储驱动可能在后台改过，报告当前实际生效的那个而不是启动时的环境变量。
	if drv := d.currentStorage(); drv != nil {
		out["storage_driver"] = drv.Name()
	} else if d.Config != nil {
		out["storage_driver"] = d.Config.Storage.Driver
	}
	if d.Ops != nil {
		self := d.Ops.Nodes.Self()
		out["instance"] = self
		out["ops"] = gin.H{
			"log_ring_capacity": ringCapacity(d),
			"log_ring_used":     ringUsed(d),
			"history_points":    d.Ops.History.Len(),
			"tasklog_enabled":   d.Ops.Tasks.Enabled(),
			"pprof_enabled":     d.Config != nil && d.Config.Ops.EnablePprof,
		}
	}
	httpx.OK(c, out, "")
}

// OpsComponents 组件健康状态。
//
// GET /admin/system/components
func (d *Deps) OpsComponents(c *gin.Context) {
	ctx, cancel := opsCtx(c)
	defer cancel()

	items := []gin.H{
		componentDB(ctx, d),
		componentRedis(ctx, d),
		componentAsynq(ctx, d),
		componentStorage(ctx, d),
		componentSearch(ctx, d),
		componentSchema(ctx, d),
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// OpsNodes 节点列表（单实例优先，多实例经 Redis 心跳发现）。
//
// GET /admin/system/nodes
func (d *Deps) OpsNodes(c *gin.Context) {
	if d.Ops == nil || d.Ops.Nodes == nil {
		httpx.OK(c, gin.H{"items": []any{}, "multi_instance": false}, "")
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	items := d.Ops.Nodes.List(ctx)
	stale := 0
	for _, item := range items {
		if item.Status == "stale" {
			stale++
		}
	}
	httpx.OK(c, gin.H{
		"items": items, "multi_instance": len(items) > 1,
		"stale_count": stale,
		"self_id":     d.Ops.Nodes.Self().ID,
	}, "")
}

// OpsDeleteStaleNodes 清理心跳过期的节点记录。
//
// DELETE /admin/system/nodes/stale
func (d *Deps) OpsDeleteStaleNodes(c *gin.Context) {
	if d.Ops == nil || d.Ops.Nodes == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	n, err := d.Ops.Nodes.DeleteStale(ctx)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"deleted": n}, "已清理离线实例")
}

// OpsActiveTasks 尚未结束的任务（排队、执行中、定时、重试）。
//
// GET /admin/system/active-tasks?limit=50&queue=default
//
// queue 为空时汇总全部队列；指定后只返回该队列，用于从队列行下钻。
func (d *Deps) OpsActiveTasks(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	limit := parsePositiveInt(c.Query("limit"), 50, 1, 100)
	queue := strings.TrimSpace(c.Query("queue"))
	httpx.OK(c, d.Ops.ActiveTasks(ctx, queue, limit), "")
}

// OpsListTaskRuns 任务执行历史（分页、可筛选）。
//
// GET /admin/system/task-runs?type=&status=&from=&to=&page=&page_size=
func (d *Deps) OpsListTaskRuns(c *gin.Context) {
	if d.Ops == nil || !d.Ops.TaskRuns().Enabled() {
		httpx.Fail(c, opsUnavailable())
		return
	}
	f, err := parseTaskRunFilter(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	items, total, err := d.Ops.TaskRuns().List(ctx, f)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	types, err := d.Ops.TaskRuns().Types(ctx)
	if err != nil {
		d.Log.Warn("读取任务类型失败", "err", err)
		types = []string{}
	}
	httpx.OK(c, gin.H{
		"page": httpx.NewPage(items, total, f.Page, f.PageSize), "types": types,
	}, "")
}

// OpsCleanupTaskRuns 按筛选条件清理已完成的任务历史。
//
// DELETE /admin/system/task-runs?type=&status=&from=&to=
func (d *Deps) OpsCleanupTaskRuns(c *gin.Context) {
	if d.Ops == nil || !d.Ops.TaskRuns().Enabled() {
		httpx.Fail(c, opsUnavailable())
		return
	}
	f, err := parseTaskRunFilter(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	n, err := d.Ops.TaskRuns().Delete(ctx, f)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"deleted": n}, "任务历史已清理")
}

// parseTaskRunFilter 解析历史列表与清理共用的筛选参数。
func parseTaskRunFilter(c *gin.Context) (ops.TaskRunFilter, error) {
	page, pageSize := httpx.Paginate(c)
	f := ops.TaskRunFilter{Page: page, PageSize: pageSize}
	if v := c.Query("type"); v != "" {
		f.Type = v
	}
	if v := c.Query("status"); v != "" {
		if !ops.ValidTaskRunStatus(v) {
			return f, httpx.BadRequest("invalid_status", "任务状态无效：可选 running / success / failure")
		}
		f.Status = v
	}
	if v := c.Query("from"); v != "" {
		t, err := parseTimeParam(v)
		if err != nil {
			return f, httpx.BadRequest("invalid_from", "from 时间格式无效")
		}
		f.From = t
	}
	if v := c.Query("to"); v != "" {
		t, err := parseTimeParam(v)
		if err != nil {
			return f, httpx.BadRequest("invalid_to", "to 时间格式无效")
		}
		f.To = t
	}
	return f, nil
}

// OpsListTasks 后台任务概览。
//
// GET /admin/system/tasks?limit=100
func (d *Deps) OpsListTasks(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	limit := parsePositiveInt(c.Query("limit"), 100, 1, 500)

	queues := d.Ops.Queues(ctx)
	events, err := d.Ops.Tasks.List(ctx, limit)
	if err != nil {
		d.Log.Warn("读取任务日志失败", "err", err)
	}
	httpx.OK(c, gin.H{
		"queues":          queues,
		"events":          events,
		"tasklog_enabled": d.Ops.Tasks.Enabled(),
	}, "")
}

// OpsGetTask 单任务详情。
//
// GET /admin/system/tasks/:id?queue=default
func (d *Deps) OpsGetTask(c *gin.Context) {
	if d.Ops == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	id := c.Param("id")
	if id == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "任务 id 无效"))
		return
	}
	queue := c.DefaultQuery("queue", "default")
	ctx, cancel := opsCtx(c)
	defer cancel()

	out := gin.H{"id": id, "queue": queue}
	events, err := d.Ops.Tasks.Find(ctx, id, 200)
	if err == nil {
		out["events"] = events
	}
	httpx.OK(c, out, "")
}

// ---- 组件构造 ----

func componentDB(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "database", "label": "PostgreSQL", "status": "unknown"}
	if d.DB == nil {
		item["status"] = "unhealthy"
		item["detail"] = "数据库未连接"
		return item
	}
	start := time.Now()
	err := d.DB.WithContext(ctx).Exec("SELECT 1").Error
	latency := time.Since(start).Milliseconds()
	item["latency_ms"] = latency
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	item["status"] = "healthy"
	item["detail"] = ""
	if d.Ops != nil {
		conns := d.Ops.DBStats.Connections()
		if conns.Available && conns.MaxOpen > 0 && conns.UtilizationPct > 90 {
			item["status"] = "degraded"
			item["detail"] = "连接池使用率超过 90%"
		}
	}
	return item
}

func componentRedis(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "redis", "label": "Redis", "status": "unknown"}
	if d.Redis == nil {
		item["status"] = "unhealthy"
		item["detail"] = "未配置 Redis"
		return item
	}
	start := time.Now()
	err := d.Redis.Ping(ctx).Err()
	item["latency_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	item["status"] = "healthy"
	return item
}

func componentAsynq(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "asynq", "label": "Asynq 队列", "status": "unknown"}
	if d.Ops == nil {
		item["detail"] = "运维中心未启用"
		return item
	}
	snap := d.Ops.Queues(ctx)
	// 健康判定由 ops 服务统一给出（diagnoseQueues），这里不再重复推导：
	// 两处各写一遍，条件迟早会对不上。
	status := snap.Health.Status
	if status == "" {
		status = "unknown"
	}
	item["status"] = status
	if snap.Health.Reason != "" {
		item["detail"] = snap.Health.Reason
	}
	item["workers"] = len(snap.Workers)
	item["pending"] = snap.TotalPending
	return item
}

// componentStorage 对存储驱动做真实探测（本地目录可写 / S3 桶可达）。
func componentStorage(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "storage", "label": "文件存储", "status": "unknown"}
	drv := d.currentStorage()
	// 装配失败：S3 凭据错误或本地目录不可创建都会走到这里。
	if drv == nil {
		item["status"] = "unhealthy"
		item["detail"] = "存储驱动未初始化"
		return item
	}
	start := time.Now()
	err := storage.Probe(ctx, drv)
	item["latency_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	item["status"] = "healthy"
	return item
}

// currentStorage 返回当前私有驱动：优先取 Resolver（后台改配置后已重建），
// 其次回落启动时装配的实例。
func (d *Deps) currentStorage() storage.Driver {
	if d.StorageResolver != nil {
		if drv := d.StorageResolver.Private(); drv != nil {
			return drv
		}
	}
	return d.Storage
}

// componentSearch 报告 MeiliSearch 状态。
//
// 三种结果分开表达：未配置是 disabled（搜索回落 PostgreSQL，属正常状态），
// 配置了但探测失败是 unhealthy，探测通过是 healthy。
func componentSearch(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "search", "label": "MeiliSearch", "status": "unknown"}
	if d.Search == nil {
		item["status"] = "disabled"
		item["detail"] = "未启用，搜索回落 PostgreSQL"
		return item
	}
	host, prefix := d.Search.Endpoint(ctx)
	if host != "" {
		item["index_prefix"] = prefix
	}
	configured, latency, err := d.Search.Status(ctx)
	if !configured {
		item["status"] = "disabled"
		item["detail"] = "未配置，搜索回落 PostgreSQL"
		return item
	}
	item["latency_ms"] = latency.Milliseconds()
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	item["status"] = "healthy"
	item["detail"] = "全文检索已接管"
	return item
}

// componentSchema 报告迁移版本与待执行数量。
func componentSchema(ctx context.Context, d *Deps) gin.H {
	item := gin.H{"key": "schema", "label": "数据库结构", "status": "unknown"}
	if d.DB == nil {
		item["status"] = "unhealthy"
		item["detail"] = "数据库未连接"
		return item
	}
	sqlDB, err := d.DB.DB()
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	ver, pending, err := migrations.Status(ctx, sqlDB)
	if err != nil {
		item["status"] = "unhealthy"
		item["detail"] = err.Error()
		return item
	}
	item["version"] = ver
	item["pending"] = pending
	if pending > 0 {
		item["status"] = "degraded"
		item["detail"] = "存在待执行迁移"
	} else {
		item["status"] = "healthy"
	}
	return item
}

func ringUsed(d *Deps) int {
	if d.Ops == nil || d.Ops.Ring == nil {
		return 0
	}
	return d.Ops.Ring.Len()
}

func jobNames(jobs []contract.JobSpec) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Task)
	}
	return out
}
