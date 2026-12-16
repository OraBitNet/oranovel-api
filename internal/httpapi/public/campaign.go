package public

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// RegisterCampaign 挂载活动引擎端点。
//
// 路径前缀由 internal/app 决定（/api/campaign），与其它前台 JSON 接口
// 分开：心跳是每读者每 60 秒一次的高频写路径，独立前缀便于单独限流与观测。
func RegisterCampaign(g *gin.RouterGroup, d Deps) {
	g.POST("/read_heartbeat", func(c *gin.Context) { campaignHeartbeat(c, d) })
	g.GET("/chest", func(c *gin.Context) { campaignChest(c, d) })
	g.POST("/claim", func(c *gin.Context) { campaignClaim(c, d) })
}

// RegisterCampaignCenter 挂载前台活动中心端点（/api/v1/user/campaigns）。
//
// 列表与详情匿名可读（登录态返回个人进度）；领取与签到为写操作，内部检查登录。
func RegisterCampaignCenter(g *gin.RouterGroup, d Deps) {
	g.GET("", func(c *gin.Context) { campaignList(c, d) })
	g.GET("/:code", func(c *gin.Context) { campaignDetail(c, d) })
	g.POST("/:code/claim", func(c *gin.Context) { campaignClaimNode(c, d) })
	g.POST("/:code/checkin", func(c *gin.Context) { campaignCheckin(c, d) })
	g.GET("/:code/checkin", func(c *gin.Context) { campaignCheckinState(c, d) })
}

// campaignUnavailable 是活动服务缺失时的统一响应。
func campaignUnavailable(c *gin.Context, d Deps) bool {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return true
	}
	return false
}

// campaignHeartbeat 处理 POST /api/campaign/read_heartbeat（旧接口，仅保留兼容）。
//
// 阅读心跳已统一到 novel 阅读心跳：前端调用
// POST /api/v1/user/novels/:id/chapters/:cid/heartbeat 后，由 novel 侧发布
// reading.heartbeat 事件交给活动引擎累计，前端**不再额外调用本接口**。
// 这里保留是为了兼容旧客户端与过渡期调用方，行为与过去一致。
//
// 请求体：
//
//	{"media_type":"novel","series_id":12,"episode_id":345,"seconds":60,
//	 "scroll_count":18,"turn_count":0,"is_visible":true}
//
// 说明：阅读器用 navigator.sendBeacon 上报时也发 JSON（application/json Blob），
// 因此这里统一走 ShouldBindJSON，不额外兼容表单。
func campaignHeartbeat(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in campaign.HeartbeatInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	res, err := d.Campaign.Heartbeat(c.Request.Context(), uid, in)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("heartbeat_rejected", err.Error()))
		return
	}
	httpx.OK(c, res, "")
}

// campaignChest 处理 GET /api/campaign/chest。
func campaignChest(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	res, err := d.Campaign.Chest(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, res, "")
}

// campaignClaimPayload 是 POST /api/campaign/claim 的请求体。
type campaignClaimPayload struct {
	CampaignCode string `json:"campaign_code"`
	TierKey      string `json:"tier_key"`
}

// campaignClaim 处理 POST /api/campaign/claim。
//
// 幂等：同一 (活动, 用户, 档位, 周期) 只会发一次币；重复领取返回 409，
// 前端据此把按钮置为「已领取」。
func campaignClaim(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in campaignClaimPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in.TierKey = strings.TrimSpace(in.TierKey)
	if in.TierKey == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_tier", "缺少档位"))
		return
	}
	res, err := d.Campaign.ClaimTier(c.Request.Context(), uid, in.CampaignCode, in.TierKey, "")
	if err != nil {
		httpx.Fail(c, claimError(err))
		return
	}
	httpx.OK(c, res, "奖励已到账")
}

