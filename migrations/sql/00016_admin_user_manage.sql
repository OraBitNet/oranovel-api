-- +goose Up
-- +goose StatementBegin

-- 后台用户管理上线后，编辑资料/重置密码/建号/软删除需要 users.edit 权限点。
--
-- 该权限点在基线里存在，但 00005_single_render_path 以「没有任何写入口」为由
-- 回收掉了。现在 /admin/users 下新增了写接口，必须把它补回来，否则自定义
-- 运营角色（不靠 admin 角色整体放行）无法获得编辑能力。
--
-- 状态变更走 users.restrict（基线中仍在），书币调整走 assets.adjust，均不在此重复授权。
INSERT INTO permissions (key, name, grp) VALUES
    ('users.edit', '编辑用户', 'users')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key = 'users.edit'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key = 'users.edit');
DELETE FROM permissions WHERE key = 'users.edit';

-- +goose StatementEnd
