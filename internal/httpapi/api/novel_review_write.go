package api

import (
	"bytes"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 段评、书评、阅读心跳与听书。
//
// 与原 templ 实现的差异：不再返回 HTML 片段，全部是 JSON；审核漏斗的判定
// 结果用 visibility 字段回给前端（"public" 或 "shadow_hidden"），前端据此
// 提示「已提交，审核通过后公开」。

// gateReview 跑三级审核漏斗，返回应当落库的审核状态。
//
// block 直接返回错误（403 信封），review 落 pending（不进列表、不计入评分），
// 其余立即通过。审核服务未装配时一律放行——与段评的降级行为一致。
func (d *Deps) gateReview(c *gin.Context, targetType string, targetID, authorID int64,
	title, content string, supportsShadow bool) (string, int64, error) {
	if d.ModerationAudit == nil {
		return moderation.VisibilityPublic, 0, nil
	}
	res, err := d.ModerationAudit.Gate(c.Request.Context(), moderation.GateInput{
		TargetType: targetType, TargetID: targetID, AuthorID: authorID,
		Title: title, Content: title + "\n" + content,
		SupportsShadow: supportsShadow, DeferEnqueue: true,
	})
	if err != nil {
		if ae, ok := gateBlockedError(err); ok {
			return "", 0, ae
		}
		return "", 0, err
	}
	return res.Visibility, res.TaskID, nil
}

// gateBlockedError 把审核门禁的 ErrBlocked 转成 403 信封。
//
// Gate 约定 block 以 ErrBlocked 返回、调用方回 403；原实现把原始 error 交给
// httpx.Fail 会落进 Internal(500)——词库为空时从未走到这条路径，接入章节
// 门禁后 block 会真实发生，必须转成带命中词的 403，让作者知道改哪里。
func gateBlockedError(err error) (*httpx.APIError, bool) {
	var blocked *moderation.ErrBlocked
	if !errors.As(err, &blocked) {
		return nil, false
	}
	return httpx.New(http.StatusForbidden, "content_blocked",
		blocked.Error(), map[string]any{"hits": blocked.Hits}), true
}

// bindGateTarget 在行落库后回填审核任务的 target_id 并投递。
func (d *Deps) bindGateTarget(ctx *gin.Context, taskID, targetID int64) {
	if taskID <= 0 || d.ModerationAudit == nil {
		return
	}
	if err := d.ModerationAudit.BindTarget(ctx.Request.Context(), taskID, targetID); err != nil && d.Log != nil {
		d.Log.Warn("回填审核任务目标失败", "task_id", taskID, "target_id", targetID, "err", err)
	}
}

// ListParaComments 返回某段落的段评。
//
// GET /api/v1/user/novels/:id/chapters/:cid/comments?para_hash=xxx
func (d *Deps) ListParaComments(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	chapterID, ok := pathID(c, "cid")
	if !ok {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	items, err := d.Novel.ListParagraphComments(c.Request.Context(), novel.CommentQuery{
		ChapterID: chapterID,
		ParaHash:  c.Query("para_hash"),
		ViewerID:  middleware.SessionUserID(c),
		Limit:     queryInt(c, "limit", 50),
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// CreateParaComment 发表段评或回复。
//
// POST /api/v1/user/novels/:id/chapters/:cid/comments
//
//	{para_hash, content, image_url, parent_id}
func (d *Deps) CreateParaComment(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.novelBookOf(c, bookID)
	if !ok {
		return
	}
	if !d.participationOpen(c, book) {
		return
	}
	var body struct {
		ParaHash string `json:"para_hash"`
		Content  string `json:"content"`
		ImageURL string `json:"image_url"`
		ParentID int64  `json:"parent_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	visibility, taskID, err := d.gateReview(c, moderation.TargetParaComment, chapterID, uid,
		"", body.Content, true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 段评的可见性只有 public / shadow_hidden 两种可落库取值；blocked 由
	// Gate 以 ErrBlocked 返回，不会走到这里。
	if visibility != moderation.VisibilityShadowHidden {
		visibility = novel.CommentPublic
	}
	comment, err := d.Novel.PostParagraphComment(c.Request.Context(), novel.CommentInput{
		BookID: bookID, ChapterID: chapterID, ParaHash: body.ParaHash,
		UserID: uid, ParentID: body.ParentID, Content: body.Content,
		ImageURL: body.ImageURL, Visibility: visibility,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if comment != nil {
		d.bindGateTarget(c, taskID, comment.ID)
	}
	msg := "已发表"
	if visibility == novel.CommentShadowHidden {
		msg = "已提交，审核通过后公开"
	}
	httpx.OK(c, gin.H{"comment": comment, "visibility": visibility}, msg)
}

// LikeParaComment 点赞 / 取消点赞段评。
//
// POST /api/v1/user/novels/:id/chapters/:cid/comments/:comment_id/like
//
//	{liked: bool}
func (d *Deps) LikeParaComment(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	commentID, ok := pathID(c, "comment_id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("评论不存在"))
		return
	}
	var body struct {
		Liked *bool `json:"liked"`
	}
	_ = c.ShouldBindJSON(&body)
	liked := true
	if body.Liked != nil {
		liked = *body.Liked
	}
	// 服务层的 ToggleCommentLike 是切换语义；目标状态为「取消」且当前已点赞
	// 时再切一次，避免前端重复提交把状态翻回去。
	count, nowLiked, err := d.Novel.ToggleCommentLike(c.Request.Context(), uid, commentID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if nowLiked != liked {
		count, nowLiked, err = d.Novel.ToggleCommentLike(c.Request.Context(), uid, commentID)
		if err != nil {
			httpx.Fail(c, err)
			return
		}
	}
	msg := "已取消点赞"
	if nowLiked {
		msg = "已点赞"
	}
	httpx.OK(c, gin.H{"liked": nowLiked, "like_count": count}, msg)
}

// SetCommentAuthorLike 作者标注「作者赞过」。
//
// POST /api/v1/user/novels/:id/chapters/:cid/comments/:comment_id/author-like
func (d *Deps) SetCommentAuthorLike(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	commentID, ok3 := pathID(c, "comment_id")
	if !ok1 || !ok2 || !ok3 {
		httpx.Fail(c, httpx.NotFound("评论不存在"))
		return
	}
	// 只有作者本人能标注；管理员不替代作者表态。
	book, err := d.Novel.GetBook(c.Request.Context(), bookID)
	if err != nil || book == nil {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if book.AuthorID != uid {
		httpx.Fail(c, httpx.Forbidden("not_author", "只有作者可以标注"))
		return
	}
	var body struct {
		Liked bool `json:"liked"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Novel.SetAuthorLike(c.Request.Context(), chapterID, commentID, btnAuthorID(uid), body.Liked); err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已取消点赞"
	if body.Liked {
		msg = "已点赞"
	}
	httpx.OK(c, gin.H{"liked": body.Liked}, msg)
}

// btnAuthorID 只是把作者 id 原样转交，保留一个命名点便于将来区分「代管作者」。
func btnAuthorID(uid int64) int64 { return uid }

// CreateNovelReview 发表或更新书评。
//
// POST /api/v1/user/novels/:id/reviews  {rating, title, content, attitude, tags}
//
// 评分门槛（满 10 章或累计 1800 秒）由 ReviewEligibility 判定，不满足时
// 返回 422 并给出还差多少的文案。
func (d *Deps) CreateNovelReview(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.novelBookOf(c, bookID)
	if !ok {
		return
	}
	if !d.participationOpen(c, book) {
		return
	}
	var body struct {
		Rating   int      `json:"rating"`
		Attitude string   `json:"attitude"`
		Tags     []string `json:"tags"`
		Title    string   `json:"title"`
		Content  string   `json:"content"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	eligible, snap, reason, err := d.Novel.ReviewEligibility(c.Request.Context(), uid, bookID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !eligible {
		httpx.Fail(c, httpx.Unprocessable(reason, map[string]any{
			"read_chapters": snap.ReadChapters, "read_seconds": snap.ReadSeconds,
		}))
		return
	}
	visibility, taskID, err := d.gateReview(c, moderation.TargetNovelReview, bookID, uid,
		body.Title, body.Content, false)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	status := novel.ReviewApproved
	if visibility == moderation.VisibilityShadowHidden {
		status = novel.ReviewPending
	}
	review, err := d.Novel.UpsertReview(c.Request.Context(), novel.ReviewInput{
		BookID: bookID, UserID: uid, Rating: body.Rating, Attitude: body.Attitude,
		Tags: body.Tags, Title: body.Title, Content: body.Content, Status: status,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if review != nil {
		d.bindGateTarget(c, taskID, review.ID)
	}
	msg := "书评已发表"
	if status == novel.ReviewPending {
		msg = "书评已提交，审核通过后公开并计入评分"
	}
	httpx.OK(c, gin.H{"review": review, "status": status}, msg)
}

// MyNovelReview 取当前用户对本书的书评（含待审状态）。
//
// GET /api/v1/user/novels/:id/reviews/mine
func (d *Deps) MyNovelReview(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	ctx := c.Request.Context()
	resp := gin.H{"review": nil, "eligible": false, "reason": ""}
	eligible, snap, reason, err := d.Novel.ReviewEligibility(ctx, uid, bookID)
	if err == nil {
		resp["eligible"] = eligible
		resp["reason"] = reason
		resp["snapshot"] = snap
	}
	if mine, merr := d.Novel.GetReview(ctx, bookID, uid); merr == nil && mine != nil {
		resp["review"] = mine
	}
	httpx.OK(c, resp, "")
}

// HeartbeatRead 阅读心跳：累计时长、阅读进度与当前位置的段落锚点。
//
// POST /api/v1/user/novels/:id/chapters/:cid/heartbeat  {seconds, progress_bp, para_hash}
//
// 时长与进度写入 Redis 缓冲，由 Worker 批量落库；段落锚点是「恢复阅读位置」
// 的强一致数据，直写书架（失败静默，定位不到段落不影响继续阅读）。
func (d *Deps) HeartbeatRead(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	var body struct {
		Seconds    int    `json:"seconds"`
		ProgressBP int    `json:"progress_bp"`
		ParaHash   string `json:"para_hash"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Novel.RecordReadHeartbeat(c.Request.Context(), uid, bookID, chapterID,
		body.Seconds, body.ProgressBP); err != nil {
		httpx.Fail(c, err)
		return
	}
	if body.ParaHash != "" {
		_ = d.Novel.TouchProgress(c.Request.Context(), uid, bookID, chapterID, 0, body.ParaHash)
	}
	// 阅读心跳统一入口：novel 记录完阅读统计后，向活动引擎发布一次
	// reading.heartbeat 事件，由 task 机制累计有效阅读秒数。这样前台只需
	// 调用本接口，无需再额外调用活动心跳接口（旧 /campaign/read_heartbeat
	// 仅保留兼容）。有效秒数夹紧到 [1,60]，与前端 60 秒一次的节奏一致；
	// body.Seconds <= 0 视为无效上报，不发布事件。
	if d.Events != nil && body.Seconds > 0 {
		effective := body.Seconds
		if effective > 60 {
			effective = 60
		}
		if effective < 1 {
			effective = 1
		}
		d.Events.Publish(c.Request.Context(), campaign.TopicReadingHeartbeat, map[string]any{
			"user_id":           uid,
			"media_type":        "novel",
			"series_id":         bookID,
			"episode_id":        chapterID,
			"effective_seconds": effective,
			"occurred_at":       time.Now(),
		})
	}
	httpx.OK(c, gin.H{"recorded": true}, "")
}

// RequestChapterAudio 请求为章节合成听书音频（仅作者 / 管理员）。
//
// POST /api/v1/user/novels/:id/chapters/:cid/tts
func (d *Deps) RequestChapterAudio(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), bookID)
	if err != nil || book == nil {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if book.AuthorID != uid && !isAdminSession(c) {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if !d.Novel.TTSAvailable() {
		httpx.Fail(c, httpx.New(503, "tts_unavailable", "听书功能未配置", nil))
		return
	}
	if err := d.Novel.RequestChapterTTS(c.Request.Context(), chapterID, book.AuthorID); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"queued": true}, "已加入合成队列")
}

// ChapterAudio 输出章节音频。
//
// GET /api/v1/user/novels/:id/chapters/:cid/audio
//
// 权限与正文完全一致：复用阅读器的四级判定，未解锁即 403。
//
// 必须支持 Range：播放器拖动进度条、浏览器 seek、iOS Safari 的媒体加载
// 都依赖 206 分段响应。直接 c.Data 整段返回时，<audio> 拿不到
// Accept-Ranges，进度条只能一路播到底。
func (d *Deps) ChapterAudio(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	view, err := d.Novel.LoadReader(c.Request.Context(), novel.ReaderRequest{
		UserID: middleware.SessionUserID(c), BookID: bookID, ChapterID: chapterID,
		CanPreviewHidden: isAdminSession(c),
	})
	if err != nil {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	if !view.Decision.Allowed {
		httpx.Fail(c, httpx.Forbidden("chapter_locked", "本章尚未解锁"))
		return
	}
	key, _, _, err := d.Novel.ChapterAudioKey(c.Request.Context(), chapterID)
	if err != nil || key == "" {
		httpx.Fail(c, httpx.NotFound("音频尚未生成"))
		return
	}
	// 支持签名的存储直接 302 到短时直链；本地驱动自己流式输出。
	if url, serr := d.Novel.AudioSignedURL(c.Request.Context(), key, novel.AudioTTL()); serr == nil && url != "" {
		c.Redirect(302, url)
		return
	}
	data, contentType, rerr := d.Novel.ReadAudio(c.Request.Context(), key)
	if rerr != nil {
		httpx.Fail(c, httpx.NotFound("音频读取失败"))
		return
	}
	// 音频受付费墙保护：只能私有缓存，且必须允许 Range 才能拖动进度。
	c.Header("Cache-Control", "private, max-age=3600")
	c.Header("Accept-Ranges", "bytes")
	// 先写 Content-Type：ServeContent 只在响应头没有该字段时才按文件名猜类型，
	// 存储里拿到的是权威值（audio/mpeg），不要让它被扩展名推断覆盖。
	c.Header("Content-Type", contentType)
	http.ServeContent(c.Writer, c.Request, "", time.Time{}, bytes.NewReader(data))
}
