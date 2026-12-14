// 角色与权限点管理。
//
// 背景：在本次改动之前，role_permissions 只能靠迁移 SQL 维护，给运营岗
// 配一个「审核员」必须改库；而后台菜单又按权限点过滤，导致配置与界面
// 各说各话。这里提供唯一的管理入口，并遵守两条保护：
//
//   - admin / super_admin 是锁定角色：权限固定为全量，后台不可改。
//     它们在 RequirePermission 里整体放行，一旦被改成空权限，
//     下一次请求就再也没有人能把它改回来。
//   - 新建角色只允许小写字母、数字与下划线，避免与权限点、URL 段混淆。
//
// 写操作全部落 audit_logs（category=operation），payload 只记角色标识与
// 变更后的权限数量，不复制整张权限表。
package api

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// lockedRoles 是不允许在后台改权限的角色。
var lockedRoles = map[string]bool{"admin": true, "super_admin": true}

// roleKeyPattern 限制角色 key 的字符集与长度（roles.key 为 varchar(64)）。
var roleKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

type adminRoleRow struct {
	ID              int64  `json:"id"`
	Key             string `json:"key"`
	Name            string `json:"name"`
	PermissionCount int64  `json:"permission_count"`
	UserCount       int64  `json:"user_count"`
	Locked          bool   `json:"locked"`
	// Allowed 表示该角色是否在 ORANOVEL_ADMIN_ROLES 里。
	// RequireAdminRole 会先拦一道角色白名单，未放行的角色即使有权限点
	// 也进不了后台；不把这个事实告诉前端，新建角色会看起来“配好了却用不了”。
	Allowed bool `json:"allowed"`
}

type adminPermissionRow struct {
	ID   int64  `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
	Grp  string `json:"grp"`
}

// AdminListRoles 列出全部角色及其权限点数量、在用人数。
//
// GET /admin/roles
func (d *Deps) AdminListRoles(c *gin.Context) {
	if d.DB == nil {
		httpx.Fail(c, httpx.New(503, "service_unavailable", "数据库未装配", nil))
		return
	}
	var rows []adminRoleRow
	err := d.DB.WithContext(c.Request.Context()).Raw(`
		SELECT r.id, r.key, r.name,
		       (SELECT COUNT(*) FROM role_permissions rp WHERE rp.role_id = r.id) AS permission_count,
		       (SELECT COUNT(*) FROM user_roles ur
		          JOIN users u ON u.id = ur.user_id
		         WHERE ur.role_id = r.id AND u.deleted_at IS NULL) AS user_count
		FROM roles r
		ORDER BY r.id`).Scan(&rows).Error
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	allowed := map[string]bool{}
	for _, key := range adminRoleWhitelist(d) {
		allowed[key] = true
	}
	for i := range rows {
		rows[i].Locked = lockedRoles[rows[i].Key]
		rows[i].Allowed = allowed[rows[i].Key]
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// adminRoleWhitelist 返回允许进入后台的角色集合，与 RequireAdminRole 的默认值一致。
func adminRoleWhitelist(d *Deps) []string {
	if d.Config != nil && len(d.Config.AdminRoles) > 0 {
		return d.Config.AdminRoles
	}
	return []string{"admin", "super_admin"}
}

// AdminListPermissions 返回权限点目录，供角色编辑页分组勾选。
//
// GET /admin/permissions
func (d *Deps) AdminListPermissions(c *gin.Context) {
	if d.DB == nil {
		httpx.Fail(c, httpx.New(503, "service_unavailable", "数据库未装配", nil))
		return
	}
	var rows []adminPermissionRow
	if err := d.DB.WithContext(c.Request.Context()).
		Raw(`SELECT id, key, name, grp FROM permissions ORDER BY grp, key`).
		Scan(&rows).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// AdminGetRole 返回单个角色及其已授权的权限点 key。
//
// GET /admin/roles/:id
func (d *Deps) AdminGetRole(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "角色 id 无效"))
		return
	}
	if d.DB == nil {
		httpx.Fail(c, httpx.New(503, "service_unavailable", "数据库未装配", nil))
		return
	}
	ctx := c.Request.Context()

	var role adminRoleRow
	err := d.DB.WithContext(ctx).Raw(
		`SELECT id, key, name FROM roles WHERE id = ?`, id).Scan(&role).Error
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if role.ID == 0 {
		httpx.Fail(c, httpx.NotFound("角色不存在"))
		return
	}
	role.Locked = lockedRoles[role.Key]

	var keys []string
	if err := d.DB.WithContext(ctx).Raw(`
		SELECT p.key FROM permissions p
		JOIN role_permissions rp ON rp.permission_id = p.id
		WHERE rp.role_id = ?
		ORDER BY p.key`, id).Scan(&keys).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	if keys == nil {
		keys = []string{}
	}
	httpx.OK(c, gin.H{"role": role, "permissions": keys}, "")
}

// AdminCreateRole 新建角色并可选地一次写入权限点。
//
// POST /admin/roles  {key, name, permissions?: []string}
func (d *Deps) AdminCreateRole(c *gin.Context) {
	var body struct {
		Key         string   `json:"key"`
		Name        string   `json:"name"`
		Permissions []string `json:"permissions"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	key := strings.TrimSpace(body.Key)
	name := strings.TrimSpace(body.Name)
	if !roleKeyPattern.MatchString(key) {
		httpx.Fail(c, httpx.BadRequest("invalid_role_key", "角色标识只能用小写字母、数字与下划线，且以字母开头"))
		return
	}
	if name == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_role_name", "请填写角色名称"))
		return
	}
	if lockedRoles[key] {
		httpx.Fail(c, httpx.BadRequest("role_locked", "该角色为内置角色，不可新建"))
		return
	}
	if d.DB == nil {
		httpx.Fail(c, httpx.New(503, "service_unavailable", "数据库未装配", nil))
		return
	}
	ctx := c.Request.Context()

	permIDs, err := d.permissionIDs(ctx, body.Permissions)
	if err != nil {
		httpx.Fail(c, err)
		return
	}

	var roleID int64
	err = d.DB.WithContext(ctx).Raw(
		`INSERT INTO roles (key, name) VALUES (?, ?) RETURNING id`, key, name).Row().Scan(&roleID)
	if err != nil {
		if isUniqueViolation(err) {
			httpx.Fail(c, httpx.Conflict("role_exists", "角色标识已存在"))
			return
		}
		httpx.Fail(c, err)
		return
	}
	if err := d.replaceRolePermissions(ctx, roleID, permIDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "rbac.role.create", "role", idString(roleID), map[string]any{
		"key": key, "name": name, "permissions": len(permIDs),
	})
	httpx.OK(c, gin.H{"id": roleID, "key": key, "name": name}, "角色已创建")
}

