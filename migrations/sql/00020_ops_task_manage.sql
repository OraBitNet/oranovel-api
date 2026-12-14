-- +goose Up
-- +goose StatementBegin

-- 队列处置权限：暂停/恢复队列，重试或删除单个任务，批量重试/清理归档任务。
--
-- 与 ops.tasks.read 分开是必要的：只读能让人看清卡在哪，处置才是会改变
-- 运行状态的动作，两者在自定义角色里经常要分开授予（例如值班只能看，
-- 值班长才能动手）。
INSERT INTO permissions (key, name, grp) VALUES
    ('ops.tasks.manage', '处置后台任务', 'ops')
ON CONFLICT (key) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r, permissions p
WHERE r.key = 'admin' AND p.key = 'ops.tasks.manage'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE key = 'ops.tasks.manage');
DELETE FROM permissions WHERE key = 'ops.tasks.manage';

-- +goose StatementEnd
