package public

import (
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// RegisterUserWrites 挂载读者侧的写接口。
//
// 全部挂在 /api/v1/user 之下；身份由会话 Cookie 判定，因此整组加 RequireSession。
// 资金类端点（解锁、催更、打赏、充值）由 handler 自己要求 Idempotency-Key。
func RegisterUserWrites(g *gin.RouterGroup, d Deps) {
	need := middleware.RequireSession()

	// 账号与钱包。
	g.POST("/me/password", need, d.ChangeMyPassword)
	// 头像：上传后由服务端裁剪压缩，落公开存储，库里只记附件 id。
	g.POST("/me/avatar", need, d.UploadMyAvatar)
	g.DELETE("/me/avatar", need, d.ClearMyAvatar)
	// 通行密钥的绑定与解绑。登录两步在 registerPasskeyLogin（无需会话）。
	d.RegisterPasskey(g.Group("/me"))
	g.GET("/me/wallet", need, d.MyWallet)
	g.GET("/me/bookshelf", need, d.MyBookshelf)
	g.GET("/me/continue-reading", need, d.ContinueReading)
	g.GET("/me/reading-activity", need, d.MyReadingActivity)
	g.GET("/me/notifications", need, d.MyNotificationList)
	g.POST("/me/notifications/read-all", need, d.MarkNotificationsRead)
	g.GET("/me/notifications/badge", need, d.NotificationBadge)
	g.GET("/me/recharge/options", need, d.MyRechargeOptions)
	g.POST("/me/recharge", need, d.CreateRechargeOrder)
	g.GET("/me/recharge/orders/:number", need, d.MyRechargeOrder)
	// 优惠券预览：只读试算，不占用券次数。
	g.POST("/me/coupons/preview", need, d.PreviewCoupon)
	// 卡密兑换：按用户限流，默认每小时 10 次。
	g.POST("/me/redeem", need, middleware.RateLimit(d.Redis, "card-redeem", 10, time.Hour), d.RedeemChargeCard)

	// 作品互动。
	g.PUT("/novels/:id/shelf", need, d.SetNovelShelf)
	g.PUT("/novels/:id/subscribe", need, d.SetNovelAutoSubscribe)
	g.POST("/novels/:id/chapters/:cid/unlock", need, d.UnlockChapter)
	g.POST("/novels/:id/unlock/batch", need, d.UnlockBatch)
	g.POST("/novels/:id/unlock/full", need, d.UnlockFullBook)
	g.GET("/novels/:id/urges", d.ListNovelUrges)
	g.POST("/novels/:id/urges", need, d.CreateUrgeStake)
	g.POST("/novels/:id/urges/:sid/contribute", need, d.ContributeUrge)
	g.POST("/novels/:id/tip", need, d.TipBook)

	// 段评、书评、阅读心跳与听书。
	g.GET("/novels/:id/chapters/:cid/comments", d.ListParaComments)
	g.POST("/novels/:id/chapters/:cid/comments", need, d.CreateParaComment)
	g.POST("/novels/:id/chapters/:cid/comments/:comment_id/like", need, d.LikeParaComment)
	g.POST("/novels/:id/chapters/:cid/comments/:comment_id/author-like", need, d.SetCommentAuthorLike)
	g.POST("/novels/:id/chapters/:cid/heartbeat", need, d.HeartbeatRead)
	g.GET("/novels/:id/reviews/mine", need, d.MyNovelReview)
	g.POST("/novels/:id/reviews", need, d.CreateNovelReview)
	g.POST("/novels/:id/chapters/:cid/tts", need, d.RequestChapterAudio)
	// 听书音频出口。不加 RequireSession：权限与正文一致（四级付费墙），
	// 匿名访客读免费章节时也应能听，加会话门禁会把免费内容也挡在外面。
	g.GET("/novels/:id/chapters/:cid/audio", d.ChapterAudio)

	// 阅读器偏好：登录用户跨设备同步字号、行高、主题等。
	g.GET("/me/reader-prefs", need, d.MyReaderPrefs)
	g.PUT("/me/reader-prefs", need, d.UpdateMyReaderPrefs)

	// 通知偏好：决定哪些站内信要收、是否同时发邮件。投递侧在 notify 包里读取。
	g.GET("/me/notification-prefs", need, d.MyNotificationPrefs)
	g.PUT("/me/notification-prefs", need, d.UpdateMyNotificationPrefs)

	// 两步验证（TOTP）：生成密钥 → 验证动态码 → 开启；关闭要再验一次码。
	g.GET("/me/tfa", need, d.MyTFA)
	g.POST("/me/tfa/setup", need, d.SetupMyTFA)
	g.POST("/me/tfa/verify", need, d.VerifyMyTFA)
	g.POST("/me/tfa/enable", need, d.EnableMyTFA)
	g.DELETE("/me/tfa", need, d.DisableMyTFA)

	// 登录设备：列表、单条退出、退出其他设备。
	g.GET("/me/sessions", need, d.MySessions)
	g.POST("/me/sessions/revoke-others", need, d.RevokeOtherSessions)
	g.DELETE("/me/sessions/:id", need, d.RevokeMySession)

	// 书友圈。
	g.POST("/forum/topics", need, d.CreateForumTopic)
	g.POST("/forum/topics/:id/replies", need, d.CreateForumReply)
	g.POST("/forum/topics/:id/score", need, d.ScoreForumTopic)
	g.POST("/forum/topics/:id/favorite", need, d.FavoriteForumTopic)
	g.POST("/forum/topics/:id/vote", need, d.CastForumVote)
	g.POST("/forum/topics/:id/subscribe", need, d.SubscribeForumTopic)
	g.POST("/forum/topics/:id/adopt/:reply_id", need, d.AdoptForumReply)
	g.POST("/forum/topics/:id/moderate", need, d.ModerateForumTopic)
	g.POST("/forum/replies/:id/like", need, d.LikeForumReply)
	g.POST("/forum/plates/:slug/follow", need, d.FollowForumPlate)
}

// RegisterStudio 挂载创作者工作台接口。
//
// 与读者侧分开：创作台是作者身份的能力，路径前缀 /studio 便于单独限流与观测。
func RegisterStudio(g *gin.RouterGroup, d Deps) {
	need := middleware.RequireSession()

	g.GET("", need, d.StudioHome)
	g.POST("/precheck", need, d.StudioPrecheck)
	g.POST("/books", need, d.StudioBookCreate)
	g.GET("/books/:id", need, d.StudioBook)
	g.PATCH("/books/:id", need, d.StudioUpdateBook)
	// 封面：上传后由服务端裁成 3:4 并落公开存储，库里只存直链。
	g.POST("/books/:id/cover", need, d.StudioUploadCover)
	g.DELETE("/books/:id/cover", need, d.StudioClearCover)
	g.PUT("/books/:id/visibility", need, d.StudioSetVisibility)
	g.PUT("/books/:id/paywall", need, d.StudioUpdatePaywall)
	g.POST("/books/:id/delete", need, d.StudioRequestDeletion)
	g.POST("/books/:id/delete/cancel", need, d.StudioCancelDeletion)
	g.GET("/books/:id/chapters/:cid", need, d.StudioChapter)
	g.POST("/books/:id/chapters", need, d.StudioChapterCreate)
	g.PUT("/books/:id/chapters/:cid", need, d.StudioChapterUpdate)
	g.POST("/books/:id/chapters/:cid/autosave", need, d.StudioChapterAutosave)
	g.POST("/books/:id/chapters/:cid/publish", need, d.StudioChapterPublish)
	g.POST("/books/:id/chapters/:cid/schedule", need, d.StudioChapterSchedule)
	g.DELETE("/books/:id/chapters/:cid", need, d.StudioChapterDelete)

	// 签约申请链路：模板、我的申请、申请详情、提交、重提、撤回。
	// 静态段 /contracts/templates 与参数段 /contracts/:id 同层并存，靠 gin 的
	// 静态优先匹配区分，路由完整性由 routes_check_test 守住。
	g.GET("/contracts/templates", need, d.StudioContractTemplates)
	g.GET("/contracts", need, d.StudioContractList)
	g.GET("/contracts/:id", need, d.StudioContractDetail)
	g.POST("/contracts", need, d.StudioContractApply)
	g.PUT("/contracts/:id", need, d.StudioContractResubmit)
	g.DELETE("/contracts/:id", need, d.StudioContractWithdraw)
	// 电子签署：发码单独限流（短信有真实成本），签署本身不再限。
	signMW := middleware.RateLimit(d.Redis, "contract_sign", 10, time.Hour)
	g.POST("/contracts/:id/sign/code", need, signMW, func(c *gin.Context) { sendContractSignCode(c, d) })
	g.POST("/contracts/:id/sign", need, func(c *gin.Context) { signContractAsAuthor(c, d) })
	// 作品授权单：依附于生效中的主合同，按作品逐本申请。
	grantMW := middleware.RateLimit(d.Redis, "contract_grant", 30, time.Hour)
	g.POST("/contracts/:id/grants", need, grantMW, d.StudioContractGrantApply)
	g.POST("/contracts/:id/grants/:grant_id/withdraw", need, d.StudioContractGrantWithdraw)
	// 解约：作者只能申请，是否生效由后台审核；签解约不是写接口高发路径，不限流。
	g.POST("/contracts/:id/terminate", need, d.StudioContractTerminate)
	// 稿酬对账单：只读已确认单据，供作者在合同详情核对。
	g.GET("/contracts/:id/statements", need, d.StudioContractStatements)
	// 签署凭证：附件下载，只生成已签署合同的 PDF。
	g.GET("/contracts/:id/certificate", need, d.StudioContractCertificate)
}
