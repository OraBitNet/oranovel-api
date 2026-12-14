package public

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
)

// RegisterLeaderboard 挂载榜单 JSON 接口（无需登录）。
func RegisterLeaderboard(g *gin.RouterGroup, d Deps) {
	g.GET("/leaderboards", func(c *gin.Context) { leaderboardTop(c, d) })
}

// leaderboardTop 处理 GET /api/v1/leaderboards。
//
//	?board=bestseller&media=novel&period=daily&limit=50&series_id=12
//
// series_id > 0 时返回单书粉丝应援榜（board=fan 时生效）。
func leaderboardTop(c *gin.Context, d Deps) {
	if d.Leaderboard == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "榜单服务不可用", nil))
		return
	}
	seriesID, _ := strconv.ParseInt(c.Query("series_id"), 10, 64)
	limit, _ := strconv.Atoi(c.Query("limit"))

	q := leaderboard.Query{
		Board:    leaderboard.Board(c.Query("board")),
		Media:    leaderboard.Media(c.Query("media")),
		Period:   leaderboard.Period(c.Query("period")),
		Limit:    limit,
		SeriesID: seriesID,
		ViewerID: middleware.SessionUserID(c),
	}
	items, err := d.Leaderboard.TopN(c.Request.Context(), q)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"board":  string(q.Normalize().Board),
		"media":  string(q.Normalize().Media),
		"period": string(q.Normalize().Period),
		"items":  items,
	}, "")
}
