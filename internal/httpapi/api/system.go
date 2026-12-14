package api

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/upgrade"
)

// SystemUpgradeInfo 返回数据库版本与待执行迁移（升级前预检）。
//
// GET /admin/system/upgrade
func (d *Deps) SystemUpgradeInfo(c *gin.Context) {
	sqlDB, err := d.DB.DB()
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	current, pending, err := upgrade.Check(c.Request.Context(), sqlDB)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	installed := ""
	_ = d.DB.WithContext(c.Request.Context()).Raw(
		"SELECT COALESCE(version,'') FROM installs ORDER BY id DESC LIMIT 1").Scan(&installed).Error
	httpx.OK(c, gin.H{
		"binary_version":     d.Config.Version,
		"installed_version":  installed,
		"schema_version":     current,
		"pending_migrations": pending,
		"up_to_date":         pending == 0,
	}, "")
}

// AdminAuditLogs 审计日志列表。
//
// GET /admin/audit-logs?actor_id=&action=&category=&severity=&page=
//
// 这是运维中心上线前就存在的接口，保留原契约；新增的 category/severity 过滤
// 可选，不传时与旧行为完全一致。
func (d *Deps) AdminAuditLogs(c *gin.Context) {
	page, size := httpx.Paginate(c)
	q := d.DB.WithContext(c.Request.Context()).Table("audit_logs")
	if v := c.Query("action"); v != "" {
		q = q.Where("action LIKE ?", v+"%")
	}
	if v := c.Query("actor_id"); v != "" {
		q = q.Where("actor_id = ?", v)
	}
	if v := c.Query("category"); v != "" {
		q = q.Where("category = ?", v)
	}
	if v := c.Query("severity"); v != "" {
		q = q.Where("severity = ?", v)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	items := make([]map[string]any, 0, size)
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// audit 写管理员操作审计日志（category=operation）。失败只记日志，不影响主流程。
func (d *Deps) audit(c *gin.Context, action, targetType, targetID string, payload map[string]any) {
	d.auditEvent(c, AuditEvent{
		Category:   AuditCategoryOperation,
		Severity:   SeverityInfo,
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Payload:    payload,
	})
}

// 审计分类与级别取值。与 00002 迁移中的列约束保持一致。
const (
	AuditCategoryOperation = "operation"
	AuditCategorySecurity  = "security"

	SeverityDebug = "debug"
	SeverityInfo  = "info"
	SeverityWarn  = "warn"
	SeverityError = "error"

	AuditResultSuccess = "success"
	AuditResultFailure = "failure"
)

// AuditEvent 描述一次审计事件。零值字段按默认值补齐。
type AuditEvent struct {
	Category   string
	Severity   string
	Action     string
	TargetType string
	TargetID   string
	Result     string
	Payload    map[string]any
	// ActorID 非 0 时覆盖当前请求用户（登录失败等尚未认证的场景使用）。
	ActorID int64
}

// auditEvent 写入 audit_logs。所有错误只 Warn，绝不影响主流程。
//
// request_id 取自中间件写入的 gin context，便于把审计条目与访问日志对齐。
func (d *Deps) auditEvent(c *gin.Context, ev AuditEvent) {
	if d.DB == nil {
		return
	}
	if ev.Category == "" {
		ev.Category = AuditCategoryOperation
	}
	if ev.Severity == "" {
		ev.Severity = SeverityInfo
	}
	if ev.Result == "" {
		ev.Result = AuditResultSuccess
	}
	if ev.Payload == nil {
		ev.Payload = map[string]any{}
	}

	actor := middleware.UserID(c)
	if ev.ActorID != 0 {
		actor = ev.ActorID
	}

	// audit_logs.target_id / request_id 都是定长 varchar，路径类目标只取文件名并截断。
	targetID := truncateString(ev.TargetID, 64)
	requestID := truncateString(c.GetString(httpx.RequestIDKey), 64)

	err := d.DB.WithContext(context.Background()).Exec(`
		INSERT INTO audit_logs
			(actor_id, action, target_type, target_id, ip, ua, payload,
			 category, severity, request_id, result, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, now())`,
		actor, ev.Action, ev.TargetType, targetID,
		truncateString(c.ClientIP(), 64), truncateString(c.Request.UserAgent(), 255), ev.Payload,
		ev.Category, ev.Severity, requestID, ev.Result).Error
	if err != nil {
		d.Log.Warn("写审计日志失败", "action", ev.Action, "err", err)
	}
}

// truncateString 按字节上限截断，避免多字节字符被切出非法 UTF-8。
func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var processStartedAt = time.Now()

func processStart() time.Time { return processStartedAt }

// SystemUpdateInfo 查询新版本（只访问公开版本接口，无需授权码）。
//
// GET /admin/system/update
func (d *Deps) SystemUpdateInfo(c *gin.Context) {
	if d.Update == nil {
		httpx.OK(c, gin.H{"configured": false, "current_version": d.Config.Version}, "")
		return
	}
	httpx.OK(c, d.Update.Check(c.Request.Context()), "")
}
