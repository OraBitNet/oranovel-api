package public

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 曝光上报端点。挂在 /api/v1/user/track 下（由 internal/app 决定前缀），
// 与会话中间件共用，但允许匿名：访客也要计入曝光，否则 CTR 只能看到登录用户。
//
// 浏览器端用 sendBeacon 批量上报，服务端只做去重与缓冲写，不阻塞页面。

const visitorCookie = "oranovel_vid"

// RegisterTrack 挂载曝光/点击上报。
func RegisterTrack(g *gin.RouterGroup, d Deps) {
	g.POST("/exposure", func(c *gin.Context) { trackExposure(c, d) })
}

// trackPayload 是 POST /api/track/exposure 的请求体。
type trackPayload struct {
	Channel string  `json:"channel"`
	BookIDs []int64 `json:"book_ids"`
}

// trackExposure 记录一次列表曝光。
//
// 去重口径是「访客/天/书/渠道」：同一屏里同一本书出现两次、或读者来回滚动，
// 都只算一次曝光。
func trackExposure(c *gin.Context, d Deps) {
	if d.Novel == nil {
		c.Status(http.StatusNoContent)
		return
	}
	var in trackPayload
	if err := c.ShouldBindJSON(&in); err != nil || len(in.BookIDs) == 0 {
		c.Status(http.StatusNoContent)
		return
	}
	// 单次上报封顶，防止被当作批量写入口。
	if len(in.BookIDs) > 120 {
		in.BookIDs = in.BookIDs[:120]
	}
	visitor := visitorID(c, d)
	if visitor == "" {
		c.Status(http.StatusNoContent)
		return
	}
	items := make([]novel.ViewRecordInput, 0, len(in.BookIDs))
	for _, id := range in.BookIDs {
		items = append(items, novel.ViewRecordInput{BookID: id, Channel: in.Channel})
	}
	d.Novel.RecordTraffic(c.Request.Context(), visitor, items)
	c.Status(http.StatusNoContent)
}

// visitorID 返回去重标识：登录用户用固定前缀，访客用 cookie 里的随机 id。
//
// cookie 是 HttpOnly + SameSite=Lax：它只用于去重，不参与鉴权，
// 也不需要 JS 读取。
func visitorID(c *gin.Context, d Deps) string {
	if uid := middleware.SessionUserID(c); uid > 0 {
		return "u:" + strconv.FormatInt(uid, 10)
	}
	if v, err := c.Cookie(visitorCookie); err == nil && len(v) >= 16 {
		return "v:" + v
	}
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	id := hex.EncodeToString(buf)
	d.Config.SetCookie(c, visitorCookie, id, 180*24*60*60, "/", true)
	return "v:" + id
}
