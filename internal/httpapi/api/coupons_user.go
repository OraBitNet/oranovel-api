package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/coupon"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// PreviewCoupon 优惠券优惠预览（只读，不占用次数）。
//
// POST /user/me/coupons/preview  body: {"code","product_type","amount_minor"}
func (d *Deps) PreviewCoupon(c *gin.Context) {
	if d.Coupons == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "优惠券服务不可用", nil))
		return
	}
	var body struct {
		Code        string `json:"code"`
		ProductType string `json:"product_type"`
		AmountMinor int64  `json:"amount_minor"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.ProductType == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_product", "商品类型无效"))
		return
	}
	res, err := d.Coupons.Preview(c.Request.Context(), middleware.SessionUserID(c), coupon.PreviewInput{
		Code: body.Code, ProductType: body.ProductType, AmountMinor: body.AmountMinor,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, res, "")
}
