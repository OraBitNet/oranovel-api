-- +goose Up
-- +goose StatementBegin

-- 活动引擎（数据层）：通用进度、事件账本与每日签到三张表，外加活动发布与领奖凭据两列。
--
-- 现有 internal/campaign 是按玩法硬编码的专用实现；引擎化后把「进度」与「领奖」拆开：
--   - user_campaign_progress 以 (campaign_id, user_id, metric_key, cycle_key) 唯一
--     存放累计值与连签数，多指标任务各自成行，互不影响；
--   - campaign_event_ledger 以 event_key 主键保证同一业务事件只计一次，按 created_at
--     建索引供定期清理历史账本；
--   - user_campaign_checkins 以 (campaign_id, user_id, checkin_date) 唯一记录每日签到，
--     streak_days 承载连签天数。
-- campaigns.published_at 记录发布时间；user_campaign_claims.grant_ref 记录发奖凭据。
-- 所有建表/加列/建索引均带 IF NOT EXISTS，可重复执行。

-- 通用进度：按指标与周期累计进度。
CREATE TABLE IF NOT EXISTS user_campaign_progress (
    id            BIGSERIAL PRIMARY KEY,
    campaign_id   BIGINT NOT NULL,
    user_id       BIGINT NOT NULL,
    metric_key    VARCHAR(64) NOT NULL,
    cycle_key     VARCHAR(32) NOT NULL,
    value         BIGINT NOT NULL DEFAULT 0,
    streak        BIGINT NOT NULL DEFAULT 0,
    last_event_at TIMESTAMPTZ,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, user_id, metric_key, cycle_key)
);
-- 读取某用户在某活动某周期的全部指标进度。
CREATE INDEX IF NOT EXISTS idx_ucp_campaign_user_cycle ON user_campaign_progress (campaign_id, user_id, cycle_key);

-- 事件账本：event_key 主键保证事件只计一次。
CREATE TABLE IF NOT EXISTS campaign_event_ledger (
    event_key   VARCHAR(160) PRIMARY KEY,
    campaign_id BIGINT NOT NULL,
    user_id     BIGINT NOT NULL,
    metric_key  VARCHAR(64) NOT NULL,
    delta       BIGINT NOT NULL DEFAULT 0,
    occurred_at TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 按写入时间定期清理历史账本。
CREATE INDEX IF NOT EXISTS idx_cel_created_at ON campaign_event_ledger (created_at);

-- 每日签到：按 (活动, 用户, 签到日) 唯一。
CREATE TABLE IF NOT EXISTS user_campaign_checkins (
    id           BIGSERIAL PRIMARY KEY,
    campaign_id  BIGINT NOT NULL,
    user_id      BIGINT NOT NULL,
    checkin_date DATE NOT NULL,
    streak_days  INT NOT NULL DEFAULT 1,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, user_id, checkin_date)
);
-- 签到日历按日期倒序读取。
CREATE INDEX IF NOT EXISTS idx_ucc_campaign_user_date ON user_campaign_checkins (campaign_id, user_id, checkin_date DESC);

-- 活动发布：记录发布时间。
ALTER TABLE campaigns ADD COLUMN IF NOT EXISTS published_at TIMESTAMPTZ;

-- 领奖凭据：记录发奖外部凭据（默认空串）。
ALTER TABLE user_campaign_claims ADD COLUMN IF NOT EXISTS grant_ref VARCHAR(128) NOT NULL DEFAULT '';

-- 类型迁移：旧 reader_task 收敛为通用 task。
UPDATE campaigns SET campaign_type = 'task' WHERE campaign_type = 'reader_task';

-- 规则迁移：把旧版阅读宝箱的 rule_config（tiers[].minutes + coins + expire_days）
-- 转换成 task 机制的新 schema（metric / cycle / tiers[].target + reward）。
-- 只在仍是旧结构（tiers 首档含 minutes）时生效，重复执行安全；
-- Down 不恢复旧 JSON，因为读取层（task.ParseConfig）对新旧结构均已兼容。
UPDATE campaigns
SET rule_config = '{"metric":{"key":"read_seconds","event":"reading.heartbeat","aggregate":"sum"},"cycle":{"kind":"daily"},"tiers":[{"key":"read_5m","target":300,"reward":{"type":"bonus_coins","coins":10,"expire_days":7}},{"key":"read_30m","target":1800,"reward":{"type":"bonus_coins","coins":40,"expire_days":7}},{"key":"read_60m","target":3600,"reward":{"type":"bonus_coins","coins":80,"expire_days":7}},{"key":"read_120m","target":7200,"reward":{"type":"bonus_coins","coins":200,"expire_days":7}}]}'::jsonb
WHERE code = 'daily_read_chest'
  AND rule_config ? 'tiers'
  AND (rule_config->'tiers'->0) ? 'minutes';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- 严格反向：先反向更新类型，再删列，最后先索引后表。
UPDATE campaigns SET campaign_type = 'reader_task' WHERE campaign_type = 'task';

ALTER TABLE user_campaign_claims DROP COLUMN IF EXISTS grant_ref;
ALTER TABLE campaigns DROP COLUMN IF EXISTS published_at;

DROP INDEX IF EXISTS idx_ucc_campaign_user_date;
DROP INDEX IF EXISTS idx_cel_created_at;
DROP INDEX IF EXISTS idx_ucp_campaign_user_cycle;

DROP TABLE IF EXISTS user_campaign_checkins;
DROP TABLE IF EXISTS campaign_event_ledger;
DROP TABLE IF EXISTS user_campaign_progress;

-- +goose StatementEnd
