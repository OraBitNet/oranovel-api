// Package api 的用户侧写接口。
//
// 这些端点原来只以 templ 表单路由存在（旧仓库 internal/httpapi/site）。前后端
// 分离后由 Next 的客户端组件调用，因此全部改成 JSON：不再有 HTMX 片段、
// 不再有 303 跳转，成功与失败都由响应信封表达，页面跳转交给前端。
//
// 约定：
//   - 所有写操作要求前台会话（Cookie），未登录返回 401 信封；
//   - 涉及资金的操作必须带 Idempotency-Key，缺失直接 400，
//     不回落成「空串也算幂等键」——那会让重试变成重复扣款；
//   - 归属不符一律 404（不返回 403），避免泄漏作品是否存在。
package api

import (
	"context"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// ---- 公共守卫与小工具 ----

// requireNovelUser 是小说读写的共用守卫：模块可用 + 已登录。
func (d *Deps) requireNovelUser(c *gin.Context) (int64, bool) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return 0, false
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return 0, false
	}
	return uid, true
}

// requireIdempotencyKey 取资金操作的幂等键。
//
// 只接受请求头：查询串或请求体里的键会把「重试」与「新操作」混为一谈。
func requireIdempotencyKey(c *gin.Context) (string, bool) {
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		httpx.Fail(c, httpx.BadRequest("missing_idempotency_key", "缺少幂等键（Idempotency-Key 请求头）"))
		return "", false
	}
	if !ident.ValidOperationKey(key) {
		httpx.Fail(c, httpx.BadRequest("invalid_idempotency_key", "幂等键格式无效"))
		return "", false
	}
	return key, true
}

// pathID 解析路径里的正整数 id。
func pathID(c *gin.Context, name string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param(name)), 10, 64)
	return id, err == nil && id > 0
}

// novelBookOf 读作品并校验「读者可见」。作者与管理员可预览未公开作品。
func (d *Deps) novelBookOf(c *gin.Context, bookID int64) (*novel.NovelBook, bool) {
	book, err := d.Novel.GetVisibleBook(c.Request.Context(), bookID,
		middleware.SessionUserID(c), isAdminSession(c))
	if err != nil || book == nil {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return nil, false
	}
	return book, true
}

// participationOpen 判断作品当前是否接受互动。
func (d *Deps) participationOpen(c *gin.Context, book *novel.NovelBook) bool {
	if book.State().CanParticipate() || isAdminSession(c) ||
		book.AuthorID == middleware.SessionUserID(c) {
		return true
	}
	httpx.Fail(c, httpx.Conflict("participation_closed", "本书已关闭互动"))
	return false
}

// bumpTaste 上报兴趣画像信号（失败静默）。
func (d *Deps) bumpTaste(c *gin.Context, uid, bookID int64, signal string) {
	if d.Recommend == nil || uid <= 0 || bookID <= 0 {
		return
	}
	_ = d.Recommend.BumpTaste(c.Request.Context(), uid, bookID, signal)
}

// addFanExp 累加本书粉丝贡献值。失败只记日志：钱已经扣了，榜单是次要展示。
func (d *Deps) addFanExp(ctx context.Context, uid, bookID, coins int64) {
	if d.Novel == nil || uid <= 0 || bookID <= 0 || coins <= 0 {
		return
	}
	if err := d.Novel.AddFanExp(ctx, bookID, uid, novel.FanExpForCoins(coins)); err != nil && d.Log != nil {
		d.Log.Warn("累加粉丝贡献值失败", "book_id", bookID, "user_id", uid, "err", err)
	}
}
