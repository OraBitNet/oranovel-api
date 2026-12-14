-- +goose Up
-- +goose StatementBegin

-- 后台任务执行历史。
--
-- 此前任务记录只有 Redis 里的有界列表（JIO_OPS_TASKLOG_SIZE 条），
-- 重启即丢失，也无法按类型/状态筛选或分页。系统信息页需要「历史」视图，
-- 于是把每次执行落库成一行：
--
--   1. 一行 = 一次执行尝试。同一 asynq 任务重试时 task_id 不变，attempt 递增，
--      因此「最后一次成功」和「重试了几次」都能从同一组行里读出来；
--   2. 只存摘要（错误截断、不存 payload），历史表不是审计表，
--      审计与资金事实仍然只来自 audit_logs / ledger_*；
--   3. 保留天数由 JIO_OPS_TASKRUN_RETAIN_DAYS 决定，worker 每日清理。
--
-- 与 Redis 任务日志的分工：Redis 留最近 N 条供实时视图，数据库留可检索的未来。

CREATE TABLE IF NOT EXISTS ops_task_runs (
    id           bigserial PRIMARY KEY,
    task_id      varchar(128) NOT NULL DEFAULT '',
    queue        varchar(64)  NOT NULL DEFAULT '',
    type         varchar(120) NOT NULL,
    status       varchar(16)  NOT NULL,           -- running | success | failure
    attempt      int          NOT NULL DEFAULT 0,
    duration_ms  bigint       NOT NULL DEFAULT 0,
    error        varchar(1000) NOT NULL DEFAULT '',
    host         varchar(128) NOT NULL DEFAULT '',
    started_at   timestamptz  NOT NULL,
    finished_at  timestamptz,
    created_at   timestamptz  NOT NULL DEFAULT now()
);

-- 列表默认按时间倒序分页；类型与状态用来过滤。
CREATE INDEX IF NOT EXISTS idx_ops_task_runs_started ON ops_task_runs (started_at DESC);
CREATE INDEX IF NOT EXISTS idx_ops_task_runs_type_status ON ops_task_runs (type, status, started_at DESC);
-- 保留清理只按 finished_at 扫描（未结束的行永远不删）。
CREATE INDEX IF NOT EXISTS idx_ops_task_runs_finished ON ops_task_runs (finished_at)
    WHERE finished_at IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS ops_task_runs;

-- +goose StatementEnd
