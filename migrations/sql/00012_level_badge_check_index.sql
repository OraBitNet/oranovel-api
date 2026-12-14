-- +goose Up
-- +goose StatementBegin

-- 勋章检查的节流索引。
--
-- 定时任务从 users 出发，按 user_levels.badge_checked_at 是否过期挑候选。
-- 没有这个索引时，每次都是 users 全表 LEFT JOIN + 排序；有了它，最久未检查
-- 的用户可以被直接取出，扫描量从「全部用户」降到「一批 200 个」。
CREATE INDEX IF NOT EXISTS idx_user_levels_badge_checked
    ON user_levels (badge_checked_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_user_levels_badge_checked;

-- +goose StatementEnd
