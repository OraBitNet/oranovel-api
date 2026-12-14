package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
)

// 书友圈写接口。
//
// 权限判定全部交给领域层的 Decision（CanPublish / CanReply / CanAdopt /
// CanModerate），HTTP 层只负责把会话身份翻译成 forum.Viewer。这样「谁能发
// 主题」的规则（会员等级、板块门槛、禁言）只有一份实现。

// requireForumUser 是书友圈写操作的共用守卫。
func (d *Deps) requireForumUser(c *gin.Context) (forum.Viewer, bool) {
	if d.Forum == nil {
		httpx.Fail(c, httpx.NotFound("书友圈未启用"))
		return forum.Viewer{}, false
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return forum.Viewer{}, false
	}
	return d.forumViewer(c), true
}

// CreateForumTopic 发布主题。
//
// POST /api/v1/user/forum/topics  {plate_id, title, content, ...}
func (d *Deps) CreateForumTopic(c *gin.Context) {
	viewer, ok := d.requireForumUser(c)
	if !ok {
		return
	}
	var in forum.TopicInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	uid := middleware.SessionUserID(c)
	// 审核漏斗先跑：命中 block 直接拒绝，命中 review 落影子（仅本人可见）。
	visibility, taskID, err := d.gateReview(c, moderation.TargetForumTopic, in.PlateID, uid,
		in.Title, in.Content, true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	topic, err := d.Forum.CreateTopic(c.Request.Context(), uid, in, viewer)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if topic != nil {
		d.bindGateTarget(c, taskID, topic.ID)
	}
	msg := "主题已发布"
	if visibility == moderation.VisibilityShadowHidden {
		msg = "主题已提交，审核通过后公开"
	}
	httpx.OK(c, gin.H{"topic": topic, "visibility": visibility}, msg)
}

// CreateForumReply 回复主题。
//
// POST /api/v1/user/forum/topics/:id/replies  {content, parent_id, quote_reply_id}
func (d *Deps) CreateForumReply(c *gin.Context) {
	viewer, ok := d.requireForumUser(c)
	if !ok {
		return
	}
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	var in forum.ReplyInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	uid := middleware.SessionUserID(c)
	visibility, taskID, err := d.gateReview(c, moderation.TargetForumReply, topicID, uid,
		"", in.Content, true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	_ = visibility
	reply, err := d.Forum.CreateReply(c.Request.Context(), topicID, uid, in, viewer)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if reply != nil {
		d.bindGateTarget(c, taskID, reply.ID)
	}
	httpx.OK(c, gin.H{"reply": reply}, "已回复")
}

// ScoreForumTopic 给主题评分（顶 / 踩）。
//
// POST /api/v1/user/forum/topics/:id/score  {value: 1|-1|0}
func (d *Deps) ScoreForumTopic(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	var body struct {
		Value int16 `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	score, mine, err := d.Forum.ScoreTopic(c.Request.Context(), topicID,
		middleware.SessionUserID(c), body.Value)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已取消评分"
	if body.Value > 0 {
		msg = "已顶"
	} else if body.Value < 0 {
		msg = "已踩"
	}
	httpx.OK(c, gin.H{"score": score, "mine": mine}, msg)
}

// FavoriteForumTopic 收藏 / 取消收藏主题。
//
// POST /api/v1/user/forum/topics/:id/favorite
func (d *Deps) FavoriteForumTopic(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	favorited, count, err := d.Forum.FavoriteTopic(c.Request.Context(), topicID,
		middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已取消收藏"
	if favorited {
		msg = "已收藏"
	}
	httpx.OK(c, gin.H{"favorited": favorited, "count": count}, msg)
}

// LikeForumReply 给回复点赞。
//
// POST /api/v1/user/forum/replies/:id/like
func (d *Deps) LikeForumReply(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	replyID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("回复不存在"))
		return
	}
	liked, count, err := d.Forum.LikeReply(c.Request.Context(), replyID,
		middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已取消点赞"
	if liked {
		msg = "已点赞"
	}
	httpx.OK(c, gin.H{"liked": liked, "like_count": count}, msg)
}

// CastForumVote 参与主题投票。
//
// POST /api/v1/user/forum/topics/:id/vote  {options: [1,2]}
func (d *Deps) CastForumVote(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	var body struct {
		Options []int `json:"options"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	results, err := d.Forum.CastVote(c.Request.Context(), topicID,
		middleware.SessionUserID(c), body.Options)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"results": results}, "已投票")
}

// SubscribeForumTopic 订阅主题（新回复时收到通知）。
//
// POST /api/v1/user/forum/topics/:id/subscribe
func (d *Deps) SubscribeForumTopic(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	subscribed, err := d.Forum.SubscribeTopic(c.Request.Context(), topicID,
		middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已取消订阅"
	if subscribed {
		msg = "已订阅"
	}
	httpx.OK(c, gin.H{"subscribed": subscribed}, msg)
}

// FollowForumPlate 关注 / 取消关注版块。
//
// POST /api/v1/user/forum/plates/:slug/follow  {follow: bool}
func (d *Deps) FollowForumPlate(c *gin.Context) {
	viewer, ok := d.requireForumUser(c)
	if !ok {
		return
	}
	plate, err := d.Forum.PlateBySlug(c.Request.Context(), c.Param("slug"))
	if err != nil || plate == nil {
		httpx.Fail(c, httpx.NotFound("版块不存在"))
		return
	}
	var body struct {
		Follow *bool `json:"follow"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Follow == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	uid := middleware.SessionUserID(c)
	if *body.Follow {
		if _, err := d.Forum.FollowPlate(c.Request.Context(), plate, uid); err != nil {
			httpx.Fail(c, err)
			return
		}
	} else if err := d.Forum.UnfollowPlate(c.Request.Context(), plate.ID, uid); err != nil {
		httpx.Fail(c, err)
		return
	}
	_ = viewer
	msg := "已取消关注"
	if *body.Follow {
		msg = "已关注"
	}
	httpx.OK(c, gin.H{"following": *body.Follow}, msg)
}

// AdoptForumReply 采纳回答（仅提问者 / 版主）。
//
// POST /api/v1/user/forum/topics/:id/adopt/:reply_id
func (d *Deps) AdoptForumReply(c *gin.Context) {
	viewer, ok := d.requireForumUser(c)
	if !ok {
		return
	}
	topicID, ok1 := pathID(c, "id")
	replyID, ok2 := pathID(c, "reply_id")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("回复不存在"))
		return
	}
	if err := d.Forum.AdoptReply(c.Request.Context(), topicID, replyID,
		middleware.SessionUserID(c), viewer); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"adopted": true}, "已采纳")
}

// ModerateForumTopic 版主操作主题（置顶 / 加精 / 锁定 / 审核）。
//
// POST /api/v1/user/forum/topics/:id/moderate  {action, pinned, essence, locked}
func (d *Deps) ModerateForumTopic(c *gin.Context) {
	if _, ok := d.requireForumUser(c); !ok {
		return
	}
	uid := middleware.SessionUserID(c)
	topicID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	var body forum.TopicInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	// 版主与管理员都能改主题状态；领域层会按 CanModerate 再判一次。
	topic, err := d.Forum.UpdateTopic(c.Request.Context(), topicID, uid, body,
		forum.Viewer{UserID: uid, IsAdmin: isAdminSession(c), IsModerator: true})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"topic": topic}, "已更新")
}