// claimError 把活动域的错误映射成对用户友好的状态码。
func claimError(err error) error {
	switch {
	case errors.Is(err, campaign.ErrAlreadyClaimed):
		return httpx.Conflict("already_claimed", "该奖励已领取")
	case errors.Is(err, campaign.ErrTierNotReached):
		return httpx.BadRequest("tier_not_reached", "还没达到该档位的阅读时长")
	case errors.Is(err, campaign.ErrTierUnknown):
		return httpx.BadRequest("invalid_tier", "档位不存在")
	case errors.Is(err, campaign.ErrCircuitBroken):
		return httpx.Conflict("budget_exhausted", "活动奖励已发完，下次早点来")
	case errors.Is(err, campaign.ErrCampaignInactive):
		return httpx.Conflict("campaign_inactive", "活动当前未开放")
	case errors.Is(err, campaign.ErrCampaignNotFound):
		return httpx.NotFound("活动不存在")
	}
	return err
}

// campaignList 处理 GET /api/v1/user/campaigns（活动列表）。
func campaignList(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	views, err := d.Campaign.ListCampaignViews(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, views, "")
}

// campaignDetail 处理 GET /api/v1/user/campaigns/:code（活动详情）。
func campaignDetail(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	view, err := d.Campaign.CampaignView(c.Request.Context(), uid, c.Param("code"))
	if err != nil {
		httpx.Fail(c, claimNodeError(err))
		return
	}
	httpx.OK(c, view, "")
}

// campaignNodeClaimPayload 是 POST /api/v1/user/campaigns/:code/claim 的请求体。
type campaignNodeClaimPayload struct {
	NodeKey string `json:"node_key"`
}

// campaignClaimNode 处理 POST /api/v1/user/campaigns/:code/claim。
//
// 服务端按活动配置自行计算周期，逻辑本身幂等（同一节点同一周期只发一次）。
func campaignClaimNode(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in campaignNodeClaimPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in.NodeKey = strings.TrimSpace(in.NodeKey)
	if in.NodeKey == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_node", "缺少档位"))
		return
	}
	res, err := d.Campaign.ClaimNode(c.Request.Context(), uid, c.Param("code"), in.NodeKey)
	if err != nil {
		httpx.Fail(c, claimNodeError(err))
		return
	}
	httpx.OK(c, res, "奖励已到账")
}

// campaignCheckin 处理 POST /api/v1/user/campaigns/:code/checkin（每日签到）。
func campaignCheckin(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	res, err := d.Campaign.Checkin(c.Request.Context(), uid, c.Param("code"))
	if err != nil {
		httpx.Fail(c, claimNodeError(err))
		return
	}
	httpx.OK(c, res, "签到成功")
}

// campaignCheckinState 处理 GET /api/v1/user/campaigns/:code/checkin（签到日历状态）。
//
// 日历是个人视图，必须登录：返回当月已签到日期、当前连签天数与可领取节点。
// 非签到活动返回 400 可读错误。
func campaignCheckinState(c *gin.Context, d Deps) {
	if campaignUnavailable(c, d) {
		return
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	st, err := d.Campaign.CampaignCheckinState(c.Request.Context(), uid, c.Param("code"))
	if err != nil {
		httpx.Fail(c, checkinStateError(err))
		return
	}
	httpx.OK(c, st, "")
}

// checkinStateError 把签到状态接口的错误映射成对用户友好的状态码。
func checkinStateError(err error) error {
	switch {
	case errors.Is(err, campaign.ErrNotCheckinCampaign):
		return httpx.BadRequest("not_checkin_campaign", "该活动不是签到活动")
	case errors.Is(err, campaign.ErrCampaignNotFound):
		return httpx.NotFound("活动不存在")
	}
	return err
}

// claimNodeError 把通用活动中心接口的错误映射成对用户友好的状态码。
func claimNodeError(err error) error {
	switch {
	case errors.Is(err, campaign.ErrAlreadyClaimed):
		return httpx.Conflict("already_claimed", "该奖励已领取")
	case errors.Is(err, campaign.ErrTierNotReached):
		return httpx.BadRequest("tier_not_reached", "还没达到领取条件")
	case errors.Is(err, campaign.ErrTierUnknown):
		return httpx.BadRequest("invalid_node", "档位不存在")
	case errors.Is(err, campaign.ErrCircuitBroken):
		return httpx.Conflict("budget_exhausted", "活动奖励已发完，下次早点来")
	case errors.Is(err, campaign.ErrCampaignInactive):
		return httpx.Conflict("campaign_inactive", "活动当前未开放")
	case errors.Is(err, campaign.ErrCampaignNotFound):
		return httpx.NotFound("活动不存在")
	}
	return err
}
