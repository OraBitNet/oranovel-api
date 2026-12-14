package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// ListNovelUrges 列出作品的进行中悬赏。
//
// GET /api/v1/user/novels/:id/urges
//
// 悬赏的目标字数、当前进度与截止时间都是公开信息：它本来就是「大家一起
// 出钱催作者写」的公共承诺，没有隐藏的理由。匿名可读，登录只影响是否
// 能看到自己投过多少。
func (d *Deps) ListNovelUrges(c *gin.Context) {
	if d.Novel == nil {
		httpx.OK(c, gin.H{
			"items": []any{}, "signed_in": false, "is_author": false,
			"limits": novel.CurrentUrgeLimits(),
		}, "")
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
	ctx := c.Request.Context()
	uid := middleware.SessionUserID(c)
	stakes, err := d.Novel.ActiveUrges(ctx, bookID, 10)
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取催更失败"))
		return
	}
	// 已投入金额按读者取一次：列表里逐条再查会让 N 条悬赏变成 N 次往返。
	myCoins, err := d.Novel.UrgeMyCoins(ctx, bookID, uid)
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取催更失败"))
		return
	}
	items := make([]gin.H, 0, len(stakes))
	for _, st := range stakes {
		// 进度要单独算：它是「目标字数 - 基线字数」里作者已经写了多少，
		// 存在 novel_urge_progress 之类的派生视图里，不能从 stake 行直接读。
		progress, _ := d.Novel.UrgeProgressOf(ctx, st)
		items = append(items, gin.H{
			"id":             st.ID,
			"target_words":   st.TargetWords,
			"baseline_words": st.BaselineWords,
			"progress_words": progress,
			"pool_coins":     st.TotalPool,
			"backers_count":  st.BackersCount,
			"deadline_at":    st.DeadlineAt,
			"created_at":     st.CreatedAt,
			"my_coins":       myCoins[st.ID],
		})
	}
	httpx.OK(c, gin.H{
		"items":     items,
		"signed_in": uid > 0,
		// 作者能看到自己作品的悬赏进度，但后端不允许自投，按钮据此隐藏。
		"is_author": uid > 0 && book.AuthorID == uid,
		// 表单边界跟数据一起下发：前端不必硬编码一份会和后端漂移的区间。
		"limits": novel.CurrentUrgeLimits(),
	}, "")
}
