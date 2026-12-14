-- +goose Up
-- +goose StatementBegin

-- 系统运维中心：审计日志分类/级别/请求追踪，以及 ops.* 权限点。
--
-- 设计要点：
--   1. audit_logs 继续作为管理员操作与安全事件的唯一持久化落点，不另建 ops_logs 大表；
--   2. 运行日志（slog）与任务日志分别保存在进程内存环与 Redis 有界列表，不进 PostgreSQL；
--   3. 资金审计不复制数据，直接只读 financial_flows / ledger_transactions / ledger_entries。
--
-- 新增列都带默认值，已部署实例升级后既有行自动归入 category='operation'、severity='info'。

ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS category   varchar(16) NOT NULL DEFAULT 'operation';
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS severity   varchar(8)  NOT NULL DEFAULT 'info';
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS request_id varchar(64) NOT NULL DEFAULT '';
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS result     varchar(16) NOT NULL DEFAULT 'success';

-- 回填空分类：DEFAULT 只作用于新增行，历史行可能因列默认值而正确，但显式兜底一次。
UPDATE audit_logs SET category = 'operation' WHERE category = '' OR category IS NULL;

CREATE INDEX IF NOT EXISTS idx_audit_category_time ON audit_logs (category, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_severity_time ON audit_logs (severity, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_request_id    ON audit_logs (request_id) WHERE request_id <> '';
CREATE INDEX IF NOT EXISTS idx_audit_target        ON audit_logs (target_type, target_id);

-- 运维中心权限点。grp='ops' 便于后台权限矩阵按组展示。
INSERT INTO permissions (key, name, grp) VALUES
    ('ops.logs.read',        '查看运维日志',     'ops'),
    ('ops.logs.export',      '导出运维日志',     'ops'),
    ('ops.logs.cleanup',     '维护与清理日志',   'ops'),
    ('ops.audit.read',       '查看资金审计',     'ops'),
    ('ops.performance.read', '查看性能监控',     'ops'),
    ('ops.performance.manage', '执行性能维护操作', 'ops'),
    ('ops.system.read',      '查看系统信息',     'ops'),
    ('ops.tasks.read',       '查看后台任务',     'ops')
ON CONFLICT (key) DO NOTHING;

-- admin 角色拥有全部权限；editor 与其他角色不授予。
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE r.key = 'admin' AND p.grp = 'ops'
ON CONFLICT DO NOTHING;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DELETE FROM role_permissions
WHERE permission_id IN (SELECT id FROM permissions WHERE grp = 'ops');
DELETE FROM permissions WHERE grp = 'ops';

DROP INDEX IF EXISTS idx_audit_target;
DROP INDEX IF EXISTS idx_audit_request_id;
DROP INDEX IF EXISTS idx_audit_severity_time;
DROP INDEX IF EXISTS idx_audit_category_time;

ALTER TABLE audit_logs DROP COLUMN IF EXISTS result;
ALTER TABLE audit_logs DROP COLUMN IF EXISTS request_id;
ALTER TABLE audit_logs DROP COLUMN IF EXISTS severity;
ALTER TABLE audit_logs DROP COLUMN IF EXISTS category;

-- +goose StatementEnd