// AdminSaveRolePermissions 覆盖某个角色的权限点集合。
//
// PUT /admin/roles/:id/permissions  {permissions: []string}
func (d *Deps) AdminSaveRolePermissions(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "角色 id 无效"))
		return
	}
	var body struct {
		Permissions []string `json:"permissions"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if d.DB == nil {
		httpx.Fail(c, httpx.New(503, "service_unavailable", "数据库未装配", nil))
		return
	}
	ctx := c.Request.Context()

	var role struct {
		ID  int64
		Key string
	}
	if err := d.DB.WithContext(ctx).Raw(`SELECT id, key FROM roles WHERE id = ?`, id).
		Scan(&role).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	if role.ID == 0 {
		httpx.Fail(c, httpx.NotFound("角色不存在"))
		return
	}
	if lockedRoles[role.Key] {
		httpx.Fail(c, httpx.Forbidden("role_locked", "内置管理员角色拥有全部权限，不可修改"))
		return
	}
	permIDs, err := d.permissionIDs(ctx, body.Permissions)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if err := d.replaceRolePermissions(ctx, role.ID, permIDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "rbac.role.permissions", "role", idString(role.ID), map[string]any{
		"key": role.Key, "permissions": len(permIDs),
	})
	httpx.OK(c, gin.H{"id": role.ID, "count": len(permIDs)}, "权限已保存")
}

// permissionIDs 把权限点 key 解析为 id；出现未知 key 时报 400。
//
// 用一次 IN 查询而不是逐条查：角色页一次提交几十个权限点，
// 逐条查询会把一个保存动作放大成几十次往返。
func (d *Deps) permissionIDs(ctx context.Context, keys []string) ([]int64, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	uniq := make(map[string]struct{}, len(keys))
	clean := make([]string, 0, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, ok := uniq[k]; ok {
			continue
		}
		uniq[k] = struct{}{}
		clean = append(clean, k)
	}
	if len(clean) == 0 {
		return nil, nil
	}
	var rows []struct {
		ID  int64
		Key string
	}
	if err := d.DB.WithContext(ctx).Raw(
		`SELECT id, key FROM permissions WHERE key IN ?`, clean).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(clean) {
		known := make(map[string]struct{}, len(rows))
		for _, r := range rows {
			known[r.Key] = struct{}{}
		}
		for _, k := range clean {
			if _, ok := known[k]; !ok {
				return nil, httpx.BadRequest("unknown_permission", "权限点不存在："+k)
			}
		}
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

// replaceRolePermissions 在同一事务里替换角色的权限点集合。
func (d *Deps) replaceRolePermissions(ctx context.Context, roleID int64, permIDs []int64) error {
	tx := d.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if err := tx.Exec(`DELETE FROM role_permissions WHERE role_id = ?`, roleID).Error; err != nil {
		tx.Rollback()
		return err
	}
	for _, pid := range permIDs {
		if err := tx.Exec(
			`INSERT INTO role_permissions (role_id, permission_id) VALUES (?, ?)`,
			roleID, pid).Error; err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

// isUniqueViolation 识别 Postgres 唯一键冲突（SQLSTATE 23505）。
func isUniqueViolation(err error) bool {
	type sqlState interface{ SQLState() string }
	var s sqlState
	if errors.As(err, &s) {
		return s.SQLState() == "23505"
	}
	return false
}
