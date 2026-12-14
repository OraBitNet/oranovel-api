package public

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// registerVip 挂载会员套餐与购买接口。
func registerVip(g *gin.RouterGroup, d api.Deps) {
	g.GET("/vip/plans", d.VipPlans)
	g.GET("/me/vip", middleware.RequireSession(), d.MyVip)
	g.POST("/me/vip/purchase", middleware.RequireSession(), d.PurchaseVip)
}
