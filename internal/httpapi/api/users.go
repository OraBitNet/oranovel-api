package api

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// AdminListUsers 分页列出用户。
func (d *Deps) AdminListUsers(c *gin.Context) {
	page, pageSize := httpx.Paginate(c)
	users, total, err := d.Users.List(c.Request.Context(), c.Query("keyword"), c.Query("status"), page, pageSize)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(users, total, page, pageSize), "")
}

// AdminGetUser 返回单个用户、角色权限、余额与第三方绑定。
//
// 后台用户抽屉一次拿全：资料表单、书币余额、OAuth 绑定都从这一份数据渲染，
// 避免打开抽屉时并发打三个接口。
func (d *Deps) AdminGetUser(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	u, err := d.Users.GetByID(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, httpx.NotFound("用户不存在"))
		return
	}
	roles, perms, _ := d.Users.RolesAndPermissions(c.Request.Context(), id)
	assets := d.userAssets(c, id)
	oauth, _ := user.OAuthBindings(c.Request.Context(), d.DB, id)
	if oauth == nil {
		oauth = []user.OAuthBinding{}
	}
	httpx.OK(c, gin.H{
		"user": u, "roles": roles, "permissions": perms,
		"assets": assets, "oauth": oauth,
		"avatar_url": d.AvatarURL(c.Request.Context(), u.AvatarAttachment),
	}, "")
}

// userAssets 读取用户的资产余额，格式化口径与 /admin/assets/accounts 一致。
func (d *Deps) userAssets(c *gin.Context, userID int64) []gin.H {
	items := []gin.H{}
	if d.DB == nil {
		return items
	}
	var rows []struct {
		Asset        string `gorm:"column:asset"`
		BalanceMinor int64  `gorm:"column:balance_minor"`
	}
	if err := d.DB.WithContext(c.Request.Context()).Raw(
		`SELECT asset, balance_minor FROM ledger_accounts WHERE user_id = ? ORDER BY asset`,
		userID).Scan(&rows).Error; err != nil {
		return items
	}
	for _, row := range rows {
		items = append(items, gin.H{
			"asset":         row.Asset,
			"balance_minor": row.BalanceMinor,
			"balance":       money.FormatAssetMust(money.AssetType(row.Asset), row.BalanceMinor),
		})
	}
	return items
}

// AdminSearchUsers 供下拉选择使用的轻量搜索。
func (d *Deps) AdminSearchUsers(c *gin.Context) {
	n := 20
	if v, err := strconv.Atoi(c.Query("number")); err == nil && v > 0 && v <= 100 {
		n = v
	}
	users, _, err := d.Users.List(c.Request.Context(), c.Query("search"), "", 1, n)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items := make([]gin.H, 0, len(users))
	for _, u := range users {
		items = append(items, gin.H{"id": u.ID, "username": u.Username, "display_name": u.DisplayName, "email": u.Email})
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// UpdateProfile 更新当前用户资料。
func (d *Deps) UpdateProfile(c *gin.Context) {
	var body struct {
		DisplayName *string `json:"display_name"`
		Bio         *string `json:"bio"`
		Website     *string `json:"website"`
		Gender      *string `json:"gender"`
		Signature   *string `json:"signature"`
		Location    *string `json:"location"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	u, err := d.Users.UpdateProfile(c.Request.Context(), middleware.UserID(c), user.ProfileInput{
		DisplayName: body.DisplayName, Bio: body.Bio, Website: body.Website,
		Gender: body.Gender, Signature: body.Signature, Location: body.Location,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"user": u}, "资料已更新")
}

func parseID(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
