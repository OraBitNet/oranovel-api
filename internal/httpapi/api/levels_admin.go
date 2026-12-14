package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/level"
)

// levelService 返回等级服务。
func (d *Deps) levelService() *level.Service { return d.Levels }

// AdminListUserLevels 用户等级/经验列表。
//
// GET /admin/levels?q=&page=&size=
func (d *Deps) AdminListUserLevels(c *gin.Context) {
	svc := d.levelService()
	if svc == nil || d.DB == nil {
		httpx.OK(c, gin.H{"items": []any{}, "total": 0}, "")
		return
	}
	page, size := httpx.Paginate(c)
	q := d.DB.WithContext(c.Request.Context()).Table("user_levels ul").
		Select("ul.user_id, ul.exp, ul.level, u.username, u.display_name, u.email").
		Joins("LEFT JOIN users u ON u.id = ul.user_id")
	if kw := c.Query("q"); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("u.username ILIKE ? OR u.display_name ILIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	items := []map[string]any{}
	if err := q.Order("ul.level DESC, ul.exp DESC").Offset((page - 1) * size).Limit(size).
		Scan(&items).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminAwardUserLevel 手动发放经验/积分并重算等级。
//
// POST /admin/levels/:user_id/award {exp, points, reason}
func (d *Deps) AdminAwardUserLevel(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	userID, ok := parseID(c.Param("user_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Exp    int64  `json:"exp"`
		Points int64  `json:"points"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || (body.Exp == 0 && body.Points == 0) {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "经验或积分必填"))
		return
	}
	if body.Reason == "" {
		body.Reason = "admin_grant"
	}
	// 手动发放使用时间戳作为幂等键（每次都是一次新的发放）。
	res, err := svc.Award(c.Request.Context(), level.AwardInput{
		UserID: userID, Reason: body.Reason, RefType: "admin", RefID: middleware.UserID(c),
		RefKey: "admin-" + itoa64(nowUnixNano()), Exp: body.Exp, Points: body.Points,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "levels.award", "user", c.Param("user_id"), map[string]any{"exp": body.Exp, "points": body.Points})
	httpx.OK(c, res, "已发放")
}

// AdminListUserBadges 用户已获得的勋章。
func (d *Deps) AdminListUserBadges(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	userID, ok := parseID(c.Param("user_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	items, err := svc.BadgesOf(c.Request.Context(), userID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminGrantUserBadge 手动授勋。
func (d *Deps) AdminGrantUserBadge(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	userID, ok := parseID(c.Param("user_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		BadgeID int64 `json:"badge_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.BadgeID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请选择勋章"))
		return
	}
	if err := svc.GrantBadge(c.Request.Context(), userID, body.BadgeID, middleware.UserID(c)); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "badges.grant", "user", c.Param("user_id"), map[string]any{"badge_id": body.BadgeID})
	httpx.OK(c, nil, "已授勋")
}

// AdminRevokeUserBadge 撤销勋章。
func (d *Deps) AdminRevokeUserBadge(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	userID, ok := parseID(c.Param("user_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	badgeID, ok := parseID(c.Param("badge_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "勋章 id 无效"))
		return
	}
	if err := svc.RevokeBadge(c.Request.Context(), userID, badgeID); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "badges.revoke", "user", c.Param("user_id"), map[string]any{"badge_id": badgeID})
	httpx.OK(c, nil, "已撤销")
}

// AdminListBadges 勋章定义列表。
func (d *Deps) AdminListBadges(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.OK(c, gin.H{"items": []any{}}, "")
		return
	}
	items, err := svc.ListBadges(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminSaveBadge 新建/更新勋章。
func (d *Deps) AdminSaveBadge(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	var in level.Badge
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	badge, err := svc.SaveBadge(c.Request.Context(), in)
	if err != nil {
		// 参数与指标校验失败是调用方的问题，返回 400 让后台把错误落在表单上，
		// 而不是一个看起来像服务端崩溃的 500。
		httpx.Fail(c, httpx.BadRequest("invalid_badge", err.Error()))
		return
	}
	d.audit(c, "badges.save", "badge", itoa64(badge.ID), nil)
	httpx.OK(c, gin.H{"badge": badge}, "已保存")
}

// AdminDeleteBadge 删除勋章定义。
func (d *Deps) AdminDeleteBadge(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := svc.DeleteBadge(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "badges.delete", "badge", c.Param("id"), nil)
	httpx.OK(c, nil, "已删除")
}

// itoa64 是 api 包内的整数转字符串（与模块内同名函数互不影响）。
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// nowUnixNano 返回当前纳秒时间戳（手动发放的幂等键）。
func nowUnixNano() int64 { return time.Now().UnixNano() }

// AdminReorderBadges 按拖拽后的顺序重写勋章 sort。
//
// POST /admin/badges/reorder
// body: {"ids":[3,1,2]}
func (d *Deps) AdminReorderBadges(c *gin.Context) {
	svc := d.levelService()
	if svc == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "等级服务不可用", nil))
		return
	}
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.IDs) == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := svc.ReorderBadges(c.Request.Context(), body.IDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "顺序已保存")
}
