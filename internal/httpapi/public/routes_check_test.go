package public

import (
	"testing"

	"github.com/gin-gonic/gin"
)

// TestRegisterUserRoutesNoConflict 保证 /api/v1/user 下的路由表可以无冲突装配。
//
// 合并后这一组同时承载三种来源：原 /api/v1（auth/orders/vip/leaderboard）、
// 原 /api/engagement|/api/campaign|/api/track 三个独立前缀，以及新增的
// catalog 读接口。参数段与静态段混排（例如 /payment/wechat/checkout 与
// /payment/:gateway/notify）在 gin 里是冲突高发区，必须有守护测试。
func TestRegisterUserRoutesNoConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	defer func() {
		if e := recover(); e != nil {
			t.Fatalf("注册用户侧路由时 panic：%v", e)
		}
	}()
	g := r.Group("/api/v1/user")
	Register(g, Deps{})
	RegisterCatalog(g, Deps{})
	RegisterUserWrites(g, Deps{})
	RegisterStudio(g.Group("/studio"), Deps{})
	RegisterCampaignCenter(g.Group("/campaigns"), Deps{})
}

// TestUserWriteRoutesAreRegistered 列出读者侧与创作台的期望路由。
//
// 这里刻意用表驱动而不是「扫源码 grep」：路由字符串是唯一的契约，
// 改了路径就应该改这张表，否则前端调用点会在运行期 404。
func TestUserWriteRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	RegisterUserWrites(g, Deps{})
	RegisterStudio(g.Group("/studio"), Deps{})

	registered := make(map[string]bool, len(r.Routes()))
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	want := []string{
		"POST /api/v1/user/me/password",
		"GET /api/v1/user/me/wallet",
		"GET /api/v1/user/me/bookshelf",
		"GET /api/v1/user/me/continue-reading",
		"GET /api/v1/user/me/reading-activity",
		"GET /api/v1/user/me/notifications",
		"POST /api/v1/user/me/notifications/read-all",
		"GET /api/v1/user/me/notifications/badge",
		"GET /api/v1/user/me/recharge/options",
		"POST /api/v1/user/me/recharge",
		"POST /api/v1/user/me/coupons/preview",
		"POST /api/v1/user/me/redeem",
		"PUT /api/v1/user/novels/:id/shelf",
		"PUT /api/v1/user/novels/:id/subscribe",
		"POST /api/v1/user/novels/:id/chapters/:cid/unlock",
		"POST /api/v1/user/novels/:id/unlock/batch",
		"POST /api/v1/user/novels/:id/unlock/full",
		"POST /api/v1/user/novels/:id/urges",
		"POST /api/v1/user/novels/:id/urges/:sid/contribute",
		"POST /api/v1/user/novels/:id/tip",
		"GET /api/v1/user/novels/:id/chapters/:cid/comments",
		"POST /api/v1/user/novels/:id/chapters/:cid/comments",
		"POST /api/v1/user/novels/:id/chapters/:cid/comments/:comment_id/like",
		"POST /api/v1/user/novels/:id/chapters/:cid/comments/:comment_id/author-like",
		"POST /api/v1/user/novels/:id/chapters/:cid/heartbeat",
		"GET /api/v1/user/novels/:id/reviews/mine",
		"POST /api/v1/user/novels/:id/reviews",
		"POST /api/v1/user/novels/:id/chapters/:cid/tts",
		"GET /api/v1/user/novels/:id/chapters/:cid/audio",
		"GET /api/v1/user/me/reader-prefs",
		"PUT /api/v1/user/me/reader-prefs",
		"GET /api/v1/user/me/notification-prefs",
		"PUT /api/v1/user/me/notification-prefs",
		"GET /api/v1/user/me/tfa",
		"POST /api/v1/user/me/tfa/setup",
		"POST /api/v1/user/me/tfa/verify",
		"POST /api/v1/user/me/tfa/enable",
		"DELETE /api/v1/user/me/tfa",
		"GET /api/v1/user/me/sessions",
		"POST /api/v1/user/me/sessions/revoke-others",
		"DELETE /api/v1/user/me/sessions/:id",
		"POST /api/v1/user/forum/topics",
		"POST /api/v1/user/forum/topics/:id/replies",
		"POST /api/v1/user/forum/topics/:id/score",
		"POST /api/v1/user/forum/topics/:id/favorite",
		"POST /api/v1/user/forum/topics/:id/vote",
		"POST /api/v1/user/forum/topics/:id/subscribe",
		"POST /api/v1/user/forum/topics/:id/adopt/:reply_id",
		"POST /api/v1/user/forum/topics/:id/moderate",
		"POST /api/v1/user/forum/replies/:id/like",
		"POST /api/v1/user/forum/plates/:slug/follow",
		"GET /api/v1/user/studio",
		"POST /api/v1/user/studio/precheck",
		"POST /api/v1/user/studio/books",
		"GET /api/v1/user/studio/books/:id",
		"PATCH /api/v1/user/studio/books/:id",
		"POST /api/v1/user/studio/books/:id/cover",
		"DELETE /api/v1/user/studio/books/:id/cover",
		"PUT /api/v1/user/studio/books/:id/visibility",
		"PUT /api/v1/user/studio/books/:id/paywall",
		"POST /api/v1/user/studio/books/:id/delete",
		"POST /api/v1/user/studio/books/:id/delete/cancel",
		"GET /api/v1/user/studio/books/:id/chapters/:cid",
		"POST /api/v1/user/studio/books/:id/chapters",
		"PUT /api/v1/user/studio/books/:id/chapters/:cid",
		"POST /api/v1/user/studio/books/:id/chapters/:cid/autosave",
		"POST /api/v1/user/studio/books/:id/chapters/:cid/publish",
		"POST /api/v1/user/studio/books/:id/chapters/:cid/schedule",
		"DELETE /api/v1/user/studio/books/:id/chapters/:cid",
		"GET /api/v1/user/studio/contracts/templates",
		"GET /api/v1/user/studio/contracts",
		"GET /api/v1/user/studio/contracts/:id",
		"POST /api/v1/user/studio/contracts",
		"PUT /api/v1/user/studio/contracts/:id",
		"DELETE /api/v1/user/studio/contracts/:id",
		"POST /api/v1/user/studio/contracts/:id/sign/code",
		"POST /api/v1/user/studio/contracts/:id/sign",
		"POST /api/v1/user/studio/contracts/:id/grants",
		"POST /api/v1/user/studio/contracts/:id/grants/:grant_id/withdraw",
		"POST /api/v1/user/studio/contracts/:id/terminate",
		"GET /api/v1/user/studio/contracts/:id/statements",
		"GET /api/v1/user/studio/contracts/:id/certificate",
	}
	for _, route := range want {
		if !registered[route] {
			t.Errorf("缺少路由 %s", route)
		}
	}
}

