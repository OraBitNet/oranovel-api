-- +goose Up
-- +goose StatementBegin

-- 用户维度的每日阅读时长。
--
-- novel_read_daily 只回答「全站今天读了多少」，作者侧聚合刻意不落个人。
-- 个人中心的 Activity heatmap 需要读者本人可见的「我哪天读了多久」，
-- 因此把同一批心跳再按「用户 × 站点日 × 章节」聚合一次。
--
-- 这张表只新增数据，不做历史近似回填：旧记录只有累计值和首末时间，
-- 无法还原真实每日分钟数，伪造曲线比没有曲线更误导。
CREATE TABLE IF NOT EXISTS novel_read_user_daily (
    user_id    BIGINT NOT NULL,
    day        DATE   NOT NULL,
    chapter_id BIGINT NOT NULL,
    seconds    BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, day, chapter_id)
);

CREATE INDEX IF NOT EXISTS idx_novel_read_user_daily_range
    ON novel_read_user_daily (user_id, day);

COMMENT ON COLUMN novel_read_user_daily.day IS
    '站点时区自然日；写入时由应用层按站点时区归日';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_novel_read_user_daily_range;
DROP TABLE IF EXISTS novel_read_user_daily;

-- +goose StatementEnd
