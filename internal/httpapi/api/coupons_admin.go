package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/coupon"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// couponService 在优惠券服务未装配时返回 503，避免空指针 panic。
func (d *Deps) couponService(c *gin.Context) (*coupon.Service, bool) {
	if d.Coupons == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "优惠券服务不可用", nil))
		return nil, false
	}
	return d.Coupons, true
}

// AdminListCoupons 分页列出优惠券。
//
// GET /admin/coupons?keyword=&status=&page=1&page_size=20
func (d *Deps) AdminListCoupons(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	page, size := httpx.Paginate(c)
	rows, total, err := svc.List(c.Request.Context(), coupon.ListFilter{
		Keyword: c.Query("keyword"), Status: c.Query("status"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(rows, total, page, size), "")
}

// AdminCreateCoupon 新建优惠券。
//
// POST /admin/coupons
func (d *Deps) AdminCreateCoupon(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	var in coupon.CouponInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := svc.Create(c.Request.Context(), in, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "coupon.create", "coupon", strconv.FormatInt(row.ID, 10), map[string]any{"code": row.Code})
	httpx.OK(c, row, "优惠券已创建")
}

// AdminUpdateCoupon 编辑优惠券。
//
// PATCH /admin/coupons/:id
func (d *Deps) AdminUpdateCoupon(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "优惠券无效"))
		return
	}
	var in coupon.CouponInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := svc.Update(c.Request.Context(), id, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "coupon.update", "coupon", strconv.FormatInt(id, 10), map[string]any{"code": row.Code})
	httpx.OK(c, row, "优惠券已保存")
}

// AdminDeleteCoupon 删除优惠券。
//
// DELETE /admin/coupons/:id
func (d *Deps) AdminDeleteCoupon(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "优惠券无效"))
		return
	}
	if err := svc.Delete(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "coupon.delete", "coupon", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "优惠券已删除")
}

// AdminSetCouponStatus 启停优惠券。
//
// POST /admin/coupons/:id/status  body: {"status":"disabled"}
func (d *Deps) AdminSetCouponStatus(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "优惠券无效"))
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := svc.SetStatus(c.Request.Context(), id, body.Status)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "coupon.status", "coupon", strconv.FormatInt(id, 10), map[string]any{"status": row.Status})
	httpx.OK(c, row, "状态已更新")
}

// AdminListCouponUsages 查看某张券的核销记录。
//
// GET /admin/coupons/:id/usages?page=1&page_size=20
func (d *Deps) AdminListCouponUsages(c *gin.Context) {
	svc, ok := d.couponService(c)
	if !ok {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "优惠券无效"))
		return
	}
	page, size := httpx.Paginate(c)
	rows, total, err := svc.Usages(c.Request.Context(), id, page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(rows, total, page, size), "")
}
