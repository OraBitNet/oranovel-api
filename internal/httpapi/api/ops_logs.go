package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
)

// opsUnavailable 是运维中心未装配时的统一错误。
func opsUnavailable() *httpx.APIError {
	return httpx.New(http.StatusServiceUnavailable, "ops_unavailable", "运维中心未启用", nil)
}

// 所有 ops 查询使用统一的短超时：监控接口绝不允许拖住请求。
const opsQueryTimeout = 5 * time.Second

func opsCtx(c *gin.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(c.Request.Context(), opsQueryTimeout)
}

// OpsListLogs 统一日志列表。
//
// GET /admin/ops/logs?category=&severity=&action=&actor_id=&request_id=&business_id=&keyword=&from=&to=&page=&page_size=
func (d *Deps) OpsListLogs(c *gin.Context) {
	if d.LogQuerier == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	f, err := parseLogFilter(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	page, err := d.LogQuerier.Query(ctx, f)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, page, "")
}

// OpsListFinancialAudit 资金审计列表（只读资金事实表）。
//
// GET /admin/ops/audit?...（参数同日志列表，category 固定为 financial）
func (d *Deps) OpsListFinancialAudit(c *gin.Context) {
	if d.LogQuerier == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	f, err := parseLogFilter(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	f.Category = ops.CategoryFinancial
	ctx, cancel := opsCtx(c)
	defer cancel()
	page, err := d.LogQuerier.Query(ctx, f)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, page, "")
}

