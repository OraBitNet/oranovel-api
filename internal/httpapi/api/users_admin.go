// Package api 的后台用户管理写接口。
//
// 与前台 user_write.go 的分工：这里只服务 /api/v1/admin/users，全部要求
// 管理端 JWT + 角色 + 权限点三层准入（挂在 admin 路由组上），因此 handler
// 内部不再重复判断「是不是管理员」，只做业务保护：
//
//   - 不能对自己封禁/删除（否则一次误点就把自己锁在门外）；
//   - 不能封禁/删除最后一个可用管理员（没有任何人能把它改回来）。
//
// 所有写操作都留审计：资料、状态、密码、解绑、删除分别记 action，
// payload 只放变更字段名与目标标识，绝不写密码。
package api

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// AdminCreateUser 后台新建用户。
//
// POST /admin/users  {username, email, password, display_name, role}
func (d *Deps) AdminCreateUser(c *gin.Context) {
	var body struct {
		Username    string `json:"username"`
		Email       string `json:"email"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	roleKey := chooseRole(body.Role)
	roles, err := d.Users.ListRoles(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	known := make(map[string]bool, len(roles))
	for _, r := range roles {
		known[r.Key] = true
	}
	if !known[roleKey] {
		httpx.Fail(c, httpx.BadRequest("invalid_role", "角色不存在"))
		return
	}
	// 建管理员等于直接放行后台，只有管理员角色本身才能这么做：
	// users.edit 可以授给运营岗，但不应成为提权通道。
	if roleKey == "admin" && !hasRole(c, "admin") {
		httpx.Fail(c, httpx.Forbidden("admin_role_required", "只有管理员可以创建管理员"))
		return
	}
	u, err := d.Users.Create(c.Request.Context(), user.CreateInput{
		Username:    body.Username,
		Email:       body.Email,
		Password:    body.Password,
		DisplayName: body.DisplayName,
		RoleKey:     roleKey,
		RegisterIP:  c.ClientIP(),
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "user.create", "user", idString(u.ID), map[string]any{
		"username": u.Username, "role": roleKey,
	})
	httpx.OK(c, gin.H{"user": u}, "用户已创建")
}

// AdminUpdateUser 后台编辑用户名、邮箱、手机号、昵称、邮箱验证状态。
//
// PATCH /admin/users/:id  {username?, email?, phone?, display_name?, email_verified?}
func (d *Deps) AdminUpdateUser(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Username      *string `json:"username"`
		Email         *string `json:"email"`
		Phone         *string `json:"phone"`
		DisplayName   *string `json:"display_name"`
		EmailVerified *bool   `json:"email_verified"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if _, ok := d.requireUser(c, id); !ok {
		return
	}
	u, err := d.Users.AdminUpdate(c.Request.Context(), id, user.AdminUpdateInput{
		Username:      body.Username,
		Email:         body.Email,
		Phone:         body.Phone,
		DisplayName:   body.DisplayName,
		EmailVerified: body.EmailVerified,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	changed := make([]string, 0, 5)
	if body.Username != nil {
		changed = append(changed, "username")
	}
	if body.Email != nil {
		changed = append(changed, "email")
	}
	if body.Phone != nil {
		changed = append(changed, "phone")
	}
	if body.DisplayName != nil {
		changed = append(changed, "display_name")
	}
	if body.EmailVerified != nil {
		changed = append(changed, "email_verified")
	}
	d.audit(c, "user.update", "user", idString(id), map[string]any{
		"username": u.Username, "changed": changed,
	})
	httpx.OK(c, gin.H{"user": u}, "资料已更新")
}

// AdminSetUserStatus 切换账号状态；非 active 时立即清掉该用户的会话。
//
// POST /admin/users/:id/status  {status, reason}
func (d *Deps) AdminSetUserStatus(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	status := strings.TrimSpace(body.Status)
	if !user.AllowedStatus[status] {
		httpx.Fail(c, httpx.BadRequest("invalid_status", "账号状态无效"))
		return
	}
	if _, ok := d.requireUser(c, id); !ok {
		return
	}
	if !d.guardAdminTarget(c, id, status != "active", "封禁/停用") {
		return
	}
	u, err := d.Users.SetStatus(c.Request.Context(), id, status)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if status != "active" {
		if err := d.Users.RevokeSessions(c.Request.Context(), id); err != nil {
			// 状态已经写入；会话清理失败只记日志，让运维能补刀，
			// 否则用户会看到「已封禁但仍能继续访问」的假象。
			d.logWarn("清除用户会话失败", "user_id", id, "err", err)
		}
	}
	d.audit(c, "user.status", "user", idString(id), map[string]any{
		"username": u.Username, "status": status, "reason": strings.TrimSpace(body.Reason),
	})
	httpx.OK(c, gin.H{"user": u}, "状态已更新")
}

// AdminResetUserPassword 管理员直接重置密码（不校验原密码）。
//
// POST /admin/users/:id/password  {password}
func (d *Deps) AdminResetUserPassword(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if _, ok := d.requireUser(c, id); !ok {
		return
	}
	if err := d.Users.SetPassword(c.Request.Context(), id, body.Password); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 改密后旧会话必须失效，否则「密码已改但仍被旧设备登录」是安全漏洞。
	if err := d.Users.RevokeSessions(c.Request.Context(), id); err != nil {
		d.logWarn("清除用户会话失败", "user_id", id, "err", err)
	}
	d.audit(c, "user.password.reset", "user", idString(id), nil)
	httpx.OK(c, nil, "密码已重置")
}

// AdminDeleteUser 软删除用户并清除其会话。
//
// DELETE /admin/users/:id
func (d *Deps) AdminDeleteUser(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	target, ok := d.requireUser(c, id)
	if !ok {
		return
	}
	if !d.guardAdminTarget(c, id, true, "删除") {
		return
	}
	if err := d.Users.SoftDelete(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	if err := d.Users.RevokeSessions(c.Request.Context(), id); err != nil {
		d.logWarn("清除用户会话失败", "user_id", id, "err", err)
	}
	d.audit(c, "user.delete", "user", idString(id), map[string]any{"username": target.Username})
	httpx.OK(c, nil, "用户已注销")
}

// AdminListUserRoles 角色清单，供新建用户选择。
//
// GET /admin/users/roles
func (d *Deps) AdminListUserRoles(c *gin.Context) {
	roles, err := d.Users.ListRoles(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": roles}, "")
}

// AdminSetUserRoles 覆盖用户的角色集合。
//
// PUT /admin/users/:id/roles  {roles: ["editor", "user"]}
//
// 角色变更是提权通道，因此单独成接口而不是混进 PATCH /users/:id：
//   - 不能改自己的角色（一次误操作就可能把自己挡在后台外）；
//   - 管理员角色只能由管理员授予或收回，users.edit 不能成为提权跳板；
//   - 至少保留一个角色，避免账号既不是管理员也没有普通用户身份。
func (d *Deps) AdminSetUserRoles(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Roles []string `json:"roles"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	target, ok := d.requireUser(c, id)
	if !ok {
		return
	}
	if id == middleware.UserID(c) {
		httpx.Fail(c, httpx.Forbidden("self_operation", "不能修改自己的角色"))
		return
	}

	ctx := c.Request.Context()
	known, err := d.Users.ListRoles(ctx)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	valid := make(map[string]struct{}, len(known))
	for _, role := range known {
		valid[role.Key] = struct{}{}
	}

	seen := make(map[string]struct{}, len(body.Roles))
	keys := make([]string, 0, len(body.Roles))
	for _, raw := range body.Roles {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if _, ok := valid[key]; !ok {
			httpx.Fail(c, httpx.BadRequest("invalid_role", "角色不存在："+key))
			return
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		httpx.Fail(c, httpx.BadRequest("role_required", "至少保留一个角色"))
		return
	}

	oldAdmin, err := d.Users.HasRole(ctx, id, "admin")
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	newAdmin := false
	for _, key := range keys {
		if key == "admin" {
			newAdmin = true
			break
		}
	}
	if (oldAdmin || newAdmin) && !hasRole(c, "admin") {
		httpx.Fail(c, httpx.Forbidden("admin_role_required", "只有管理员可以调整管理员账号的角色"))
		return
	}

	if err := d.Users.SetRoles(ctx, id, keys); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "user.roles", "user", idString(id), map[string]any{
		"username": target.Username, "roles": keys,
	})
	httpx.OK(c, gin.H{"roles": keys}, "角色已更新")
}

// AdminListUserOAuth 列出用户的第三方绑定。
//
// GET /admin/users/:id/oauth
func (d *Deps) AdminListUserOAuth(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	items, err := user.OAuthBindings(c.Request.Context(), d.DB, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if items == nil {
		items = []user.OAuthBinding{}
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminUnbindUserOAuth 后台解绑第三方账号。
//
// DELETE /admin/users/:id/oauth/:provider
func (d *Deps) AdminUnbindUserOAuth(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	provider := strings.ToLower(strings.TrimSpace(c.Param("provider")))
	switch provider {
	case OAuthGitHub, OAuthGitee, OAuthGoogle, OAuthQQ:
	default:
		httpx.Fail(c, httpx.BadRequest("unknown_provider", "不支持的登录方式"))
		return
	}
	if err := user.UnbindOAuth(c.Request.Context(), d.DB, id, provider); err != nil {
		if err == user.ErrNotFound {
			httpx.Fail(c, httpx.NotFound("没有绑定这个平台"))
			return
		}
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "user.oauth.unbind", "user", idString(id), map[string]any{"provider": provider})
	httpx.OK(c, nil, "已解除绑定")
}

// requireUser 读取目标用户；不存在时写好 404 并返回 false。
//
// user.ErrNotFound 是包内哨兵错误，httpx.Fail 不认识它（会兜底成 500），
// 所以每个写入口都要先做这一步。
func (d *Deps) requireUser(c *gin.Context, id int64) (*user.User, bool) {
	u, err := d.Users.GetByID(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, httpx.NotFound("用户不存在"))
		return nil, false
	}
	return u, true
}

// guardAdminTarget 是状态变更与删除共用的业务保护。
//
// 返回 false 时已经写好错误响应，调用方直接 return。
func (d *Deps) guardAdminTarget(c *gin.Context, id int64, destructive bool, verb string) bool {
	if id == middleware.UserID(c) {
		httpx.Fail(c, httpx.Conflict("self_operation", "不能对自己执行该操作"))
		return false
	}
	if !destructive {
		return true
	}
	isAdmin, err := d.Users.HasRole(c.Request.Context(), id, "admin")
	if err != nil {
		httpx.Fail(c, err)
		return false
	}
	if !isAdmin {
		return true
	}
	others, err := d.Users.CountActiveAdmins(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return false
	}
	if others == 0 {
		httpx.Fail(c, httpx.Conflict("last_admin", "不能"+verb+"最后一个可用管理员"))
		return false
	}
	return true
}

// logWarn 在未装配日志器时静默，避免 handler 因日志依赖缺省而 panic。
func (d *Deps) logWarn(msg string, args ...any) {
	if d.Log != nil {
		d.Log.Warn(msg, args...)
	}
}

func idString(id int64) string {
	return strconv.FormatInt(id, 10)
}

func chooseRole(role string) string {
	if role = strings.TrimSpace(role); role != "" {
		return role
	}
	return "user"
}

// hasRole 判断当前后台操作者是否拥有某个角色。
func hasRole(c *gin.Context, key string) bool {
	for _, role := range middleware.Roles(c) {
		if role == key {
			return true
		}
	}
	return false
}
