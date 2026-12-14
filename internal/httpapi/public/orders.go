package public

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// registerOrders 挂载购买、用户订单与支付回调。
func registerOrders(g *gin.RouterGroup, d api.Deps) {
	g.GET("/me/orders", middleware.RequireSession(), d.MyOrders)
	g.GET("/me/orders/:number", middleware.RequireSession(), d.MyOrder)
	g.POST("/me/orders/:number/cancel", middleware.RequireSession(), d.CancelOrder)

	// 网关回调必须公开：网关服务器直连，没有用户会话。
	g.POST("/payment/:gateway/notify", d.PaymentNotify)
	// 微信退款结果通知（异步退款最终状态回填）。
	g.POST("/payment/wechat/refund-notify", d.WechatRefundNotify)
	// 微信 Native 扫码收银台与状态轮询（JSON；页面由前端 /pay/wechat 渲染）。
	g.GET("/payment/wechat/checkout", middleware.RequireSession(), d.WechatCheckout)
	g.GET("/payment/wechat/status", middleware.RequireSession(), d.WechatStatus)
	// 模拟网关的收银台数据与支付提交（仅 mock 启用时可达；页面由前端 /pay/mock 渲染）。
	g.GET("/payment/mock/checkout", d.MockCheckout)
	g.POST("/payment/mock/pay", d.MockPay)

	// 推广与收益
	g.GET("/me/referral", middleware.RequireSession(), d.MyReferral)
	g.GET("/me/commissions", middleware.RequireSession(), d.MyCommissions)
	g.GET("/me/withdrawals", middleware.RequireSession(), d.MyWithdrawals)
	g.POST("/me/withdrawals", middleware.RequireSession(), d.CreateWithdrawal)

	// 工单、举报、认证
	g.GET("/ticket/types", d.TicketTypes)
	g.GET("/me/tickets", middleware.RequireSession(), d.MyTickets)
	g.POST("/me/tickets", middleware.RequireSession(), d.CreateTicket)
	g.GET("/me/tickets/:id", middleware.RequireSession(), d.MyTicket)
	g.POST("/me/tickets/:id/reply", middleware.RequireSession(), d.ReplyTicket)
	g.POST("/me/tickets/:id/urge", middleware.RequireSession(), d.UrgeTicket)
	g.POST("/reports", middleware.RequireSession(), d.SubmitReport)
	g.GET("/me/identity", middleware.RequireSession(), d.MyIdentity)
	g.POST("/me/identity", middleware.RequireSession(), d.SubmitIdentity)

}
