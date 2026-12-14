package public

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// RegisterEngagement 挂载全品类互动端点。
//
// 路径前缀由 internal/app 决定（/api/engagement），与其它前台 JSON 接口
// （/api/v1）刻意分开：互动上报是高频写路径，独立前缀便于单独限流与观测。
func RegisterEngagement(g *gin.RouterGroup, d Deps) {
	g.POST("/history", func(c *gin.Context) { engagementReportHistory(c, d) })
	g.GET("/history", func(c *gin.Context) { engagementListHistory(c, d, false) })
	g.GET("/history/continue", func(c *gin.Context) { engagementListHistory(c, d, true) })

	g.GET("/bookmarks", func(c *gin.Context) { engagementListBookmarks(c, d) })
	g.POST("/bookmarks", func(c *gin.Context) { engagementAddBookmark(c, d) })
	g.DELETE("/bookmarks/:type/:id", func(c *gin.Context) { engagementRemoveBookmark(c, d) })
	g.POST("/bookmarks/:type/:id/read", func(c *gin.Context) { engagementMarkRead(c, d) })

	g.GET("/lists", func(c *gin.Context) { engagementPublicLists(c, d) })
	g.POST("/lists", func(c *gin.Context) { engagementCreateList(c, d) })
	g.GET("/lists/:id", func(c *gin.Context) { engagementListDetail(c, d) })
	g.POST("/lists/:id/items", func(c *gin.Context) { engagementAddListItem(c, d) })
	g.DELETE("/lists/:id/items/:type/:target", func(c *gin.Context) { engagementRemoveListItem(c, d) })
	g.POST("/lists/:id/like", func(c *gin.Context) { engagementLikeList(c, d, true) })
	g.DELETE("/lists/:id/like", func(c *gin.Context) { engagementLikeList(c, d, false) })
}

// historyPayload 是上报历史足迹的请求体。
type historyPayload struct {
	TargetType      string                     `json:"target_type"`
	TargetID        int64                      `json:"target_id"`
	SubTargetID     int64                      `json:"sub_target_id"`
	ProgressLabel   string                     `json:"progress_label"`
	ProgressPercent int16                      `json:"progress_percent"`
	Metadata        engagement.HistoryMetadata `json:"metadata"`
	ReachedLatest   bool                       `json:"reached_latest"`
}

// POST /api/engagement/history —— 全品类统一的足迹上报入口。
//
// 通吃 novel / comic / drama / article / mall_product；写入只落 Redis 缓冲，
// 由 Worker 每 30 秒批量 UPSERT 到 user_histories。
func engagementReportHistory(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in historyPayload
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Engagement.ReportHistory(c.Request.Context(), uid, engagement.HistoryInput{
		TargetType:      in.TargetType,
		TargetID:        in.TargetID,
		SubTargetID:     in.SubTargetID,
		ProgressLabel:   in.ProgressLabel,
		ProgressPercent: in.ProgressPercent,
		Metadata:        in.Metadata,
		ReachedLatest:   in.ReachedLatest,
	}); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"recorded": true}, "")
}

// GET /api/engagement/history 与 /history/continue。
func engagementListHistory(c *gin.Context, d Deps, continueOnly bool) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var (
		rows []engagement.UserHistory
		err  error
	)
	if continueOnly {
		rows, err = d.Engagement.ContinueReading(c.Request.Context(), uid, limit)
	} else {
		rows, err = d.Engagement.ListHistory(c.Request.Context(), uid, limit)
	}
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

func engagementListBookmarks(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	rows, err := d.Engagement.ListBookmarks(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

func engagementAddBookmark(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in struct {
		TargetType string `json:"target_type"`
		TargetID   int64  `json:"target_id"`
		FolderName string `json:"folder_name"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Engagement.AddBookmark(c.Request.Context(), uid, in.TargetType, in.TargetID, in.FolderName); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"bookmarked": true}, "")
}

func engagementRemoveBookmark(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	targetID, ok := parsePathID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Engagement.RemoveBookmark(c.Request.Context(), uid, c.Param("type"), targetID); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"bookmarked": false}, "")
}

func engagementMarkRead(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	targetID, ok := parsePathID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in struct {
		SubTargetID int64 `json:"sub_target_id"`
	}
	_ = c.ShouldBindJSON(&in)
	if err := d.Engagement.MarkRead(c.Request.Context(), uid, c.Param("type"), targetID, in.SubTargetID); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"has_update": false}, "")
}

func engagementPublicLists(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	page, size := httpx.Paginate(c)
	items, total, err := d.Engagement.PublicLists(c.Request.Context(),
		strings.TrimSpace(c.Query("type")), strings.TrimSpace(c.Query("sort")), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

func engagementCreateList(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	var in engagement.ListInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	l, err := d.Engagement.CreateList(c.Request.Context(), uid, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"list": l}, "已创建")
}

func engagementListDetail(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	listID, ok := parsePathID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	l, items, err := d.Engagement.ListDetail(c.Request.Context(), sessionUserID(c), listID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"list": l, "items": items}, "")
}

func engagementAddListItem(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	listID, ok := parsePathID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in struct {
		TargetType       string `json:"target_type"`
		TargetID         int64  `json:"target_id"`
		RecommendComment string `json:"recommend_comment"`
		SortOrder        int    `json:"sort_order"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Engagement.AddListItem(c.Request.Context(), uid, listID,
		in.TargetType, in.TargetID, in.RecommendComment, in.SortOrder); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "已加入书单")
}

func engagementRemoveListItem(c *gin.Context, d Deps) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	listID, ok := parsePathID(c.Param("id"))
	targetID, ok2 := parsePathID(c.Param("target"))
	if !ok || !ok2 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Engagement.RemoveListItem(c.Request.Context(), uid, listID, c.Param("type"), targetID); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "已移除")
}

func engagementLikeList(c *gin.Context, d Deps, like bool) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "互动服务不可用", nil))
		return
	}
	uid := sessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	listID, ok := parsePathID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var (
		changed bool
		err     error
	)
	if like {
		changed, err = d.Engagement.LikeList(c.Request.Context(), uid, listID)
	} else {
		changed, err = d.Engagement.UnlikeList(c.Request.Context(), uid, listID)
	}
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"changed": changed}, "")
}

// sessionUserID 只读前台会话身份（不读 JWT 的 user_id 键，
// 以免与后台 token 身份混用）。
func sessionUserID(c *gin.Context) int64 { return middleware.SessionUserID(c) }

// parsePathID 解析路径里的正整数 id。
func parsePathID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}