// OpsGetFinancialAudit 资金流水详情（含分录）。
//
// GET /admin/ops/audit/:id
func (d *Deps) OpsGetFinancialAudit(c *gin.Context) {
	if d.LogQuerier == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	item, ok, err := d.LogQuerier.Get(ctx, ops.CategoryFinancial, c.Param("id"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !ok {
		httpx.Fail(c, httpx.NotFound("资金流水不存在"))
		return
	}
	httpx.OK(c, item, "")
}

// OpsGetLog 日志详情。
//
// GET /admin/ops/logs/:id?category=operation
func (d *Deps) OpsGetLog(c *gin.Context) {
	if d.LogQuerier == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	category := c.Query("category")
	if category == "" {
		httpx.Fail(c, httpx.BadRequest("category_required", "必须指定日志分类 category"))
		return
	}
	if !ops.ValidCategory(category) {
		httpx.Fail(c, httpx.BadRequest("invalid_category", "日志分类无效"))
		return
	}
	ctx, cancel := opsCtx(c)
	defer cancel()
	item, ok, err := d.LogQuerier.Get(ctx, category, c.Param("id"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !ok {
		httpx.Fail(c, httpx.NotFound("日志不存在或已被清理"))
		return
	}
	httpx.OK(c, item, "")
}

// OpsLogStatistics 最近窗口内的分类/级别计数。
//
// GET /admin/ops/logs/statistics?hours=24
func (d *Deps) OpsLogStatistics(c *gin.Context) {
	if d.LogQuerier == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	hours := parsePositiveInt(c.Query("hours"), 24, 1, 720)
	ctx, cancel := opsCtx(c)
	defer cancel()
	stats, err := d.LogQuerier.Statistics(ctx, time.Now().Add(-time.Duration(hours)*time.Hour))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"hours": hours, "stats": stats}, "")
}

// OpsExportLogs 导出 CSV。
//
// GET /admin/ops/logs/export?...（参数同列表接口）
func (d *Deps) OpsExportLogs(c *gin.Context) {
	if d.Exporter == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	f, err := parseLogFilter(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()

	// 先校验范围，避免开始写响应后才报错（那时已经无法返回 JSON 错误）。
	if _, err := d.Exporter.Validate(f); err != nil {
		httpx.Fail(c, httpx.New(http.StatusUnprocessableEntity, "export_range_too_large",
			"导出时间范围超过限制，请缩小范围", gin.H{"max_days": d.Config.Ops.ExportMaxDays}))
		return
	}

	filename := fmt.Sprintf("oranovel-logs-%s.csv", time.Now().Format("20060102-150405"))
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Header("Cache-Control", "no-store")

	// UTF-8 BOM：Excel 打开中文 CSV 不乱码。
	if _, err := c.Writer.Write([]byte("\xEF\xBB\xBF")); err != nil {
		return
	}
	n, err := d.Exporter.Export(ctx, c.Writer, f)
	d.audit(c, "ops.logs.export", "logs", f.Category, map[string]any{
		"rows": n, "from": f.From.Format(time.RFC3339), "to": f.To.Format(time.RFC3339),
	})
	if err != nil {
		// 响应头已发出，只能在日志里留痕，无法再改为 JSON 错误。
		d.Log.Warn("导出日志中断", "rows", n, "err", err)
	}
}

// OpsGetLogSettings 读取日志维护设置。
func (d *Deps) OpsGetLogSettings(c *gin.Context) {
	if d.Setting == nil || d.Schema == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	data, sec, err := d.Setting.Section(c.Request.Context(), "ops", "logs", true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"data": data, "schema": sectionEnvelope("ops", sec),
		"payload": gin.H{
			"domain": "ops", "section": "logs", "version": sec.Version,
			"ring_capacity": ringCapacity(d),
		},
	}, "")
}

// OpsSaveLogSettings 保存日志维护设置。
func (d *Deps) OpsSaveLogSettings(c *gin.Context) {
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
	values, err := d.Setting.SaveSection(c.Request.Context(), "ops", "logs", body.Data, nil, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "ops.log.settings.save", "ops_setting", "logs", map[string]any{
		"keys": mapKeys(values),
	})
	httpx.OK(c, gin.H{"data": ops.RedactMap(values)}, "已保存")
}

// OpsCleanupLogs 分批清理审计日志。
//
// POST /admin/ops/logs/cleanup {category, before, dry_run}
func (d *Deps) OpsCleanupLogs(c *gin.Context) {
	if d.LogCleaner == nil {
		httpx.Fail(c, opsUnavailable())
		return
	}
	var body struct {
		Category string `json:"category"`
		Before   string `json:"before"`
		DryRun   bool   `json:"dry_run"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	before, err := parseTimeParam(body.Before)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_before", "before 必须是 RFC3339 时间"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 120*time.Second)
	defer cancel()
	res, err := d.LogCleaner.Clean(ctx, body.Category, before, body.DryRun)
	if err != nil {
		if errors.Is(err, ops.ErrCleanupForbidden) ||
			errors.Is(err, ops.ErrCleanupNeedsBefore) ||
			errors.Is(err, ops.ErrCleanupFutureCutoff) {
			httpx.Fail(c, httpx.BadRequest("cleanup_rejected", err.Error()))
			return
		}
		httpx.Fail(c, err)
		return
	}
	if !body.DryRun {
		d.audit(c, "ops.logs.cleanup", "audit_logs", res.Category, map[string]any{
			"deleted": res.Deleted, "before": res.Before, "batches": res.Batches,
		})
	}
	httpx.OK(c, res, "日志已清理")
}

// parseLogFilter 从查询参数构造过滤条件。
func parseLogFilter(c *gin.Context) (ops.LogFilter, error) {
	f := ops.LogFilter{
		Category:   c.Query("category"),
		Severity:   c.Query("severity"),
		Action:     c.Query("action"),
		RequestID:  c.Query("request_id"),
		BusinessID: c.Query("business_id"),
		Keyword:    c.Query("keyword"),
		ActorID:    int64Param(c.Query("actor_id")),
		UserID:     int64Param(c.Query("user_id")),
	}
	if f.Category != "" && !ops.ValidCategory(f.Category) {
		return f, httpx.BadRequest("invalid_category", "日志分类无效")
	}
	var err error
	if f.From, err = parseOptionalTime(c.Query("from")); err != nil {
		return f, httpx.BadRequest("invalid_from", "from 必须是 RFC3339 时间")
	}
	if f.To, err = parseOptionalTime(c.Query("to")); err != nil {
		return f, httpx.BadRequest("invalid_to", "to 必须是 RFC3339 时间")
	}
	f.Page, f.PageSize = httpx.Paginate(c)
	return f, nil
}

func parseOptionalTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	return parseTimeParam(v)
}

func parseTimeParam(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, errors.New("empty")
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	// 兼容前端 datetime-local 的 "2006-01-02T15:04" 与纯日期。
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("unsupported time format")
}

func int64Param(v string) int64 {
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func parsePositiveInt(v string, def, min, max int) int {
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func ringCapacity(d *Deps) int {
	if d.Ops == nil || d.Ops.Ring == nil {
		return 0
	}
	return d.Ops.Ring.Capacity()
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
