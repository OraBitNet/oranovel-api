package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
)

// 阶段 9：活动运营与榜单监控的后台接口。

// AdminListCampaigns 分页列出活动。
//
// GET /admin/campaigns?campaign_type=&page=1&page_size=20
func (d *Deps) AdminListCampaigns(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	page, size := httpx.Paginate(c)
	rows, total, err := d.Campaign.ListCampaigns(c.Request.Context(), c.Query("campaign_type"), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	type item struct {
		campaign.Campaign
		Stats campaign.CampaignStats `json:"stats"`
	}
	items := make([]item, 0, len(rows))
	for _, row := range rows {
		st, serr := d.Campaign.Stats(c.Request.Context(), row.ID)
		if serr != nil {
			d.Log.Warn("读取活动统计失败", "campaign_id", row.ID, "err", serr)
		}
		items = append(items, item{Campaign: row, Stats: st})
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminCreateCampaign 新建活动。
//
// POST /admin/campaigns
func (d *Deps) AdminCreateCampaign(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	var in campaign.CampaignInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := d.Campaign.CreateCampaign(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_campaign", err.Error()))
		return
	}
	d.audit(c, "campaign.create", "campaign", strconv.FormatInt(row.ID, 10),
		map[string]any{"code": row.Code, "type": row.CampaignType})
	httpx.OK(c, row, "活动已创建")
}

// AdminGetCampaign 读取单个活动。
//
// GET /admin/campaigns/:id
func (d *Deps) AdminGetCampaign(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	row, err := d.Campaign.CampaignByID(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	st, _ := d.Campaign.Stats(c.Request.Context(), id)
	httpx.OK(c, gin.H{"campaign": row, "stats": st}, "")
}

// AdminUpdateCampaign 编辑活动。
//
// PATCH /admin/campaigns/:id
func (d *Deps) AdminUpdateCampaign(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	var in campaign.CampaignInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := d.Campaign.UpdateCampaign(c.Request.Context(), id, in)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_campaign", err.Error()))
		return
	}
	d.audit(c, "campaign.update", "campaign", strconv.FormatInt(id, 10),
		map[string]any{"code": row.Code})
	httpx.OK(c, row, "活动已保存")
}

// AdminSetCampaignStatus 切换活动状态。
//
// POST /admin/campaigns/:id/status  body: {"status":"active"}
func (d *Deps) AdminSetCampaignStatus(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := d.Campaign.SetStatus(c.Request.Context(), id, body.Status)
	if err != nil {
		httpx.Fail(c, httpx.Conflict("invalid_status", err.Error()))
		return
	}
	d.audit(c, "campaign.status", "campaign", strconv.FormatInt(id, 10),
		map[string]any{"status": row.Status})
	httpx.OK(c, row, "状态已更新")
}

// AdminResetCampaignBudget 重置活动预算（熔断后的恢复手段）。
//
// POST /admin/campaigns/:id/budget/reset
func (d *Deps) AdminResetCampaignBudget(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	row, err := d.Campaign.ResetBudget(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "campaign.budget.reset", "campaign", strconv.FormatInt(id, 10),
		map[string]any{"max_budget": row.MaxBudgetAmount})
	httpx.OK(c, row, "预算已重置并恢复为 active")
}

// AdminListCampaignMechanics 返回已注册的活动机制元数据（含配置 Schema）。
//
// GET /admin/campaigns/mechanics
func (d *Deps) AdminListCampaignMechanics(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	reg := d.Campaign.Registry()
	if reg == nil {
		httpx.OK(c, gin.H{"items": []campaign.MechanicMeta{}}, "")
		return
	}
	httpx.OK(c, gin.H{"items": reg.MetaList()}, "")
}

// AdminSaveCampaignConfig 保存活动规则与 UI 配置（仅 draft / paused 可保存）。
//
// PUT /admin/campaigns/:id/config  body: {"rule_config":{...},"ui_config":{...}}
func (d *Deps) AdminSaveCampaignConfig(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	var body struct {
		RuleConfig json.RawMessage `json:"rule_config"`
		UIConfig   json.RawMessage `json:"ui_config"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	row, err := d.Campaign.SaveCampaignConfig(c.Request.Context(), id, body.RuleConfig, body.UIConfig)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_campaign_config", err.Error()))
		return
	}
	d.audit(c, "campaign.config.save", "campaign", strconv.FormatInt(id, 10),
		map[string]any{"code": row.Code, "version": row.Version})
	httpx.OK(c, row, "配置已保存")
}

// AdminPreviewCampaignConfig 预览归一化后的配置与预算估算（不写库、不写审计）。
//
// POST /admin/campaigns/:id/preview  body: {"rule_config":{...},"ui_config":{...}}
func (d *Deps) AdminPreviewCampaignConfig(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	var body struct {
		RuleConfig json.RawMessage `json:"rule_config"`
		UIConfig   json.RawMessage `json:"ui_config"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	res, err := d.Campaign.PreviewCampaignConfig(c.Request.Context(), id, body.RuleConfig, body.UIConfig)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_campaign_config", err.Error()))
		return
	}
	httpx.OK(c, res, "")
}

// AdminPublishCampaign 发布活动（active + published_at + version+1）。
//
// POST /admin/campaigns/:id/publish
func (d *Deps) AdminPublishCampaign(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	row, err := d.Campaign.PublishCampaign(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("publish_failed", err.Error()))
		return
	}
	d.audit(c, "campaign.publish", "campaign", strconv.FormatInt(id, 10),
		map[string]any{"code": row.Code, "status": row.Status})
	httpx.OK(c, row, "活动已发布")
}

// AdminListContestEntries 列出征文参赛条目。
//
// GET /admin/campaigns/:id/contest/entries
func (d *Deps) AdminListContestEntries(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	rows, err := d.Campaign.ListContestEntries(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// AdminEnrollContestBook 让一本书报名征文。
//
// POST /admin/campaigns/:id/contest/entries  body: {"book_id":1,"author_id":2}
func (d *Deps) AdminEnrollContestBook(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "活动无效"))
		return
	}
	var body struct {
		BookID   int64  `json:"book_id"`
		AuthorID int64  `json:"author_id"`
		Track    string `json:"track"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Campaign.EnrollContestBook(c.Request.Context(), id, body.BookID, body.AuthorID, body.Track); err != nil {
		httpx.Fail(c, httpx.BadRequest("enroll_failed", err.Error()))
		return
	}
	d.audit(c, "campaign.contest.enroll", "novel_book", strconv.FormatInt(body.BookID, 10),
		map[string]any{"campaign_id": id})
	httpx.OK(c, gin.H{"enrolled": true}, "已报名")
}

// AdminRepairClaimGrants 手动触发一次领奖补发。
//
// POST /admin/campaigns/claims/repair
func (d *Deps) AdminRepairClaimGrants(c *gin.Context) {
	if d.Campaign == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "活动服务不可用", nil))
		return
	}
	n, err := d.Campaign.RepairPendingGrants(c.Request.Context(), 500)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "campaign.claims.repair", "campaign_claim", "", map[string]any{"repaired": n})
	httpx.OK(c, gin.H{"repaired": n}, "领取记录已修复")
}

// AdminListLeaderboardConfig 列出榜单配置。
//
// GET /admin/leaderboards/config
func (d *Deps) AdminListLeaderboardConfig(c *gin.Context) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	rows, err := d.Leaderboard.Config(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// AdminUpdateLeaderboardConfig 修改榜单展示条数与启停。
//
// PATCH /admin/leaderboards/config/:code  body: {"display_limit":50,"is_active":true}
func (d *Deps) AdminUpdateLeaderboardConfig(c *gin.Context) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	var body struct {
		DisplayLimit int16 `json:"display_limit"`
		IsActive     bool  `json:"is_active"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	code := c.Param("code")
	if err := d.Leaderboard.UpdateConfig(c.Request.Context(), code, body.DisplayLimit, body.IsActive); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_config", err.Error()))
		return
	}
	d.audit(c, "leaderboard.config", "platform_leaderboard", code,
		map[string]any{"display_limit": body.DisplayLimit, "is_active": body.IsActive})
	httpx.OK(c, gin.H{"code": code}, "配置已保存")
}

// AdminRebuildLeaderboards 一键重算离线榜。
//
// POST /admin/leaderboards/rebuild
func (d *Deps) AdminRebuildLeaderboards(c *gin.Context) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	res, err := d.Leaderboard.RebuildAll(c.Request.Context())
	if err != nil {
		d.Log.Warn("手动重算榜单部分失败", "err", err)
	}
	d.audit(c, "leaderboard.rebuild", "platform_leaderboard", "", map[string]any{"jobs": len(res)})
	httpx.OK(c, gin.H{"results": res}, "榜单已重建")
}

// AdminLeaderboardTop 运营预览某榜单当前 Top N。
//
// GET /admin/leaderboards/:board/top?media=novel&period=daily&limit=20
func (d *Deps) AdminLeaderboardTop(c *gin.Context) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, err := d.Leaderboard.TopN(c.Request.Context(), leaderboard.Query{
		Board:  leaderboard.Board(c.Param("board")),
		Media:  leaderboard.Media(c.Query("media")),
		Period: leaderboard.Period(c.Query("period")),
		Limit:  limit,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminReorderLeaderboardConfig 按拖拽后的顺序重写榜单展示顺序。
//
// POST /admin/leaderboards/config/reorder
// body: {"codes":["weekly_views","daily_views"]}
func (d *Deps) AdminReorderLeaderboardConfig(c *gin.Context) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	var body struct {
		Codes []string `json:"codes"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Codes) == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Leaderboard.ReorderConfig(c.Request.Context(), body.Codes); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_config", err.Error()))
		return
	}
	d.audit(c, "leaderboard.reorder", "platform_leaderboard", "", map[string]any{"codes": body.Codes})
	httpx.OK(c, nil, "顺序已保存")
}
