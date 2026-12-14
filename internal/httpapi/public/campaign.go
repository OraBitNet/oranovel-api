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

// campaignUnavailable 是活动服务缺失时的统一响应。
func campaignUnavailable(c *gin.Context, d Deps) bool {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return true
	}
	return false
}

// campaignHeartbeat 处理 POST /api/campaign/read_heartbeat。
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
