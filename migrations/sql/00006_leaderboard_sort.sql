-- +goose Up
-- +goose StatementBegin

-- 榜单展示顺序：此前按 code 字典序排列，后台无法调整。
-- 0 是默认值，让既有行落到首位并保持 code 次序稳定（见 Config 的次级排序）。
ALTER TABLE platform_leaderboards ADD COLUMN IF NOT EXISTS sort integer NOT NULL DEFAULT 0;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE platform_leaderboards DROP COLUMN IF EXISTS sort;
-- +goose StatementEnd
