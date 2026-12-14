-- +goose Up
-- +goose StatementBegin

-- 「模块管理」后台页已下线：模块装配在 cmd/jio 中固定，运行时不再提供启停开关。
-- 一并回收它独占的权限点，避免权限矩阵里留下一个任何接口都不校验的死权限。
-- role_permissions 有 ON DELETE CASCADE，删除 permissions 行即可清掉授权。

DELETE FROM permissions WHERE key = 'modules.manage';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

INSERT INTO permissions (key, name, grp) VALUES
    ('modules.manage', '管理模块', 'system')
ON CONFLICT (key) DO NOTHING;

-- +goose StatementEnd
