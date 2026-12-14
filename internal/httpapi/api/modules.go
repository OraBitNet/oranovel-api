package api

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/membership"
)

// 本文件只保留会员套餐维护。模块的启用状态不再由后台改写：
// 装配集合在 cmd/jio 里固定，模块列表在「系统运维 → 系统信息」只读展示。

// AdminListMembershipPlans 会员套餐列表（后台，含停用）。
//
// GET /admin/membership/plans
func (d *Deps) AdminListMembershipPlans(c *gin.Context) {
	if d.Membership == nil {
		httpx.OK(c, gin.H{"items": []any{}}, "")
		return
	}
	items, err := d.Membership.AllPlans(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminCreateMembershipPlan 新建会员套餐。
func (d *Deps) AdminCreateMembershipPlan(c *gin.Context) {
	if d.Membership == nil {
		httpx.Fail(c, httpx.New(503, "membership_unavailable", "会员服务不可用", nil))
		return
	}
	var in membership.PlanInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	p, err := d.Membership.CreatePlan(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "membership.plan.create", "membership_plan", strconv.FormatInt(int64(in.Level), 10), map[string]any{"id": p.ID})
	httpx.OK(c, gin.H{"plan": p}, "已创建")
}

// AdminUpdateMembershipPlan 更新会员套餐。
func (d *Deps) AdminUpdateMembershipPlan(c *gin.Context) {
	if d.Membership == nil {
		httpx.Fail(c, httpx.New(503, "membership_unavailable", "会员服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in membership.PlanInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	p, err := d.Membership.UpdatePlan(c.Request.Context(), id, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "membership.plan.update", "membership_plan", strconv.FormatInt(p.ID, 10), nil)
	httpx.OK(c, gin.H{"plan": p}, "已保存")
}

// AdminDeleteMembershipPlan 删除会员套餐。
//
// DELETE /admin/membership/plans/:id
func (d *Deps) AdminDeleteMembershipPlan(c *gin.Context) {
	if d.Membership == nil {
		httpx.Fail(c, httpx.New(503, "membership_unavailable", "会员服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Membership.DeletePlan(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "membership.plan.delete", "membership_plan", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "已删除")
}

// AdminReorderMembershipPlans 按拖拽后的顺序重写套餐 sort。
//
// POST /admin/membership/plans/reorder
// body: {"ids":[3,1,2]}
func (d *Deps) AdminReorderMembershipPlans(c *gin.Context) {
	if d.Membership == nil {
		httpx.Fail(c, httpx.New(503, "membership_unavailable", "会员服务不可用", nil))
		return
	}
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.IDs) == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Membership.Reorder(c.Request.Context(), body.IDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "membership.plan.reorder", "membership_plan", "", map[string]any{"ids": body.IDs})
	httpx.OK(c, nil, "顺序已保存")
}