// TestCampaignCenterRoutesAreRegistered 守住前台活动中心的路由契约。
//
// 这四条是活动列表、活动详情、领取与签到的全部入口，路径改错前端只会在运行期 404。
func TestCampaignCenterRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user/campaigns")
	RegisterCampaignCenter(g, Deps{})

	registered := make(map[string]bool, len(r.Routes()))
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	want := []string{
		"GET /api/v1/user/campaigns",
		"GET /api/v1/user/campaigns/:code",
		"POST /api/v1/user/campaigns/:code/claim",
		"POST /api/v1/user/campaigns/:code/checkin",
		"GET /api/v1/user/campaigns/:code/checkin",
	}
	for _, route := range want {
		if !registered[route] {
			t.Errorf("缺少路由 %s", route)
		}
	}
}
//
// 这三条是登录页的全部数据入口：前端在 options 里读能力、在发码与校验里
// 完成登录。路径改了而前端没改，表现为登录页「发不出码」，且没有任何报错
// 能指向真正的原因。
//
// 推广归因探针一并守住：它由落地页调用、没有可见 UI，路由改错只会表现为
// 「推广数据永远是 0」，是最难从现象反推原因的一类故障。
func TestAuthCodeRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerAuthCode(r.Group("/api/v1/user"), Deps{})
	registerReferral(r.Group("/api/v1/user"), Deps{})

	registered := make(map[string]bool, len(r.Routes()))
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	want := []string{
		"GET /api/v1/user/auth/options",
		"POST /api/v1/user/auth/code",
		"POST /api/v1/user/auth/code/login",
		// 推广归因探针：落地页带 ?ref= 时把码落进 Cookie。
		"POST /api/v1/user/auth/referral",
	}
	for _, route := range want {
		if !registered[route] {
			t.Errorf("缺少路由 %s", route)
		}
	}
}

// TestAuthFlowRoutesAreRegistered 守住找回密码、通行密钥与第三方登录的路由。
//
// 这三组都是「少一条就整条流程断掉」的成对端点：发链接/用链接、开始/完成、
// 开始/回调。路径改一处而漏另一处，前端只会在最后一步失败，很难定位。
func TestAuthFlowRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerPasswordReset(g, Deps{})
	registerPasskeyLogin(g, Deps{})
	registerOAuth(g, Deps{})
	RegisterUserWrites(g, Deps{})

	registered := make(map[string]bool, len(r.Routes()))
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	want := []string{
		"POST /api/v1/user/auth/password/forgot",
		"GET /api/v1/user/auth/password/reset",
		"POST /api/v1/user/auth/password/reset",
		"POST /api/v1/user/auth/passkey/login",
		"POST /api/v1/user/auth/passkey/login/finish",
		"GET /api/v1/user/auth/oauth/:provider/start",
		"GET /api/v1/user/auth/oauth/:provider/bind",
		"GET /api/v1/user/auth/oauth/:provider/callback",
		"GET /api/v1/user/me/oauth",
		"DELETE /api/v1/user/me/oauth/:provider",
		"POST /api/v1/user/me/passkey/register",
		"POST /api/v1/user/me/passkey/register/finish",
		"GET /api/v1/user/me/passkey",
		"DELETE /api/v1/user/me/passkey/:id",
		"GET /api/v1/user/me/recharge/orders/:number",
		"GET /api/v1/user/novels/:id/urges",
	}
	for _, route := range want {
		if !registered[route] {
			t.Errorf("缺少路由 %s", route)
		}
	}
}
