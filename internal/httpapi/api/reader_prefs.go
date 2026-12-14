package api

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// 阅读器偏好：字号、行高、页宽、主题、段评气泡开关等。
//
// 只存不解释：后端不校验具体字段的取值，也不为它们建索引。理由是这个
// 结构随阅读器 UI 一起演进（新增一个「翻页方向」不该需要一次迁移），
// 而写进来的数据只会被同一个前端读回去。唯一约束是体积 —— 防止有人拿
// 它当免费的键值存储。

// readerPrefsMaxKeys 限制偏好键数量，readerPrefsMaxBytes 限制序列化后的体积。
const (
	readerPrefsMaxKeys  = 40
	readerPrefsMaxBytes = 4096
)

// MyReaderPrefs 读取当前用户的阅读器偏好。
//
// GET /api/v1/user/me/reader-prefs
func (d *Deps) MyReaderPrefs(c *gin.Context) {
	if d.Users == nil {
		httpx.OK(c, gin.H{"prefs": gin.H{}}, "")
		return
	}
	uid := middleware.SessionUserID(c)
	prefs, err := d.Users.GetReaderPrefs(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"prefs": prefs}, "")
}

// UpdateMyReaderPrefs 覆盖写入阅读器偏好。
//
// PUT /api/v1/user/me/reader-prefs  {prefs: {...}}
//
// 用 PUT 而不是 PATCH：前端提交的是完整快照，「恢复默认」意味着删掉自定义
// 键，PATCH 的合并语义表达不了这件事。
func (d *Deps) UpdateMyReaderPrefs(c *gin.Context) {
	if d.Users == nil {
		httpx.Fail(c, httpx.NotFound("用户服务未启用"))
		return
	}
	var body struct {
		Prefs map[string]any `json:"prefs"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if len(body.Prefs) > readerPrefsMaxKeys {
		httpx.Fail(c, httpx.BadRequest("prefs_too_large", "阅读偏好项过多"))
		return
	}
	raw, _ := json.Marshal(body.Prefs)
	if len(raw) > readerPrefsMaxBytes {
		httpx.Fail(c, httpx.BadRequest("prefs_too_large", "阅读偏好数据过大"))
		return
	}
	uid := middleware.SessionUserID(c)
	if err := d.Users.SaveReaderPrefs(c.Request.Context(), uid, body.Prefs); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"saved": true}, "已保存")
}
