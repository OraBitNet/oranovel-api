package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/chargecard"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// chargeCardService 在兑换码服务未装配时返回 503，避免空指针 panic。
func (d *Deps) chargeCardService(c *gin.Context) (*chargecard.Service, bool) {
	if d.ChargeCards == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "兑换码服务不可用", nil))
		return nil, false
	}
	return d.ChargeCards, true
}

// AdminListChargeCards 分页列出兑换码。
//
// GET /admin/charge-cards?status=&type=&batch_id=&keyword=&page=1&page_size=20
func (d *Deps) AdminListChargeCards(c *gin.Context) {
	svc, ok := d.chargeCardService(c)
	if !ok {
		return
	}
	page, size := httpx.Paginate(c)
	rows, total, err := svc.List(c.Request.Context(), chargecard.ListFilter{
		Status: c.Query("status"), Type: c.Query("type"), BatchID: c.Query("batch_id"),
		Keyword: c.Query("keyword"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(rows, total, page, size), "")
}

// AdminCreateChargeCardBatch 批量生成兑换码。明文卡密只在本次返回。
//
// POST /admin/charge-cards/batches
func (d *Deps) AdminCreateChargeCardBatch(c *gin.Context) {
	svc, ok := d.chargeCardService(c)
	if !ok {
		return
	}
	var in chargecard.GenerateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in.CreatedBy = middleware.UserID(c)
	res, err := svc.Generate(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "charge_card.create", "charge_card_batch", res.BatchID,
		map[string]any{"count": len(res.Cards), "type": in.Type})
	// 明文卡密只在本次响应出现，禁止任何中间层缓存。
	c.Header("Cache-Control", "no-store")
	httpx.OK(c, res, "兑换码已生成")
}

// AdminDisableChargeCard 停用兑换码。
//
// POST /admin/charge-cards/:id/disable
func (d *Deps) AdminDisableChargeCard(c *gin.Context) {
	svc, ok := d.chargeCardService(c)
	if !ok {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "卡密无效"))
		return
	}
	row, err := svc.Disable(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "charge_card.disable", "charge_card", strconv.FormatInt(id, 10),
		map[string]any{"card_no": row.CardNo})
	httpx.OK(c, row, "卡密已停用")
}
