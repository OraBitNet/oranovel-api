-- +goose Up
-- +goose StatementBegin

-- 下线服务内备份：备份改由部署侧负责（PostgreSQL 快照、数据卷快照等），
-- 项目本身不再生成、登记或展示站内归档。
--
-- internal/backup 包、jio backup / jio restore 子命令、worker 的自动备份
-- 任务与升级前强制备份都已移除；这里只回收遗留的表结构。
DROP TABLE IF EXISTS backups;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 结构恢复到此前的基线形状；归档数据本身不会回来。
CREATE TABLE backups (
    id           bigserial PRIMARY KEY,
    file_name    varchar(255) NOT NULL,
    path         varchar(500) NOT NULL DEFAULT '',
    size_bytes   bigint NOT NULL DEFAULT 0,
    sha256       char(64) NOT NULL DEFAULT '',
    version      varchar(32) NOT NULL DEFAULT '',
    schema_ver   bigint NOT NULL DEFAULT 0,
    trigger_type varchar(16) NOT NULL DEFAULT 'manual', -- manual|schedule|upgrade
    status       varchar(16) NOT NULL DEFAULT 'completed',
    manifest     jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_backups_created ON backups (created_at DESC);

-- +goose StatementEnd
